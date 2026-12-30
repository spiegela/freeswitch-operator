# Outbound calls

Calls out (#51, built): calls our backends place (voice agents' callbacks, IVR notifications, eONE's dialers) going out
to peers through the edge, and inbound calls a route sends on to a Peer. It extends [routes](routes.md) to the other
direction and builds on [Peers](peers.md): their destinations (#49), number formats, hosts and credentials (#48). The
[review decisions](#decided-in-review) settled the open questions on 2026-12-04; one of them (dial codes) stays an
assumption until the eONE team confirms it.

Before #51, FreeSWITCH's `backend` context answered every call a backend placed with `403 Outbound not configured`,
and a FreeSWITCH node reached a peer only through sipbench's `peer+<peer>+<user>` stand-in, which inbound routes to
a Peer replaced.

## Decisions

1. **Kamailio decides; FreeSWITCH stays fixed.** The `backend` context sends every call to Kamailio with the
   backend's headers kept. Kamailio picks the rule, checks the caller ID, admits the call and picks the peer. Routes
   are data in the existing `route` htable. No FreeSWITCH XML is generated, and no route block is written per route.
2. **Default deny.** A new call from a FreeSWITCH node that no outbound rule matches is refused with
   `403 No Route` and counted. That closed the path #49 left open, where a node's request to any other host was
   relayed there.
3. **The edge owns the caller ID.** A rule's `SetCallerID` lists the numbers the deployment owns. The backend may
   pick one of them. Any other number is replaced by the rule's default, or refused when the rule has no default.
4. **Admission in Kamailio,** with the `dialog` module's profiles: an outbound limit per fleet (503), and a cap per
   Peer (503). There are no caps per route (decided 2026-12-01), only a gauge per route.
5. **A Peer can be an inbound route's backend.** The call still goes through FreeSWITCH, as #95 decided, and then
   out by this path. Media stays on our pool addresses.
6. **FreeSWITCH's backend profile (5080) admits only the backends' addresses,** from a list the operator writes on
   each pod. This is the same mechanism as the trunks profile's Kamailio list (#29).

## The path

```
backend ──INVITE sip:+15551230000@node:5080──▶ FreeSWITCH (backend profile, context backend)
        ──bridge sofia/trunks/+15551230000@<signaling address>──▶ Kamailio
        ──route lookup, caller ID, admission, Peer's set──▶ peer
```

- **The backend context bridges every call to Kamailio** at the signaling address of the `KamailioCluster` that
  dispatches to the fleet (the first, by name, should several; its `status.signalingAddresses[0]`, the pool address
  the active proxy holds, which moves with a failover). Where a cloud translates that address to a bind address of its
  own (an AWS pool with `privateAddress: Secondary`), it is the node address of the pod holding it instead, rewritten
  when another pod takes it over: the public address would take the call out of the network and back through the
  firewall, from an address Kamailio doesn't know as a node's. The operator writes it on each FreeSWITCH pod, as it does
  Kamailio's sources (`sip.instruments.com/kamailio-address`, reaching the pod as `FS_KAMAILIO_ADDRESS_FILE`; `none`
  when no KamailioCluster dispatches to the fleet, and the context then answers `503 Outbound Not Configured`).
  Kamailio sees a request from one of its nodes.
- **The backend's headers ride the call,** including `X-*` headers, except `X-Edge-*`. The backend context unsets
  every `X-Edge-*` header the edge reads, so a backend can't claim a route. Kamailio strips the rest of `X-Edge-*`
  toward the peer, as it does now.
- **The leg's media is the node's,** from its pool address, which peers already allow-list
  ([what a peer allow-lists](peers.md#what-a-peer-allow-lists)).
- **Outcomes come back unchanged.** A peer's final response reaches the backend with the same status code and its
  `Reason` header (the Q.850 cause), whether the call is busy (486), has no answer (480 or 408), or gets a 4xx or 5xx.
  The edge's own refusals carry a `Reason: SIP;cause=<code>;text="<why>"`. The backend context returns the peer's
  code (`proto_specific_hangup_cause`) rather than FreeSWITCH's mapping of it. Without that, a 403 would come back
  as 603. The capture (HEP) sees both legs. The backend context puts the backend's
  Call-ID on the leg out as `X-CID`, so both legs are one [call record](cdr.md) (#32).
- **A backend's transfer takes the same path,** by the same rules ([transfers](transfers.md)).

## Routes to peers

Outbound rules are SIPRoute rules whose matches say `fromBackend`. They're keyed `out::` in the `route` htable,
beside #31's `in::` keys, and walked with the same precedence: exact user, then the longest prefix, then the
narrower scope (a fleet over any), then the older route.

```yaml
apiVersion: sip.instruments.com/v1alpha1
kind: SIPRoute
metadata:
  name: outbound-us
spec:
  parentRefs: [{name: edge}]
  rules:
  - name: callbacks
    matches:
    - number: {prefix: "+1"}
      fromBackend: {fleet: voice-agents}      # {} for any fleet's calls
    filters:
    - type: SetCallerID
      setCallerID:
        numbers: ["+15550100", "+15550101"]   # E.164: the numbers we own and the carrier knows as ours
        default: "+15550100"                  # optional: without it, any other caller ID is refused
    backendRefs:                              # Peers, in failover order
    - {kind: Peer, name: carrier-a}
    - {kind: Peer, name: carrier-b}
  - name: premium
    matches: [{number: {prefix: "+1900"}, fromBackend: {}}]
    filters: [{type: Reject, reject: {code: 403}}]
  - name: eone-tenant-7001
    matches:
    - number: {prefix: "+1"}
      fromBackend: {fleet: eone, dialCode: "7001"}   # eONE dials 7001 then the number; the code is stripped
    filters: [{type: SetCallerID, setCallerID: {numbers: ["+15550170"], default: "+15550170"}}]
    backendRefs: [{kind: Peer, name: teamup}]
  - name: support-agent
    matches: [{user: {exact: "support-agent"}, fromBackend: {}}]   # a SIP user name at a voice AI platform
    filters: [{type: SetCallerID, setCallerID: {numbers: ["+15550100"], default: "+15550100"}}]
    backendRefs:
    - {kind: Peer, name: voice-ai, authSecretRef: {name: voice-ai-callbacks}}   # per-route credentials
    suspended: false                          # the kill switch
```

- **`fromBackend`** makes a match outbound, from the named fleet's nodes or from any fleet's. It can't be combined
  with `fromPeer`, and a rule's matches are all inbound or all outbound.
- **`dialCode`** (outbound only, digits, 1–8) is a code in front of the number, as eONE's media servers use to
  pick the carrier per tenant. Kamailio takes the longest code the fleet's rules name from the front of the called
  number, strips it, and routes the rest among the rules with that code only. A call that starts with no known code
  is routed among the fleet's rules with no code. A call that has a code but matches none of that code's rules gets
  403: it is never tried as a code-less number.
- **Numbers are E.164 by the time rules see them.** The fleet's format (`spec.dispatcher.numbers`) is applied after
  the code is stripped. On the way to a Peer the number is written in that Peer's format, as today.
- **`user: {exact: ...}`** reaches a voice AI platform by its SIP user name. Names never match a number format's rule
  (#48), so they pass untouched.
- **Outbound backends are Peers,** or, for an [IVR application](ivr.md#transferring-a-call-to-an-application),
  `FreeswitchCluster`s with a `SetHeader` that names it (`X-Edge-App`). Without that header a fleet is refused: the call
  would only come back to the backends. Kamailio removes the call's own `X-Edge-*`, adds the rule's, and sends it to a
  node of those fleets, counted against the placing fleet's limit and in the rule's gauge. `SetCallerID` is still
  required, and sets the number the application sees. Inbound backends are fleets or Peers. A rule doesn't mix them.
- **Failover across Peers.** The rule's Peers' dispatcher sets, in order: their destinations, failing over on a 503
  or silence, then the next Peer's. Each branch applies its own Peer's number format, hosts, caller ID header,
  destination limits, cap and credentials, the number formats and hosts in a branch route (`TO_PEER`), as
  `TO_FLEET` does for fleets.
- **`Reject`** works as inbound (`premium` above). Default deny means a backend's call needs a rule that allows it,
  so `Reject` is for carving an exception out of a broader prefix.
- **`kubectl sip route --from-fleet <name>`** answers outbound questions: the dial code taken off, the rule, its
  caller ID policy, and the Peers in order, or the refusal.

### Inbound to a Peer

#95 decided that an inbound route to a Peer goes through FreeSWITCH. TeamUp's case (four numbers to a voice AI
platform, the rest to the fleet) is:

```yaml
  - name: ai-numbers
    matches:
    - {user: {exact: "+15550191"}, fromPeer: teamup}
    - {user: {exact: "+15550192"}, fromPeer: teamup}
    - {user: {exact: "+15550193"}, fromPeer: teamup}
    - {user: {exact: "+15550194"}, fromPeer: teamup}
    backendRefs: [{kind: Peer, name: voice-ai}]
```

- Kamailio sends the call to a `spec.dispatch` fleet with `X-Edge-To-Peer: voice-ai` and `X-Edge-Route`. The
  fleet's fixed `trunks` extension (sipbench's `to-peer`) bridges it back through Kamailio to
  `sip:<user>@voice-ai`. This replaced `bench-to-peer` and its `peer+<peer>+<user>` numbers.
- **Kamailio accepts a node's call to a Peer by name only when the `X-Edge-Route` names an inbound rule with that
  Peer as its first backend.** FreeSWITCH copies that header from the inbound leg, which Kamailio wrote, and the backend
  context removes it from backends' calls. Anything else from a node is routed by the outbound rules, or refused.
- **The caller ID passes through.** It is the real caller's, and `SetCallerID` is outbound only. The Peer's number
  format and hosts apply.
- Unmatched numbers keep going to `spec.dispatch`, as now.

## Caller ID policy

Carriers label calls ("Scam Likely") and attest them for STIR/SHAKEN by the calling number. A deliberate caller ID
from numbers our carrier account holds is what gets outbound calls answered. The edge doesn't sign calls. The
originating carrier does, and it gives full (A) attestation only when it knows the number as the customer's.

- **The caller ID is the From user** the backend sends, in its fleet's format, made E.164.
- **`SetCallerID.numbers`** is the list the backend may choose from: up to 1000 E.164 numbers per rule, each a key
  in the `route` htable (`r::<rule>::cid::<number>`), so checking costs one lookup.
- **A number in the list goes out as is.** Any other number is replaced by `default`. With no `default`, the call
  is refused with `403 Caller ID Not Allowed`. Both outcomes are counted (`kamailio_caller_id_total{route,outcome}`:
  `kept`, `replaced`, `refused`, and `transfer` for a transfer leg sent with the caller's number,
  [#52](transfers.md#caller-id-on-a-transfer)).
- **An outbound rule must have `SetCallerID`.** CEL enforces this, so no call leaves with a number nobody chose.
- **Where the peer takes it:** the From user, in the Peer's number format, with the Peer's From host (`hosts.from`).
  This is TeamUp's shape (#50: no `P-Asserted-Identity`), and every peer known today takes it there. A Peer field for
  PAI comes with the first peer that needs it ([decision 2](#decided-in-review)).
- **What the backend can't send:** Kamailio removes `P-Asserted-Identity`, `P-Preferred-Identity`, `Remote-Party-ID`,
  `Privacy`, `Identity` and `Diversion` from a backend's call. These could otherwise carry another number past the
  check. FreeSWITCH would take a backend's `P-Asserted-Identity` number as the caller ID, so the `backend` context sets
  it from the From user: the number checked is the one the backend put in From.
- **The display name** is removed toward the peer, unless the Peer has `callerName: Pass`
  ([#52](transfers.md#decided-in-review), for a PBX that shows it). Carriers show a name from their CNAM lookup of the
  number, not ours, and a free-text name is one more thing a backend could put on a call.
- **No anonymous calls in #51.** Withholding the number (`Privacy: id`) needs PAI toward the carrier, and no
  current use case asks for it.

## Default deny, dialling codes and the kill switch

What Kamailio does with a new request from a node, in order:

| Step | Refused with | Counted as (`rejected_requests_total{reason}`) |
| --- | --- | --- |
| An inbound route's call to its Peer (above) | | |
| Strip the dial code, normalise the number, find the outbound rule | `403 No Route` | `no_route` |
| The rule is `suspended` | `403 Route Suspended` | `suspended` |
| The rule's `Reject` | its code | `route` (as #31) |
| `SetCallerID` | `403 Caller ID Not Allowed` | `caller_id` |
| The fleet's outbound limit | `503 Outbound Limit` | `fleet_limit` |
| Each Peer branch: its destination limits, SRTP keys in the offer if it [requires them](tls-srtp.md#srtp), then its cap | skipped; if none is left, `403 Destination Not Allowed`, `488 SRTP Required` or `503 Peer Limit` | `destination`, `srtp_required`, `peer_limit` |

- **With no destination up,** the answer is `503 No Peer Destination Available`, or `503 No FreeSWITCH Available` when
  the rule sends the call to an [IVR application](ivr.md). Both are counted as `no_destination`.
- **OPTIONS from a node** to a Peer by name still go on (keepalives). Other requests outside a dialog get 403.
  Requests inside a dialog follow its route set, unchanged.
- **The kill switch is `suspended: true` on a rule.** New calls are refused at once, and calls in progress are left
  alone: their in-dialog requests never consult the rule. "At once" is the reason it doesn't wait on the table loop.
  The kubelet can take a minute or more to update the mounted file. So the operator also pushes the change to every
  ready pod over JSON-RPC, into a memory table of its own (`htable.sets suspended <rule> 1`, or `0` to lift it),
  which Kamailio reads before the file's key: a table reload can't undo it, and an entry expires after an hour, by
  when the file has caught up. `kubectl sip route` shows the rule's file key.

## Admission

Kamailio's `dialog` module tracks outbound calls only: `dlg_manage()` on an admitted call, with the call counted in
three profiles.

| Profile | Key | Limit | Answer when full |
| --- | --- | --- | --- |
| `fleet_out` | the node's fleet (its dispatcher set) | `FreeswitchCluster` `spec.dispatcher.maxOutboundCalls` | `503 Outbound Limit` |
| `peer_out` | the Peer | `Peer` `spec.maxCalls` | that Peer is skipped, then `503 Peer Limit` |
| `route_out` | the rule | none: a gauge | |

- **A fleet limit, so a runaway campaign can't take inbound capacity.** It counts calls the fleet's backends place
  (inbound-to-Peer bridges count against the Peer only). Unset means no limit beyond FreeSWITCH's `max_sessions`.
  The limit is a value in the `peer` htable (`f::<set>::maxout`), so changing it is a reload, not a restart.
- **A cap per Peer** applies to any Peer, but it exists for customer PBXes ([below](#pbx-peers)). It counts every
  call the edge sends to the Peer, including inbound bridges.
- **Gauges:** `kamailio_outbound_route_calls{route}`, `kamailio_outbound_fleet_calls{fleet}` and
  `kamailio_outbound_peer_calls{peer}`, set from the profiles' sizes when a call is admitted (and its Peer changes
  on failover) and in the dialog's `end` and `failed` event routes. Calls refused by a limit are counted as above.
  An alert fires when calls out have been refused at a limit for 5 minutes (`OutboundCallsAtLimit`, `fleet_limit`
  or `peer_limit`).
- **The count lives in the active proxy.** When the standby takes over, it starts from zero. For as long as the
  calls that were already up last, a fleet can briefly hold up to twice its limit ([decision 4](#decided-in-review)).
  A dialog whose BYE never passes (a node lost and not recovered) is ended by the dialog's own timeout, 4 hours
  ([decision 4](#decided-in-review)).

## PBX peers

A customer PBX can be the route: it dials the far end from its own numbers, so the called person sees a number they
know. The PBX trusts the edge, so the edge guards its trunk.

```yaml
kind: Peer
metadata: {name: acme-pbx}
spec:
  parentRefs: [{name: edge}]
  sources: [198.51.100.20/32]
  destinations: [{uri: "sip:198.51.100.20:5060"}]
  hosts: {from: pbx.acme.example}           # the From the trunk expects (#48)
  maxCalls: 10                              # the cap
  allowedDestinations:
    prefixes: ["+1"]                        # nothing international
    except: ["+1900", "+1976", "+1876", "+1809", "+1284"]   # premium rate, and NANP's one-ring-scam countries
```

- **`allowedDestinations`** is checked on the E.164 number before the Peer's branch is built: the number must
  start with one of `prefixes` and none of `except` (the longer prefix wins). A Peer without it allows any number
  its routes send. A refused branch is skipped, so the rule's next Peer can take the call.
- **Prefix lists, not built-in categories.** "International" and "premium rate" depend on the country, and keeping
  a numbering database is not this operator's job. The docs carry a recommended NANP list: `+1900`, `+1976`, and
  the Caribbean `+1` area codes that are separate countries, a common toll-fraud target.
- **The From the trunk expects** is the route's `SetCallerID` (the PBX's own numbers) in the PBX's number format,
  with the Peer's `hosts.from`. Credentials, if the PBX challenges, are the Peer's or the route's.

## Per-route credentials

Moved from #48, which built a Peer's own. The case is a customer's calls to ElevenLabs logging in as a different
user than the carrier's calls do.

- **`authSecretRef` on a `kind: Peer` backendRef,** with the same keys as the Peer's (`username`, `password`,
  optional `realm`). The operator writes them to the `cred` htable in the fleet's Secret, under the rule and Peer
  (`r::<rule>::<peer>::user`, `::pass`, `::realm`). They never go in a ConfigMap. Status carries
  only a keyed hash and the reload check short digests, as for a Peer's.
- **They take precedence over the Peer's own.** On a 401 or 407 from that Peer, Kamailio reads the rule's keys
  first, then the Peer's. The rule is known on an outbound call because Kamailio picked it. On an inbound bridge it
  comes from `X-Edge-Route`. For a challenge inside the dialog, Kamailio records the rule in its Record-Route, beside
  the Peer (`;er=`).
- A missing Secret or key sets `ResolvedRefs=False` on the route's parent, naming it. The Peer's own credentials then
  answer the challenge; it goes back only when the Peer has none either. The operator re-reads the Secret every minute
  while a route names it, as it does for a Peer's.

## The 5080 ACL

From #29's comment: once outbound calls exist, anything that can reach a node's 5080 could place one. The
operator lists the backends' addresses for the backend profile, as it lists Kamailio's for the trunks profile.

```yaml
kind: FreeswitchCluster
spec:
  backends:
    serviceRefs: [{name: voice-agents}]       # ready endpoints of Services in the fleet's namespace
    sources: [10.20.0.0/24, eone-ms.internal.example]   # CIDRs or DNS names, as a Peer's sources
```

- **The list is written on each pod** (`sip.instruments.com/backend-sources`, one address per line, or `none`) and
  reaches it as `FS_BACKEND_SOURCES_FILE`. sipbench's configuration builds the `backend` ACL from it
  (`bin/kamailio-acl.sh backend`), and the backend profile applies it. Readiness runs `reloadacl` on a change, as it does for
  the Kamailio list.
- **`serviceRefs`** lists each ready endpoint's address and its node's InternalIP. The node is there because some
  networks rewrite a pod's address to its node's on the way to another node's address. kind's masquerade does, for
  any destination outside the pod range. AWS's VPC CNI doesn't, inside the VPC. It follows the backends as they
  scale, through the EndpointSlices the operator already watches for its own Services.
- **`sources`** is for backends outside the cluster (eONE's media servers), resolved, and re-resolved every minute,
  with the addresses in `status.backendSources`.
- **The fleet's own nodes are a second list** (`fleet-nodes`), for INVITEs with `Replaces` only
  ([attended transfers](transfers.md#a-backends-attended-refer)). Any other call from a node gets `403 Backends Only`.
- **Unset means `none`**: only loopback and the fleet's nodes reach 5080, so no backend can place a call. Inbound calls
  are unaffected. The ACL guards new INVITEs only, and the backend's in-dialog requests for an inbound call need that
  call.
- No fallback to "the pod network". With VPC CNI, nodes carry no pod range.

## What a peer must allow

On top of [what a peer allow-lists](peers.md#what-a-peer-allow-lists) for calls in (signaling from
`status.signalingAddresses`, media from each fleet's pool addresses):

| A peer has to | Because |
| --- | --- |
| Take calls from the signaling addresses, with our From host (`hosts.from`) | Outbound calls come from the same addresses as calls in |
| Know every number in our `SetCallerID` lists as ours | Full attestation, and calls not labelled as spam |
| Accept the caller ID in the From user (or tell us it needs PAI) | That is where the edge puts it |
| Allow our concurrent calls (at least the Peer's `maxCalls`) | Above its own limit it refuses calls the edge admitted |
| Answer OPTIONS from the edge, or be set `healthCheck: false` | Health checks take a silent destination out of rotation |
| A PBX: allow the destinations its `allowedDestinations` lets through, and nothing the PBX itself bars | The edge's limits are a guard, not a replacement for the PBX's |

## sipbench

Every case runs on kind against the peer mocks, with routes applied live (no Kamailio restart after the first
deploy). The runner plays the backend: it places calls into a node's 5080 from an address in the fleet's
`backends`.

| Scenario | Checks |
| --- | --- |
| `outbound-to-peer` | a call reaches the rule's Peer with the caller ID in From, in the Peer's format and host; a dead first Peer fails over to the second |
| `outbound-caller-id` | a listed number goes out as is; an unlisted one is replaced by the default; with no default it gets 403; a backend's PAI is stripped |
| `outbound-no-route` | an unrouted number gets 403 and is counted (a node's request to an arbitrary host, which a backend can't make, is `make check-kamailio-outbound`'s) |
| `outbound-fleet-limit` | over the fleet's limit, 503, counted; once calls end, calls go out again (the gauges are `make check-kamailio-outbound`'s) |
| `outbound-dial-code` | a tenant code picks the Peer and is stripped; an unknown code gets 403 |
| `outbound-sip-user` | a SIP user name reaches the voice AI Peer |
| `outbound-suspended` | the kill switch refuses new calls within a second, and a call in progress continues and ends normally |
| `outbound-outcomes` | busy, no answer, and a Peer's 404 and 503 reach the backend with the same code and `Reason` |
| `outbound-pbx` | the PBX trunk gets the From it expects; an international and a premium-rate number get 403; the PBX's cap returns 503 |
| `outbound-route-credentials` | a route's credentials answer the Peer's challenge instead of the Peer's own |
| `route-to-peer` | four numbers from one Peer reach the voice AI Peer through the fleet, and the rest go to the fleet |
| `raw-backend-only-from-backends` | an INVITE to a node's 5080 from a pod that isn't a backend, on a node with none, gets 403 |

The runner sends `raw-backend-only-from-backends`'s INVITE from a pod it starts on the member's node (`from:
node-pod`). With them the conformance record's outbound cases are covered: `i3f-1-directions` (calls run edge to
carrier) and `i3f-2-cli` (the caller ID, calls out included). `make check-kamailio-outbound` runs Kamailio alone
with scripted peers over the same cases, the gauges and the OPTIONS and arbitrary-host refusals included.

## Decided in review

Aaron approved the recommended answer to each question on 2026-12-04. The reasons stay here.

1. **Caller ID: replace, refuse only without a default.** A number not in the rule's list is replaced with
   `default`; a rule without `default` refuses the call (`403 Caller ID Not Allowed`). A voice agent that sends its
   own number (no PAI, its own number in From) still gets a deliberate number out, and a route that must never
   substitute leaves `default` out. The list takes exact numbers, up to 1000 per rule. Number blocks, or a list
   resource of its own, come when a list repeats or outgrows that.
   *Rejected:* always refuse (no `default`); always replace.
2. **From only.** The caller ID goes in the From user. A Peer field for PAI comes when a peer needs it: #50's
   correction removed the one PAI case, and every known peer takes From.
   *Rejected:* a `callerID.header: From | FromAndPAI` field on Peer now.
3. **The kill switch answers `403 Route Suspended`.** A kill switch is for stopping a campaign, and a 503 invites a
   dialer to retry in a loop.
   *Rejected:* `503` with `Retry-After`.
4. **Admission counts start from zero after a proxy failover.** A fleet can briefly hold up to twice its limit until
   the old calls end; dialogs time out after 4 hours. Failovers are rare and the overshoot is bounded and short. DMQ
   replication is a follow-up if limits prove tight.
   *Rejected:* DMQ now (a peer protocol between proxies); counting in FreeSWITCH per node (policy in FreeSWITCH XML
   that goes wrong whenever nodes come and go).
5. **FreeSWITCH sends a backend's call to the `KamailioCluster`'s signaling address,** written on each pod. The pool
   address is the one stable address of the active proxy and follows it without the operator acting on a failover.
   If the address agent's translation gets in the way on AWS, the fallback is the active proxy's private address,
   rewritten on each failover. It does: the first call out on AWS (2026-12-22) timed out, so a `Secondary` pool uses
   the fallback. A `Primary` pool still gets the signaling address, and calls out through one are untested: Kamailio
   has one listener there, whose Record-Route names the public address on both sides.
   *Rejected:* the `kamailio-sip` Service, which can pick a standby that has no address to send from.
6. **Dial codes: digits 1–8, the longest known code, with nothing between the code and the number. Unconfirmed
   assumption.** This is what's built, and it stays an assumption until the eONE team confirms what eONE sends. If
   eONE uses a separator (`*`, `#`), or codes of varying length that overlap numbers, or a fleet sends a code on
   some calls and not others, the match changes.
7. **The backend ACL comes from both `serviceRefs` and `sources`:** in-cluster agents by Service, eONE's media
   servers by address. Pod addresses change on every roll. Listing endpoints' node addresses too is the cost of
   working on kind and other masquerading networks.
   *Rejected:* `sources` only, kept up to date by hand.
8. **PBX destination limits are prefix lists:** `allowedDestinations` prefixes and exceptions on the Peer, with a
   recommended NANP list in these docs.
   *Rejected:* built-in categories (`international`, `premiumRate`), which mean a numbering plan per country inside
   the operator.
9. **The display name is removed toward peers.** (#52 added `callerName: Pass` for the PBXes that show it.) Carriers use
   CNAM, not our name. A voice AI peer reached by SIP user name sees the number, which is enough to identify the caller.
   *Rejected:* passing it through.
