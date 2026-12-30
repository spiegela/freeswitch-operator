# Kamailio: the `KamailioCluster`

A `KamailioCluster` runs the proxy fleet the same way a `FreeswitchCluster` runs the media fleet: a StatefulSet
(`<name>-kamailio`) with one pod per node on the host network, a fixed public address each, the same one-at-a-time
roll, and the operator in charge of its config. `spec.dispatch` names the `FreeswitchCluster`s it sends calls to, in
priority order. Each must set `spec.dispatcher`, whose `setID` becomes that fleet's dispatcher set. See
[`config/samples`](../config/samples/sip_v1alpha1_kamailiocluster.yaml).

## Routing

The operator renders `kamailio.cfg` from a template ([`kamailio.cfg.tmpl`](../internal/controller/kamailio.cfg.tmpl))
into an immutable ConfigMap named by its hash. It routes:

- **A new call from a peer** to the first set in `spec.dispatch` with an active node, round-robin within it
  (`ds_select_routes`), unless a [SIPRoute](routes.md) picks other fleets or refuses it. It fails over on `503` or no
  answer to the set's next node, then to the next set.
- **A new call from a FreeSWITCH node** to the [Peers](peers.md#a-peers-destinations) of the route that allows it: the
  outbound rule its number takes, or the inbound rule whose call it bridges out ([outbound calls](outbound.md)). An
  outbound rule can also name an [IVR application's](ivr.md#transferring-a-call-to-an-application) fleet. An OPTIONS
  to a Peer by name goes to the Peer's first destination up. Anything else gets `403 No Route`.
- **In-dialog requests** along their route set. One without Kamailio's route, or a CANCEL that matches nothing, gets
  `481` (a stray ACK is dropped).
- **OPTIONS keepalives from peers** (no user part), answered by Kamailio itself: `200` with an `Allow` header while
  any set has an active node, `503` while none has or while the pod drains, so peers route elsewhere.
- **Methods a call doesn't use** (MESSAGE, SUBSCRIBE, PUBLISH, REGISTER, PRACK, ...), in a dialog or out of one,
  get `405` with the same `Allow` list (INVITE, ACK, BYE, CANCEL, OPTIONS, INFO, UPDATE, REFER, NOTIFY), and no node
  sees them. A MESSAGE to `api+<command>` once ran an API command (CVE-2026-116779), and the edge has no use for
  chat; FreeSWITCH's profiles turn it off too (`enable-chat`). There's no PRACK because the profiles don't offer
  100rel, and no REGISTER until the edge has a registrar (#79).

**Timers.** Requests it relays wait RFC 3261's 32 s. A new call fails over after 5 s without any answer, and the
dispatcher's probes use the same 5 s. A `503` takes a node out of rotation at once. Silence alone doesn't, since a
node is also silent when it discards a request it can't parse, and one malformed INVITE would otherwise empty the
fleet. So a node that has stopped answering leaves rotation after two missed probes, 15 to 25 s. A `503` from the
last node is passed on as `503`.

**The route back from FreeSWITCH.** With a bind address of its own (an [address pool](address-pools.md) that gives
it one), Kamailio advertises the bind address's route name to FreeSWITCH instead of the node's address:
`<address, with dashes>.<name>-kamailio-route.<namespace>.svc.<cluster domain>`, such as
`172-18-255-204.proxy-kamailio-route.telephony.svc.cluster.local`. The name follows the address, not the pod: the
operator keeps it in a headless Service with no selector and an EndpointSlice it writes, pointing at whichever pod
holds the address, and at the last one that did while none does. So a Kamailio restarting in place is found where it
was, and FreeSWITCH's in-dialog requests retransmit until it answers, rather than failing at once on a name that
doesn't resolve; a replacement on another node is found as soon as it has its address; and after a
[takeover](#on-a-fenced-node) the calls that were up route through the standby that took the address, which answers
to the name as its own. A call FreeSWITCH recovers on a spare after Kamailio's node is lost (both on one node, as on
a one-node cluster) sends its re-INVITE and BYE to the name, which reaches whichever Kamailio has the address next.
Each pod also keeps its own name, `<pod>.<name>-kamailio-route...`, which FreeSWITCH got before address names
existed: dialogs recorded with it still route through that pod. Without a bind address Kamailio has one listener and advertises its public address on both sides: a
pool's address moves with the pod. The start script finds the cluster domain in the pod's DNS search list, and falls
back to the address if it can't.

Everything Kamailio sends FreeSWITCH leaves from the pod's own address, the dispatcher's OPTIONS probes included;
only peers see the bind address. Sent from the bind address, a request can be translated by the node on its way out
(kind's nodes do it), and the translation outlives the address: once the address has moved on, it catches
FreeSWITCH's replies to the pod's own address and sends them nowhere.

Kamailio takes both names as its own (an `alias`), so calls set up through a name keep routing through the pod after
a restart that came up without a bind address. A Kamailio from before this
was built doesn't know the name: rolling the operator back while calls set up through the name are up loses their
in-dialog requests (each loops back into Kamailio until `483`, or is dropped as untrusted), so let those calls end
first.

## What it refuses

- **Sources no peer claims,** once the fleet has a [Peer](peers.md#recognising-a-peer) (or a deprecated
  `spec.trustedPeers` entry). Only the Peers' sources and the fleet's own FreeSWITCH nodes get any answer. A request
  from anywhere else, in a dialog or not, is dropped before Kamailio answers anything, so a scanner learns nothing and
  a forged route set can't make Kamailio relay for a stranger. With no Peers every source is taken. A peer's request
  loses any `X-Edge-*` header it carries, and a new call gains `X-Edge-Peer: <the Peer's name>` and `X-Edge-Refer`
  ([per-peer behaviour](peers.md#per-peer-behaviour)). A request from a
  source several Peers share that meets none of their `spec.match` rules gets `403`. The fleet's nodes are the dispatcher list's, which Kamailio reloads only
  `reloadDelaySeconds` after the operator writes it (the kubelet's time to update the mounted file): so the operator
  also admits each listed node's address at once, over JSON-RPC (`htable.seti admitted`, entries kept 15 minutes),
  and a FreeSWITCH that has just moved to a new node, with calls, isn't dropped meanwhile. A fleet with
  `spec.recovery` re-invites the calls it recovers before its pod is ready, so before any list names it: the
  operator admits each starting pod's address too, from the moment the pod is placed on a node
  ([call tracking](call-tracking.md)). It guards signaling only: carriers send media straight to FreeSWITCH, often
  from other addresses (Twilio signals from `/30`s per edge and sends media from `168.86.128.0/18`), so the firewall
  in front of the FreeSWITCH nodes' RTP range must admit those. The sources are a table (below), so changing them
  reaches the pods live.
- **Headers FreeSWITCH would silently discard:** a From or To with a display name outside quotes holding anything
  but token characters (a comma, `@`, UTF-8), or a bare URI with a comma or question mark, gets `400`.
- **Unsupported extensions:** a request that requires one gets `420`.
- **Unsupported URI schemes:** a Request-URI that isn't `sip`, `sips` or `tel` gets `416`.
- **Plain signaling or media from a Peer that must encrypt it:** `403 TLS Required` with `transport: TLS`,
  `488 SRTP Required` with `media.encryption: Required` ([TLS and SRTP](tls-srtp.md)).
- **Calls a route refuses,** and outbound calls no route allows ([routes](routes.md), [outbound calls](outbound.md)).

It also inserts `Max-Forwards: 70` when missing and takes messages up to 64 KB over UDP and TCP (Kamailio's
defaults stop at 32 KB). Every refusal and silent drop is counted and logged ([metrics](metrics.md)).

`make check-kamailio-cfg` runs `kamailio -c` on rendered cases in the pinned image, in the lint workflow.
`make check-kamailio-trust` runs Kamailio on the address tables the operator renders: with no Peers a source gets an
answer, with Peers elsewhere it gets none, and after a row for it and a reload (no restart) it gets one again; with
two Peers sharing its network, an INVITE that meets neither's rule gets `403` and one that meets either goes on.
`make check-kamailio-name` checks that, with a bind address, FreeSWITCH gets the address's name in Record-Route,
that Kamailio, and another pod that takes the address over, take requests routed to that name as their own, and that
the pod's name stays its own (in the lint workflow too). `make check-kamailio-routes`, `-peers`, `-behaviour`,
`-outbound`, `-srtp` and `-tls` check the features their names say.

## Membership and peers are live

Kamailio's data is a set of `db_text` tables in one directory per fleet: the operator's ConfigMap
`<name>-kamailio-dispatcher` (the dispatcher list, the `permissions` address table, the `peer`, `peermatch` and
`route` htables, the `dialplan` table, `db_text`'s `version` table and, with TLS, `tls.cfg` and the Peers' CA bundles)
and the Secret `<name>-kamailio-credentials` (the `cred` htable, and the served certificate with its key), projected
together and mounted as a directory. The modules that read them load whether or not anything is in them, so a change
to the data never changes the config.

- **The dispatcher list.** Each `FreeswitchCluster` publishes its own; the `KamailioCluster` combines its fleets'
  lists, with every destination flagged for probing (Kamailio's probes take a dead node out on their own), then the
  Peers' destinations, a set each from 100 up ([peers](peers.md#a-peers-destinations)). A Kamailio pod knows a
  request as one of the fleet's (`route[FROM_NODE]`) by its source address alone, in the fleets' sets only: a node's requests over TCP come from any
  port. A fleet that is missing, has no `spec.dispatcher`, or reuses another's `setID` is left out and named in the
  `SetConflict` condition.
- **The address table** maps each source a [Peer](peers.md#recognising-a-peer) (or a `spec.trustedPeers` entry)
  claims to its tag, the Peer's name. With none, it holds every address, untagged (two `/1`s per family: the
  `permissions` module stores a `/0` as a single address). A Peer's DNS names are resolved by the operator, again at
  their TTL, and render as their addresses.
- **The `peer` htable** names each Peer's dispatcher set (`set::<peer>`) and each destination's Peer (`dst::<uri>`,
  the gauge's label), and holds each Peer's and fleet's settings (`p::<peer>::…`, `f::<set>::…`). It reloads before
  the dispatcher list, so a set is never in the list unnamed.
- **The `peermatch` htable** holds the rules that tell apart Peers sharing a source
  ([peers](peers.md#recognising-a-peer)). Empty unless some do.
- **The `route` htable and the `dialplan` table** hold the [SIPRoutes](routes.md#how-it-renders) attached to the
  cluster: which rule a called number or name takes, and each rule's rewrite. A call they don't match goes to
  `spec.dispatch` as before. `dialplan`, which also holds the Peers' and fleets' number formats, is reloaded before
  `route`, and `route` waits until every pod holds it.
- **The `cred` htable** holds the digest credentials of Peers and of routes' backends, from their Secrets
  ([peers](peers.md#what-48-built)). Its hash is keyed with the fleet's token.
- **`tls`,** once a certificate is served, is `tls.cfg`: the edge's certificate and a client profile per TLS Peer
  ([peers on TLS](tls-srtp.md#peers-on-tls)).

The loop is the same for every table, each with its own hash pair in `status.tables`. When a fleet's destination
leaves, the operator marks it inactive on every ready Kamailio pod at once, by pod address. Once `reloadDelaySeconds`
have passed since a table changed (`status.tablesUpdatedAt`), it has each pod reload that table (`dispatcher.reload`,
`htable.reload peer` / `peermatch` / `route` / `cred`, `permissions.addressReload`, `dialplan.reload`, `tls.reload`),
reads it back (`dispatcher.list`; `htable.dump`; `permissions.addressDump` and `subnetDump`; `dialplan.dump`), and
reloads again every 10 s until every pod holds it (`reloadedHash` equal to `hash`). Only a table that changed is
reloaded. Each dispatcher reload keeps out of rotation the destinations a pod held inactive before it (failed probes,
or a drain); Kamailio's own reload would put them back.

`db_text` has to load before `htable` and `permissions`, or they find its cache uninitialised and Kamailio won't
start. It needs `db_mode` 1, or a reload reads its cached copy of the file; the `permissions` module needs
`load_backends` 1 (the address table only). One renderer writes every table: an empty field is NULL, `:` and `\`
are escaped (an IPv6 address needs it), and every row ends in a newline, since `db_text` silently drops a last row
without one. A table Kamailio can't load stops it starting, so the renderer is tested against the pinned image
(`make check-kamailio-cfg`, `make check-kamailio-trust`).

## What restarts

Membership and peers reload live, `spec.trustedPeers` among them. Everything in the rendered config and the pod
template restarts: listening ports, loaded modules and their parameters, the routing script, the order of
`spec.dispatch` (the sets are in the routing), `spec.capture`, and `spec.tls`: adding it, its first served
certificate, and its `port` or `serverName`. A renewed certificate and the Peers' TLS settings reload live. Upgrading
to the release with Peers rolls the fleet once (the `permissions` module in place of the `ipops` check, and the tables
directory a projected volume); a fleet with `spec.trustedPeers` takes the same sources after it as before, and gets a
`Deprecated` condition until each entry is a Peer. A change to one of those makes a new config snapshot and a new
template, and the fleet rolls one pod at a time. That is cheap, because a Kamailio drain is short.

## JSON-RPC is authenticated

Kamailio's JSON-RPC has no authentication of its own, and NetworkPolicy doesn't apply to host-network pods. So the
operator keeps a random token in a Secret (`<name>-jsonrpc`), the pods get it as an environment variable, and the
HTTP route answers `401` to any request without it; HTTP to the public SIP port gets no answer at all. The pods
read the token only at start, so the pod template carries its hash: replacing the token rolls the fleet. The RPC
listener binds to the pod's own address only (on the host network, the node's private address). Keep the port
closed in the security group too. A `FreeswitchCluster`'s `jsonrpcURL` remains for a Kamailio you run yourself,
without a token.

## TLS

`spec.tls` adds a SIP over TLS listener on the peer side: `port` (5061), `serverName` (the name peers use, which the
certificate must hold), `dnsNames`, and `certificateSecretRef`, or a cert-manager issuer named in the cluster's
annotations. The listener starts once a certificate that passes the operator's checks is served; `CertificateReady`
says whether one is, and `status.tls` shows it. `spec.media.minimumEncryption: Required` refuses Peers that can send
plain RTP and don't say why, and `status.plainMediaPeers` lists every Peer that can. [TLS and SRTP](tls-srtp.md) has
the rest.

## SIP capture

With `spec.capture` set, every pod sends a HEPv3 copy of each SIP message it sends or receives to a collector over
UDP (Kamailio's `siptrace`, mirroring at the network layer), for the [call tracer](call-tracing.md) or Homer. The
address may be a name, resolved as Kamailio sends; copies are never waited on. Give Kamailio its own `captureID`.
It is in the rendered config, so setting or changing it rolls the fleet. `make check-kamailio-capture` checks a
collector gets the copies.

## Drains

Kamailio holds transactions, not calls, so a drain is short (`drain.maxDrainSeconds`, default 40). The `preStop`
hook makes the pod unready and sets a shared variable over JSON-RPC, so new calls from peers get `503` (they retry
another Kamailio) while FreeSWITCH's own requests and in-dialog requests still pass. It then waits until `tm.stats`
shows no open transactions. Calls already up hold no transaction: their in-dialog requests follow the node's
address to the replacement pod. The dispatcher's own probes count as transactions, so with dead destinations a drain
can run to its limit.

## On a fenced node

A fenced node (the `sip.instruments.com/fenced` label, put there by a failover of either fleet or by hand) counts as
failed, and its pool takes its addresses off it. So the operator deletes a Kamailio pod there at once, with no drain,
and the StatefulSet starts the replacement on another node. Kamailio pods never schedule onto a fenced node.

That also gives an active and a standby on one address. Run more replicas than the pool has addresses, with
`externalAddress.required` (the default): the pod with no address waits to start Kamailio, and when the active's node
is fenced the pool moves the address to it, as long as the pool may take addresses off a fenced node (`Authoritative`
fencing, or `allowAdvisoryFencing`: see [address pools](address-pools.md)). The standby then starts Kamailio.

A standby is never ready, so the fleet doesn't count it. Readiness needs Kamailio running in the pod as well as the
SIP port answering: on a node that comes back, the lost pod's Kamailio can hold the port for a few seconds while it
drains, and the new standby waiting there would otherwise read ready, be probed, and be failed over. A roll replaces it first, then the active without waiting
for it. Deleting the active frees the address, which goes to the standby, and the roll waits for that pod to become
ready before it goes on. `Ready` and `Degraded` compare the ready pods with the replicas less the standbys, so the
fleet is `Ready` with its standby waiting. A pod counts as a standby only while the pool is settled: every address is
bound for pods on its node, fenced, or in a conflict. While any address is free, idle, still binding, in error, or
claimed for a pod that has since moved, every waiting pod counts as unready, so the roll never takes down a second
active while the first one's address is on its way.

## Health and failover

The operator decides each Kamailio pod's health as it does a FreeSWITCH member's
([health and failover](freeswitch-fleet.md#health-and-failover)), from the same `NodeLost` and `NotReady` signals and
one of its own in place of `SIPUnreachable`:

| Signal | Fails when |
| --- | --- |
| `RPCUnreachable` | `rpcProbe.failureThreshold` HTTP requests in a row to the pod's JSON-RPC port, one every `periodSeconds`, get no answer within `timeoutSeconds` (by default 3, 2 s and 2 s, as FreeSWITCH's `sipProbe`) |

Any HTTP answer counts: without the pod's token Kamailio answers `401`, which shows it running and reachable. A SIP
probe wouldn't do here, since once the fleet has Peers Kamailio drops the operator's requests unanswered. Only pods
that have been ready are probed, so a standby waiting for an address is Healthy, not Suspect.

```yaml
spec:
  failover:
    mode: Automatic        # Detect (the default) reports health and fails over only an annotated pod
    signalsRequired: 2     # 1 or 2
    failAfterSeconds: 5
    notReadySeconds: 20
    rpcProbe: {periodSeconds: 2, timeoutSeconds: 2, failureThreshold: 3}
```

Failing a pod over records it in `status.lastFailover`, fences its node, so the pool moves the address (to the
standby, if there is one), and deletes the pod at once. Each member's verdict is in `status.members[].health`, and
the `MembersHealthy` condition sums them up. As for FreeSWITCH, `sip.instruments.com/fail-over=true` on a pod fails it
over whatever the mode, automatic failovers go one at a time, and the operator never unfences. A failover is done
once a pod other than the failed one has become ready since it started (the standby, or a replacement on a spare
node); until then another automatic failover waits, so one with nowhere to go doesn't fence node after node. The
alerts on member health and failover cover Kamailio fleets too (their `kind` label says which).

### How fast a standby takes over

The failover starts as a FreeSWITCH member's does
([how fast a lost node is failed over](freeswitch-fleet.md#how-fast-a-lost-node-is-failed-over)), with the JSON-RPC
probe in place of the SIP one: once the node's lease and `rpcProbe` both count, plus `failAfterSeconds`. With the
defaults that is 11 to 20 s after the node goes dark; with kind's fast settings (10 s node leases, `rpcProbe` every
1 s with a 1 s timeout and a threshold of 2, `failAfterSeconds: 2`) 4 to 6 s. The rest takes about 2 s: the fence
and the delete, the pool moving the address to the standby's node, the standby's start script finding it (it looks
each second), Kamailio starting, and the next readiness probe (every 2 s).

On kind, sipbench's `proxy-node-lost-mid-call` measured the standby ready 8.1 to 8.6 s after the active's node went
dark with the fast settings (three runs; the failover started 5 to 6 s after), and 15 s with the default probe. The
calls that were up kept their audio throughout, since media never runs through Kamailio, and a new call placed
straight after connected.

## One Kamailio fleet by default

Per-peer behaviour belongs as data in one fleet, not a fleet per peer. Because a `FreeswitchCluster` publishes its
membership as a ConfigMap, more than one `KamailioCluster` can dispatch to the same FreeSWITCH fleet. That is for
isolation: a lane whose bad config or overload can't reach the other, or that upgrades on its own schedule.

## Not yet

- Rate limiting of scanners (`pike`, #57).
- Refusing a source whose requests the nodes keep discarding. It needs known peers exempted, so a carrier isn't cut
  off for a few bad calls.
- Replies from the right address without a pool. Kamailio listens on `0.0.0.0` and advertises the public address,
  so a reply leaves from whatever address the kernel picks, unless its pool gives the pod a `bind-address` to listen
  on ([address pools](address-pools.md)).

Outbound registrations (#50) and peers on the inside network are [planned](peers.md#outbound-registrations-planned).
