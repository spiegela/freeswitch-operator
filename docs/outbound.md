# Outbound calls

Design for #51: calls our backends place (voice agents' callbacks, IVR notifications, eONE's dialers) going out to
peers through the edge, and inbound calls a route sends on to a Peer. It extends [routes](routes.md) to the other
direction and builds on [Peers](peers.md): their destinations (#49), number formats, hosts and credentials (#48).
Nothing here is built yet. The [open questions](#open-questions) come first in review.

Today FreeSWITCH's `backend` context answers every call a backend places with `403 Outbound not configured`, and
a FreeSWITCH node can reach a peer only through sipbench's `peer+<peer>+<user>` stand-in.

## Decisions

1. **Kamailio decides; FreeSWITCH stays fixed.** The `backend` context sends every call to Kamailio with the
   backend's headers kept. Kamailio picks the rule, checks the caller ID, admits the call and picks the peer. Routes
   are data in the existing `route` htable. No FreeSWITCH XML is generated, and no route block is written per route.
2. **Default deny.** A new call from a FreeSWITCH node that no outbound rule matches is refused with
   `403 No Route` and counted. That includes the path #49 left open: today a node's request to any other host is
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

- **The backend context bridges every call to Kamailio** at the `KamailioCluster`'s signaling address (the pool
  address the active proxy holds, which moves with a failover). The operator writes it on each FreeSWITCH pod, as it
  does Kamailio's sources (`sip.instruments.com/kamailio-address`, reaching the pod as `FS_KAMAILIO_ADDRESS_FILE`).
  Kamailio sees a request from one of its nodes, as it does for `bench-to-peer` today.
- **The backend's headers ride the call,** including `X-*` headers, except `X-Edge-*`. The backend context unsets
  every `X-Edge-*` header the edge reads, so a backend can't claim a route. Kamailio strips the rest of `X-Edge-*`
  toward the peer, as it does now.
- **The leg's media is the node's,** from its pool address, which peers already allow-list
  ([what a peer allow-lists](peers.md#what-a-peer-allow-lists)).
- **Outcomes come back unchanged.** A peer's final response reaches the backend with the same status code and its
  `Reason` header (the Q.850 cause), whether the call is busy (486), has no answer (480 or 408), or gets a 4xx or 5xx.
  The edge's own refusals carry a `Reason: SIP;cause=<code>;text="<why>"`. The backend context returns the peer's
  code (`proto_specific_hangup_cause`) rather than FreeSWITCH's mapping of it. Without that, a 403 would come back
  as 603. The capture (HEP) sees both legs. The call record is #32's; this design only makes sure the status and
  cause reach the backend and the capture.
- **Transfers keep their current path for now.** In the bench, FreeSWITCH places a transfer straight to
  `TRANSFER_HOST`. #52 routes transfers through this path, by the same rules.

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
- **Outbound backends are Peers only.** Inbound backends are fleets or Peers, but a rule doesn't mix them.
- **Failover across Peers.** The rule's Peers' dispatcher sets, in order: their destinations, failing over on a 503
  or silence, then the next Peer's. Each branch applies its own Peer's number format, hosts, caller ID header,
  destination limits, cap and credentials. Today these are applied once per call, so this moves them into a branch
  route, as `TO_FLEET` does for fleets.
- **`Reject`** works as inbound (`premium` above). Default deny means a backend's call needs a rule that allows it,
  so `Reject` is for carving an exception out of a broader prefix.
- **`kubectl sip route`** gains `--from-fleet <name>` to answer outbound questions, with the code, the caller ID
  that would go out, and the Peers in order.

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
  fleet's fixed `trunks` extension bridges it back through Kamailio to `sip:<user>@voice-ai`. This replaces
  `bench-to-peer` and its `peer+<peer>+<user>` numbers.
- **Kamailio accepts a node's call to a Peer by name only when the `X-Edge-Route` names an inbound rule with that
  Peer as a backend.** FreeSWITCH copies that header from the inbound leg, which Kamailio wrote, and the backend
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
  `kept`, `replaced`, `refused`).
- **An outbound rule must have `SetCallerID`.** CEL enforces this, so no call leaves with a number nobody chose.
- **Where the peer takes it:** the From user, in the Peer's number format, with the Peer's From host (`hosts.from`).
  This is TeamUp's shape (#50: no `P-Asserted-Identity`), and every peer known today takes it there. A Peer field for
  PAI comes with the first peer that needs it ([question 2](#open-questions)).
- **What the backend can't send:** Kamailio removes `P-Asserted-Identity`, `P-Preferred-Identity`, `Remote-Party-ID`,
  `Privacy`, `Identity` and `Diversion` from a backend's call. These could otherwise carry another number past the
  check.
- **The display name** is removed toward the peer. Carriers show a name from their CNAM lookup of the number, not
  ours, and a free-text name is one more thing a backend could put on a call.
- **No anonymous calls in #51.** Withholding the number (`Privacy: id`) needs PAI toward the carrier, and no
  current use case asks for it.

## Default deny, dialling codes and the kill switch

What Kamailio does with a new request from a node, in order:

| Step | Refused with | Counted as (`rejected_requests_total{reason}`) |
| --- | --- | --- |
| An inbound route's call to its Peer (above) | | |
| Strip the dial code, normalise the number, find the outbound rule | `403 No Route` | `no_route` |
| The rule's `Reject` | its code | `route` (as #31) |
| The rule is `suspended` | `403 Route Suspended` | `suspended` |
| `SetCallerID` | `403 Caller ID Not Allowed` | `caller_id` |
| The fleet's outbound limit | `503 Outbound Limit` | `fleet_limit` |
| Each Peer branch: its destination limits, then its cap | skipped; if none is left, `403 Destination Not Allowed` or `503 Peer Limit` | `destination`, `peer_limit` |

- **OPTIONS from a node** to a Peer by name still go on (keepalives). Other requests outside a dialog get 403.
  Requests inside a dialog follow its route set, unchanged.
- **The kill switch is `suspended: true` on a rule.** New calls are refused at once, and calls in progress are left
  alone: their in-dialog requests never consult the rule. "At once" is the reason it doesn't wait on the table loop.
  The kubelet can take a minute or more to update the mounted file. So the operator also sets the key on every ready
  pod over JSON-RPC (`htable.seti route r::<rule>::suspended 1`), as it does for admitted nodes. The table catches
  up on its next reload. Lifting it goes the same way. `kubectl sip route` and the route's status show it.

## Admission

Kamailio has no per-call state today. This adds the `dialog` module, for outbound calls only: `dlg_manage()` on an
admitted call, with the call counted in three profiles.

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
- **Gauges:** `kamailio_outbound_calls{route}`, `{fleet}` and `{peer}`, set from the profiles' sizes in the
  dialog's `start` and `end` event routes. Calls refused by a limit are counted as above. An alert fires when a
  fleet sits at its limit for 5 minutes (`OutboundLimitReached`).
- **The count lives in the active proxy.** When the standby takes over, it starts from zero. For as long as the
  calls that were already up last, a fleet can briefly hold up to twice its limit ([question 4](#open-questions)).
  A dialog whose BYE never passes (a node lost and not recovered) is ended by the dialog's own timeout, 4 hours
  ([question 4](#open-questions)).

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
  (`r::<rule>::<peer>::user`, `::pass`, `::realm`). They never go in a ConfigMap. Status and the reload check carry
  only keyed digests, as for a Peer's.
- **They take precedence over the Peer's own.** On a 401 or 407 from that Peer, Kamailio reads the rule's keys
  first, then the Peer's. The rule is known on an outbound call because Kamailio picked it. On an inbound bridge it
  comes from `X-Edge-Route`. For a challenge inside the dialog, Kamailio records the rule in its Record-Route, beside
  the Peer (`;er=`).
- A missing Secret or key sets `ResolvedRefs=False` on the route's parent, naming it. The challenge then goes back,
  as for a Peer with none. The operator re-reads the Secret every minute while a route names it, as it does for a
  Peer's.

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
  (`bin/backend-acl.sh`), and the backend profile applies it. Readiness runs `reloadacl` on a change, as it does for
  the Kamailio list.
- **`serviceRefs`** lists each ready endpoint's address and its node's InternalIP. The node is there because some
  networks rewrite a pod's address to its node's on the way to another node's address. kind's masquerade does, for
  any destination outside the pod range. AWS's VPC CNI doesn't, inside the VPC. It follows the backends as they
  scale, through the EndpointSlices the operator already watches for its own Services.
- **`sources`** is for backends outside the cluster (eONE's media servers), resolved and re-resolved like a Peer's,
  with the addresses in `status.backendSources`.
- **Unset means `none`**: only loopback reaches 5080, so no backend can place a call. Inbound calls are unaffected.
  The ACL guards new INVITEs only, and the backend's in-dialog requests for an inbound call need that call.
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
| `outbound-no-route` | an unrouted number gets 403 and is counted; a node's request to an arbitrary host is refused |
| `outbound-fleet-limit` | over the fleet's limit, 503; the gauges follow |
| `outbound-dial-code` | a tenant code picks the Peer and is stripped; an unknown code gets 403 |
| `outbound-sip-user` | a SIP user name reaches the voice AI Peer |
| `outbound-suspended` | the kill switch refuses new calls within a second, and a call in progress continues and ends normally |
| `outbound-outcomes` | busy, no answer, and a Peer's 404 and 503 reach the backend with the same code and `Reason` |
| `outbound-pbx` | the PBX trunk gets the From it expects; an international and a premium-rate number get 403; the PBX's cap returns 503 |
| `outbound-route-credentials` | a route's credentials answer the Peer's challenge instead of the Peer's own |
| `route-to-peer` | four numbers from one Peer reach the voice AI Peer through the fleet, and the rest go to the fleet |
| `raw-backend-only-from-backends` | an INVITE to a node's 5080 from a pod that isn't a backend, on a node with none, gets 403 |

The conformance record's outbound cases move to covered or partial with them: `i3f-1-directions` (outbound calls
run edge to carrier), and the caller ID case for calls out.

## Open questions

1. **Caller ID: replace or refuse?** When the backend's number isn't in the list:
   (a) replace it with `default`, and refuse only when there is none (as above);
   (b) always refuse, with no `default`;
   (c) always replace.
   *Recommended: (a).* A voice agent that sends its own number (the comment's case: no PAI, its own number in
   From) still gets a deliberate number out. A route that must never substitute leaves `default` out. Related: is
   1000 exact numbers per rule enough, or do we need number blocks (prefixes) in the list now? *Recommended:
   exact numbers now. Blocks, or a list resource of its own, when a list repeats or outgrows that.*
2. **PAI now, or only From?** (a) From only, with a Peer field for PAI when a peer needs it;
   (b) a `callerID.header: From | FromAndPAI` field on Peer now.
   *Recommended: (a).* #50's correction removed the one PAI case. Every known peer takes From.
3. **Kill switch response: 403 or 503?** (a) `403 Route Suspended`: a backend shouldn't retry;
   (b) `503` with `Retry-After`: retry later.
   *Recommended: (a).* A kill switch is for stopping a campaign, and a 503 invites a dialer to retry in a loop.
4. **Admission state across a proxy failover.** The counts are in the active Kamailio's memory.
   (a) Accept that a standby starts from zero. A fleet can then briefly hold up to twice its limit until the old
   calls end. Dialogs time out after 4 hours.
   (b) Replicate dialogs to the standby with DMQ now.
   (c) Count in FreeSWITCH instead, per node, with the operator splitting the limit across ready nodes.
   *Recommended: (a), with DMQ as a follow-up if limits prove tight.* Failovers are rare. The overshoot is bounded
   and short. (b) adds a peer protocol between proxies. (c) puts policy in FreeSWITCH XML and goes wrong whenever
   nodes come and go.
5. **Where does FreeSWITCH send a backend's call?** (a) The `KamailioCluster`'s signaling address, written on each
   pod, which follows the active proxy without the operator acting on a failover;
   (b) the active proxy's private address, rewritten on each failover (the kubelet's update lag means up to a
   minute of failed calls);
   (c) the `kamailio-sip` Service.
   *Recommended: (a).* The pool address is the one stable address of the active proxy. (c) can pick a standby,
   which has no address to send from. If the address agent's translation gets in the way on AWS, the build falls
   back to (b) and says so.
6. **Dial codes: what exactly does eONE send?** The design assumes the code is leading digits, with nothing between
   it and a 10-digit number, and that a fleet's calls carry a code (or don't) consistently. If eONE uses a separator
   (`*`, `#`) or codes of varying length that overlap numbers, the match changes. *Recommended: confirm with the eONE
   team before the build. The design takes digits 1–8 and the longest known code.*
7. **The backend ACL's source of truth.** (a) Both `serviceRefs` (in-cluster agents) and `sources` (eONE's media
   servers, outside); (b) `sources` only, with people keeping in-cluster addresses up to date by hand.
   *Recommended: (a).* Pod addresses change on every roll. Listing endpoints' node addresses, too, is the cost of
   working on kind and other masquerading networks.
8. **PBX destination limits as prefix lists, or categories?** (a) `allowedDestinations` prefixes and exceptions on
   the Peer, with a recommended NANP list in the docs; (b) built-in categories (`international`, `premiumRate`) that
   the operator maps to prefixes.
   *Recommended: (a).* (b) means maintaining a numbering plan per country inside the operator.
9. **Should the display name survive?** (a) Removed toward peers (above); (b) passed through.
   *Recommended: (a).* Carriers use CNAM, not our name. A voice AI peer reached by SIP user name sees the number,
   which is enough to identify the caller.
