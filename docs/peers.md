# Peers

Built: [what a peer allow-lists](#what-a-peer-allow-lists), [recognising a peer](#recognising-a-peer) by its
source addresses, [its destinations](#a-peers-destinations) with their health checks and limits, its
[number formats, hosts, credentials and REFER handling](#what-48-built), and [TLS](#tls) and [SRTP](#srtp). Not built:
peers that log in to us (#79), [outbound registrations](#outbound-registrations-planned) (#50) and
[peers on the inside network](#peers-on-the-inside-network-planned). The resources users write for this, and the loop
behind them, are in [the edge's user API](edge-api.md).

## Recognising a peer

A `Peer` names who the edge talks to and where its signaling comes from:

```yaml
apiVersion: sip.instruments.com/v1alpha1
kind: Peer
metadata:
  name: carrier-a                 # the tag: X-Edge-Peer, and the permissions table's tag
spec:
  parentRefs: [{name: edge}]      # KamailioClusters in this namespace
  sources: [203.0.113.0/28, sip.carrier-a.example]   # CIDRs or DNS names
```

- **The name is the tag.** Kamailio removes any `X-Edge-*` header a peer sends, so a peer can't forge one, and adds
  `X-Edge-Peer: carrier-a` to each new call it sends to FreeSWITCH. FreeSWITCH's dialplan reads it.
- **Only claimed sources get an answer,** once a fleet has a Peer: a request from any other address is dropped
  unanswered, as `spec.trustedPeers` dropped one ([what Kamailio refuses](kamailio.md#what-it-refuses)). A fleet
  with no Peers takes every source, untagged; one whose every Peer is refused takes none.
- **It's data.** The sources are rows of the `permissions` address table, which the operator writes and Kamailio
  reloads over JSON-RPC ([the table loop](kamailio.md#membership-and-peers-are-live)). Adding, changing or removing a
  Peer, the first included, never restarts or rolls the fleet; sipbench's `peer-by-source` and `peer-unknown-source`
  check both, on kind.
- **A source can be a DNS name** (fully qualified; no search domains). The operator resolves it (A and AAAA) and
  resolves it again when its records' TTL runs out, held between 5 seconds and 5 minutes, then reloads only the
  `permissions` table if the addresses changed. `status.resolved` shows each name's addresses, and a `Resolved`
  condition says whether the last look worked. A name that stops resolving keeps its last addresses (retried every
  30 s), so a DNS outage doesn't cut a peer off. sipbench's `peer-by-name` moves a name and checks the Peer follows.
- **Peers can share sources** when each says how to tell its requests apart, in `spec.match`: a header's value
  (Twilio's tenants, by `X-Twilio-AccountSid`), or prefixes of the called number, the Request-URI user (Zoom's and
  ElevenLabs' numbers), as the peer writes it: `spec.numbers` applies only once the Peer is known. Headers are
  checked first, then the longest number prefix. A request from a shared source
  that matches no Peer's rule gets 403 (`rejected_requests_total{reason="unmatched_peer"}`), and keepalives
  (OPTIONS with no user) are still answered. Peers that share must name the same CIDRs: Kamailio takes the first
  subnet a source is in, so a source in two different ones would only ever meet one's rules. sipbench's
  `peer-shared-source` runs three Peers on one address, two by header and one by number.

  ```yaml
  spec:
    sources: [54.172.60.0/30, 54.244.51.0/30]
    match: {header: {name: X-Twilio-AccountSid, value: AC0123...}}   # or: calledNumbers: ["+1555010"]
  ```
- **Overlaps that can't be told apart are refused,** the newer one left out: its `status.parents` entry for the
  fleet says `Accepted: False`, reason `Conflicted`, naming the source and the older Peer, which keeps working. That
  is a Peer with no `spec.match` overlapping anything, two Peers whose rules pick out the same requests (one header
  and value, or one number prefix), or shared sources named as different CIDRs. A `spec.trustedPeers` entry counts
  as older than any Peer, with no `match`. A name's addresses count once resolved.
- **`spec.trustedPeers` is deprecated.** Each entry renders into the same table, its name as the tag, so a cluster
  that has it upgrades with no change in who it takes; the `KamailioCluster` gets a `Deprecated` condition. Move
  each entry to a Peer of the same name, then remove it: both steps are live.

How Kamailio tells shared Peers apart: a shared source is one address-table row, tagged `~<cidr>`. That tag keys
the source's rules in the `peermatch` htable, a db_text table the operator renders beside the others (the header
names to read, each header value's Peer, each number prefix's Peer) and reloads with `htable.reload`, checked with
`htable.dump`. `route[SHARED_PEER]` reads it and sets the Peer's name as the tag. Keyed by the CIDR, a row never
names another source's rules, even between the two tables' reloads; `peermatch` reloads first.

## A peer's destinations

Where the edge sends a peer's calls: its signaling addresses, in failover order.

```yaml
spec:
  destinations:
    - uri: sip:198.51.100.10:5060
    - uri: sip:198.51.100.11:5060;transport=tcp
    - uri: sip:sbc.carrier-a.example
      healthCheck: false          # never probed: for a peer that won't answer OPTIONS
```

- **A dispatcher set per Peer, per fleet.** Each accepted Peer with destinations gets a set from 100 up on each
  fleet it names, recorded in its `status.parents[].setID` and kept for as long as it has destinations (the older
  Peer keeps a set two of them recorded). The destinations follow the fleets' own in the dispatcher list, with the
  priority algorithm: the first one up takes every call, and a `503` or no answer in 5 s moves the call on to the
  next. A conflicted Peer gets none.
- **Health checks per destination.** Each is probed with OPTIONS every 10 s (flag `8`) unless it says
  `healthCheck: false`. Two missed probes take it out of rotation, and two good answers in a row bring it back (one over
  TLS): a `2xx`, `403`, `404` or `405`; any other counts as a miss. One never probed is never taken out; a call it
  doesn't answer still moves on to the next. A TLS Peer's are probed with its own TLS settings
  ([peers on TLS](tls-srtp.md#peers-on-tls)), and stay inactive until the cluster serves a certificate.
- **Probes and calls leave from the address peers allow-list,** Kamailio's public listener (named `public`, or
  `public-tls` for TLS).
- **`Available`,** in the Peer's `status.parents` entry, says how many destinations are up as Kamailio sees them:
  `2/3 destinations up`, and `False` (`DestinationsDown`) at none. The reconciler reads `dispatcher.list` from each
  active pod every 10 s while the fleet has Peer destinations, and a destination counts as up only if every pod has
  it up. It writes the status only when the count changes, so a flapping destination costs no API writes. The
  operator never probes anything itself.
- **A gauge per destination.** Kamailio's `kamailio_peer_destination_up{peer,uri}` follows each probed destination,
  set by the dispatcher's `dst-down` and `dst-up` event routes (a TLS destination's by its own probes), and
  `PeerDestinationsAllDown` fires when all of a Peer's destinations have been down on a pod for a minute
  ([metrics](metrics.md)); one with an unprobed destination never does.
- **Live.** Destinations are rows of the dispatcher list and of the `peer` htable (each Peer's set, each
  destination's Peer), reloaded over JSON-RPC: no restart, no roll.
- **How a call reaches them:** a SIPRoute rule names the Peer as a backend ([outbound calls](outbound.md)): an
  outbound rule for calls the backends place, or an inbound rule, whose calls FreeSWITCH bridges back out through
  Kamailio to `sip:<user>@<peer>`. Either goes to the Peer's set, the destination's address replacing the name.
  Since #51 a node's request to a Peer by name that no rule allows is refused (`403 No Route`); OPTIONS still go.
- **`spec.maxCalls`** caps the calls the edge sends the Peer at once (`503 Peer Limit` when every Peer of the rule is
  full), and **`spec.allowedDestinations`** (`prefixes`, and `except`; the longer prefix wins) the numbers it may be
  sent (`403 Destination Not Allowed`): a customer PBX's guard ([PBX peers](outbound.md#pbx-peers)).

`make check-kamailio-peers` runs the template against stand-in destinations in the pinned image: failover in order,
the probes taking a dead destination out and the gauge following, an unprobed one never sent an OPTIONS. sipbench's
`peer-destinations` does it on kind, with `Available` following.

## What a peer allow-lists

A peer's firewall admits the edge by address, for signaling and media separately, because they leave from different
places:

| | From | Addresses | Ports |
| --- | --- | --- | --- |
| Signaling | The active Kamailio, with a standby ready to take its address | `KamailioCluster` `status.signalingAddresses` | `spec.sip.port` (5060), UDP and TCP; with `spec.tls`, `spec.tls.port` (5061), TCP |
| Media | Each FreeSWITCH node, from its own pool address | `status.media[].addresses`, one entry per fleet in `spec.dispatch` | Each fleet's `spec.rtp` range (16384–32768), UDP |

```sh
kubectl get kamailiocluster edge -o jsonpath='{.status.signalingAddresses}{"\n"}{.status.media}{"\n"}'
```

- **Give peers the whole list, not the addresses in use.** Each list is every address of the pool (an
  [address pool](address-pools.md)), whichever node holds it now. A failover moves an address to another node and
  never changes the list, so a peer allow-lists once.
- **Media isn't the signaling address.** Today's SBC sends both from one address, so some customer firewalls admit
  only that one for audio. Their list has to grow to the media addresses before their trunk moves. A peer that can
  only take one media address waits for #82.
- **The list changes only when a pool does** (an address added or released). Tell peers before the pool changes,
  and keep the old address until each has allowed the new one.
- **A fleet on node addresses has none to publish.** Its `status.media` entry is empty: its media comes from
  whichever nodes it runs on, which change as nodes are replaced. Put a fleet that peers reach on a pool.
- **Signaling's name,** the host TLS peers send to and the name in the certificate, is the `KamailioCluster`'s
  `spec.tls.serverName` ([TLS](tls-srtp.md#tls-on-kamailio)). It has to resolve to `status.signalingAddresses`; the
  operator doesn't manage DNS.

## Per-peer behaviour

Each peer (a carrier, a voice AI provider, a customer PBX) needs its own handling at the edge. A typed peer resource
carries it, and the operator renders it into the Kamailio fleet's config as data, with no route block written per
peer. What peers need in practice, and the Kamailio feature that covers each:

| Peer needs | Kamailio |
| --- | --- |
| Recognise the peer by its source address (built) | `permissions` address table: address to peer tag |
| Several signaling addresses for one peer, each with its own health checks (some peers want none) (built) | A dispatcher set per peer; the operator marks which destinations to probe ([above](#a-peers-destinations)) |
| Its own hosts (From, Request-URI, To) and number format each way; names passed as they are (built) | Per-peer rewrite rules (`dialplan` module) |
| Recognised among tenants of a shared platform (by a header or the called number: built; by its login: #79) | `permissions` plus the `peermatch` htable |
| Logging in to us, or registering to us | `auth` with credentials from a Secret, `registrar` (#79) |
| A digest challenge the edge answers itself, rather than passing it back to the caller (built) | `uac_auth()` with the peer's credentials, from a Secret |
| REFER handled at the edge, or passed on to the peer (the flag: built) | Per-peer flag, sent to FreeSWITCH in a header (below) |
| Signaling over TLS, with its own CA, name check and ciphers (built) | A `tls` client profile per peer ([below](#tls)) |
| Calls carrying SRTP (built) | Kamailio shapes the SDP per peer ([below](#srtp)) |
| Reached on the inside network (a VPN), with no NAT | [Inside network](#peers-on-the-inside-network-planned) (planned) |
| Inbound calls only after registering | [Outbound registrations](#outbound-registrations-planned) (planned) |

- **Everything reloads live.** Peer data lives in `db_text` tables the operator renders: `permissions` addresses,
  `dialplan` rules, an `htable` each for per-peer flags and digest credentials, and, planned, `uac` registrations.
  Each reloads over JSON-RPC, as the TLS profiles (`tls.cfg`) do, so none of it restarts the fleet.
  `uac_auth()` reads credentials from AVPs filled from that htable, with no static `credential` parameter. The #44
  spike checked all of this against sipbench's peer mock, and found what the build has to get right
  ([below](#what-the-44-spike-settled)).
- **Health checks are per destination.** Kamailio already runs `ds_probing_mode 3`, which probes only the
  destinations that carry the probing flag (`8`). The operator sets that flag on every FreeSWITCH node, and on a
  peer's destinations unless that peer asked for no health checks (built).
- **Dispatcher set IDs don't collide.** A fleet's `spec.dispatcher.setID` stays the user's choice, limited to 1–99.
  Sets the operator creates (a peer's, built, or a fleet's inside set) take IDs from 100 up, recorded in the owning
  resource's status.
- **What FreeSWITCH needs to know travels in headers.** Kamailio removes any `X-Edge-*` header a peer sent, so a
  peer can't forge one. It then adds the peer's tag (`X-Edge-Peer`, built) and the flags FreeSWITCH acts on, such as
  `X-Edge-Refer: edge|pass` (built: on a call from the peer, and on the peer's answer to a call to it).
  FreeSWITCH's dialplan reads them. With `edge`, it places the transfer itself; with `pass`, it passes the REFER on
  to the peer ([transfers](transfers.md)). Toward a peer, Kamailio removes them again.

### TLS

`spec.transport` (`UDP`, `TCP` or `TLS`) is the transport to the peer's destinations; unset, each destination's URI
decides. With `TLS`, a request from the peer over anything else is refused (`403 TLS Required`), and `spec.tls` says how
its certificate is checked when the edge connects to it: `serverName`, `caSecretRef`, `verify` (`Full`, the default,
`ChainOnly` or `None`) and `ciphers`. The `KamailioCluster` needs `spec.tls`, with a certificate, first.

```yaml
spec:
  transport: TLS
  tls:                             # optional: by default, the public roots and the destination's host
    serverName: sbc.pbx-a.example
    caSecretRef: {name: pbx-a-ca}
```

[Peers on TLS](tls-srtp.md#peers-on-tls) has the rest, with the conditions to look for.

### SRTP

`spec.media.encryption` says whether calls with the peer carry SRTP (SDES: the keys are in the SDP, so anything but
`None` needs `transport: TLS`):

```yaml
spec:
  transport: TLS
  media: {encryption: Required}    # None (the default) | Optional | Required
```

`Required` refuses a call without SRTP, each way (`488 SRTP Required`). `Optional` offers keys and takes an answer with
or without. `None` offers plain RTP. The Peer's `MediaEncrypted` condition says which it is, the KamailioCluster's
`status.plainMediaPeers` lists every Peer that can send plain RTP, and its `spec.media.minimumEncryption: Required`
refuses those that don't say why in `media.plainRTPReason`. [TLS and SRTP](tls-srtp.md#srtp) has the rest, and what a
FreeSWITCH config of your own needs.

### What #48 built

- **`spec.numbers`** (`inbound`, `outbound`: `E164`, the default, `E164NoPlus` or `National` with `countryCode`)
  and the fleet's own, `FreeswitchCluster` `spec.dispatcher.numbers`, become `dialplan` rules with IDs below 1000
  (routes keep 1000 and up), one per format and direction, shared by every Peer and fleet that uses it. Inside the
  edge numbers are E.164: a call from a peer is normalised on the way in and written in the fleet's format on the
  way to a node; a call to a peer the other way round. The Request-URI, From, To, and a REFER's Refer-To and
  Referred-By all get it. A rule matches 4 to 15 digits only, so names (up to 20 characters), SIP user names and
  short codes pass untouched. `extensionDigits` (0, the default, to 9) raises that minimum: a number of that many
  digits or fewer is a PBX's extension, and no format touches it.
- **`spec.hosts`**: `from` replaces the From host toward the peer (restored on the way back), `requestURI` the
  Request-URI and To host, while the call still goes to the peer's destination. A REFER passed to the peer gets
  them too: `requestURI` in its Refer-To, `from` in its Referred-By, with the Refer-To's headers (an embedded
  `User-to-User`) kept ([transfers](transfers.md#passed-to-the-peer)).
- **`spec.authSecretRef`**: the operator copies the Secret's `username`, `password` and optional `realm` into the
  `cred` htable, in the fleet's own Secret (`<kc>-kamailio-credentials`), never its ConfigMap; status carries only a
  hash keyed with the fleet's token, and a failed reload check logs short digests, not passwords. Kamailio answers the
  peer's first 401 or 407 to a call, or to a request inside one, with `uac_auth()`; FreeSWITCH never sees it. A
  missing Secret or key sets `ResolvedRefs` False on the Peer's parent, and the challenge is passed back as before.
  The operator reads the Secret straight from the API server (its cache holds only the Secrets it labels), and again
  every minute while a Peer names one: a changed password reaches Kamailio within a minute.
- **`spec.refer`** (`Edge`, the default, or `Pass`) is the `X-Edge-Refer` value above. With `Pass`,
  `spec.referAtEdge.prefixes` lists the E.164 prefixes whose transfers the edge places all the same, for a peer that
  takes a REFER to its own extensions but not to the PSTN.
- **`spec.callerName`** (`Remove`, the default, or `Pass`): whether the From's display name goes to the peer, on every
  call to it. A PBX shows it; carriers look the name up themselves.
- **Toward every peer** Kamailio sets `User-Agent: edge` and `Server: edge`, removes Organization, Warning and
  `X-Edge-*`, and replaces the SDP session name (`s=edge`).

All of it is table data: adding or changing a Peer, its Secret or a fleet's format reloads the `peer`, `cred` and
`dialplan` tables with no Kamailio restart. `kubectl sip` doesn't apply a Peer's number format yet: it shows what
the routes see after it.

**FreeSWITCH keeps only its own config:** its profiles and dialplan, where an edit rolls the fleet
([configuration](freeswitch-fleet.md#configuration-from-configmaps)), and the ACLs of who may reach it, which each pod
reloads in place (`reloadacl`).

## Outbound registrations (planned)

Some carriers send inbound calls only to an address that has registered for the number, with a username and
password. The registration names one address (its `Contact`), so it belongs on the proxy, whose address is fixed,
not on a FreeSWITCH node that can drain or die. Many peers don't register at all: they recognise the edge by its
source address, or challenge each call. So this is built when the first peer needs it, as a field of that peer.

- Kamailio's `uac` module registers for each configured number and re-registers before expiry. The carrier then
  sends calls to Kamailio, which dispatches them like any other.
- Credentials come from a Kubernetes Secret. The operator renders the registrations table and loads each changed
  row over JSON-RPC (`uac.reg_refresh`).
- **Registration mode is per peer,** because carriers treat several contacts for one number differently: some try
  each one, some keep only the latest, some reject the second.
  - `single` (the default) registers from one Kamailio pod. When that pod drains, the operator moves the
    registration to another pod, in the order that carrier accepts: register the new contact first and then remove
    the old one, or remove the old one first and accept a short gap. sipbench's registrar mocks and a test call
    decide which order a carrier needs. If the registering pod fails instead of draining, the operator registers from
    another pod as soon as it sees the pod isn't ready. Registrations use a short expiry, so a carrier stops sending
    to a dead contact soon, even if nothing re-registers.
  - `perReplica` registers from every pod, so the carrier can fail over by itself. It's turned on per peer, once
    sipbench and a test call against that carrier show it accepts several contacts.
- A draining Kamailio pod that holds registrations hands them over before it goes.

## Peers on the inside network (planned)

Some peers reach the edge over a VPN into the VPC rather than over the internet, with no NAT on either side. For
them, both fleets have to use the nodes' internal addresses, for signaling and media alike. The public address that
FreeSWITCH advertises would send their RTP somewhere they can't reach.

- **FreeSWITCH:** a second SIP profile on the node's private address, advertising that address in SDP (no
  `ext-rtp-ip`). The operator publishes the fleet's members on that profile as a second dispatcher set.
- **Kamailio:** an inside listening address beside the public one. For an inside peer, Kamailio sends from it and
  dispatches to the fleet's inside set. A new listening address restarts the fleet; attaching the address touches
  the node anyway.
- **Network:** the VPN routes to the edge node subnet, and the security group opens SIP and the RTP range to the
  peer's networks. Peers allow-list the subnet, not node addresses, since nodes are replaced.
- **sipbench:** a peer mock on a second network checks that the SDP it receives carries an inside address and that
  audio flows both ways.

This stays in the one Kamailio fleet; an inside peer isn't a reason for a second one.

## What the #44 spike settled

Before the Peer resource (#46) was built on these modules, the #44 spike ran each against Kamailio 6.0.8 (the
pinned image) and sipbench's mock as a peer: a table edited, reloaded over JSON-RPC, and the next request checked,
with no restart. The config, tables and scripts are in [`hack/spike-44`](../hack/spike-44) (`run.sh` on docker
compose, `kind.sh` on the kind cluster), with their output in `hack/spike-44/results/`.

| Claim | Result |
| --- | --- |
| `permissions` address table from `db_text`, `permissions.addressReload` | Works. A new row turns a source's 403 into its peer tag (`peer_tag_avp`). Needs `load_backends 1` (no `trusted` table). |
| `htable` from `db_text`, `htable.reload <name>` | Works, for per-peer flags (`peer`) and credentials (`cred`) alike. |
| `dialplan` from `db_text`, `dialplan.reload` | Works: `2125550199` from a National peer reaches the peer mock as `+12125550199` after one rule and a reload. |
| `uac` registrations from `db_text` (`uacreg`), reloaded over JSON-RPC | Works, through the registrar's 401, with credentials from the table. With limits, below. |
| `uac_auth()` from AVPs, no `credential` parameter | Works for 407 and 401. A wrong password gets the peer's second challenge passed back, not a loop. |
| `db_text` from a projected volume (ConfigMap and Secret in one directory, with `version`) | Works on kind: the kubelet replaces the files in place (symlinks into `..data`), and a reload picks the change up. Until the reload, Kamailio keeps answering from the old table. |
| `uac.reg_enable` / `reg_disable` per pod, every pod holding the same `uacreg` | Works, with the protocol below. |
| `event_route[dispatcher:dst-down]` / `dst-up` setting a gauge | Works: `peer_destination_up{peer,uri}` goes to 0 when the peer stops answering probes and back to 1. |

What the build has to get right, none of which the module docs say plainly:

- **`db_text` caches every table unless `db_mode` is 1.** By default it reads each file once, at startup, and a
  module's reload reads that copy: the first run of the spike reloaded and saw nothing change. With
  `modparam("db_text", "db_mode", 1)` it re-reads a file whose modification time has changed. The shipped template
  needs it.
- **Render `db_text` exactly.** An empty field is NULL, so a column that may be empty is declared `(string,null)` in
  the header (`uacreg`'s `auth_ha1`, `contact_addr`, `socket`). `dialplan` refuses a NULL `attrs`, so every rule
  carries one (the peer's tag). `:` and `\` in a value are escaped (`\:`, `\\`), which every htable key
  (`carrier-a::refer`) and SIP URI needs. **A last row without a trailing newline is silently dropped**, so every
  row ends in one. Each table also needs its row in `version` (`address` 6, `dialplan` 2, `htable` 2 for each
  htable's table, `uacreg` 5).
- **The realm is optional.** With `$avp(auth_realm)` unset, `uac_auth()` answers whatever realm the peer names; set,
  it must match or the challenge goes unanswered. A Peer's credentials Secret needs only a username and password.
- **`uac.reg_reload` runs at most once per 30 s per pod** (`reload_delta`): a second one sooner fails with "Failed
  to shift records". The guard protects records that in-flight transactions still point at, so it isn't lowered.
  Change registrations one row at a time instead: `uac.reg_refresh <l_uuid>` loads an added or changed row (no
  limit), and `uac.reg_remove <l_uuid>` drops a deleted one.
- **A registration's on/off state comes from the table on every load.** `reg_refresh` and `reg_reload` reset it to
  the row's `flags`. So for `single` mode the operator renders the row disabled (`flags` 1) on every pod, and
  `uac.reg_enable` on the chosen pod, again after every refresh that touches the row. A pod that restarts comes up
  disabled, which is the safe way round. `perReplica` renders `flags` 0.
- **`reg_disable` sends nothing.** The carrier keeps the old contact until it expires. `uac.reg_unregister` sends
  `Expires: 0` at once, but leaves the pod's copy of the row with expires 0, so a later `reg_enable` there registers
  nothing until a `reg_refresh` restores the row. Moving a registration is therefore: `reg_refresh` and `reg_enable`
  on the new pod, then `reg_disable` and `reg_unregister` on the old one (or the old one first, for a carrier that
  refuses a second contact).
- **The dispatcher's event routes know only the destination's URI** (`$ru`; `$du` is empty, and there is no set ID
  or attribute). The operator renders a `dst::<uri>` key per destination into the `peer` htable to name its peer
  for the gauge's label. The series exists only after a destination's first transition, so "all of a peer's
  destinations are down" has to be written over `== 0`, not over absent series, and a removed destination's series
  stays until the pod restarts.
