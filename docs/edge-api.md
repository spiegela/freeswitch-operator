# The edge's user API (planned)

Design for M5 ("Peers, outbound calls and transfers"): which resources users write, what the operator renders from
them, and which loop keeps them true. It sets the shape that [peers](peers.md) and #31 (SIPRoute) fill in, so each
story adds fields to a resource that already has its place rather than inventing one. Nothing here is built yet.

## Decisions

1. **Two new resources: `Peer` and `SIPRoute`.** A Peer is who the edge talks to; a route is where a call goes.
   Everything else in M5 is a field of one of them, or of the `KamailioCluster` they attach to.
2. **Kamailio's tables are output, never API.** No `Dialplan`, `Htable`, `Permission` or `Registration` resource.
   One Peer spans rows in five tables; users think in peers and numbers, not in Kamailio modules.
3. **Typed fields for what peers commonly need, regex only where it is proven necessary.** Number formats are an
   enum on the Peer; a free-form rewrite exists only as a route filter.
4. **One controller.** The `KamailioCluster` reconciler watches Peers and SIPRoutes, renders the tables, reloads
   them, and writes their status, as Gateway API's gateway controller writes a route's `status.parents`. No Peer
   controller racing it for reloads.
5. **Health checks stay in the data plane.** Kamailio's dispatcher probes peers and fails over in seconds. The
   operator configures which destinations are probed and reports what Kamailio sees; it never probes, and never sits
   in the failover path.
6. **The loop is active where state lives outside Kubernetes:** outbound registrations. It picks the registering pod,
   moves the registration on a drain or a failure, and reads the registrar's answer back into status.
7. **Fields land with their stories.** The full shape is below so nothing gets painted into a corner, but each story
   adds only its own fields.

## Three layers

| Layer | Resources | Who changes it, how often |
| --- | --- | --- |
| Infrastructure | `KamailioCluster`, `FreeswitchCluster`, `SIPAddressPool` (exist) | Platform team, rarely. Changes may roll a fleet. |
| Who the edge talks to | `Peer` | When a carrier, voice AI provider or customer PBX is added or changes. Never rolls. |
| Where calls go | `SIPRoute` | When numbers, backends or policy change. Never rolls. |

The bottom two layers reload live over JSON-RPC. That is the line: anything a user changes per peer or per number is
data in a table; anything that needs a new listener, module or route block is infrastructure.

## Why not a resource per Kamailio table

The Kamailio features (permissions, dialplan, htable, uac, dispatcher, later pike and http_async_client) are the
right engine. Exposing them one-to-one would be the wrong API:

- **One fact spans several tables.** Adding a carrier writes a `permissions` row (recognise it), a dispatcher set
  (reach it), `htable` entries (its flags and credentials), `dialplan` rules (its number format) and maybe a `uacreg`
  row. As separate resources, a half-applied peer is a normal state, and nothing can validate the whole.
- **It ties the API to Kamailio.** A table resource is Kamailio's schema with YAML around it. A Peer could be served by
  something else; a `Dialplan` resource can't.
- **The tables carry internals users shouldn't set:** dispatcher set IDs, `dpid`s, probing flags, AVP names.
- **Validation needs the whole picture:** two peers claiming one address, a route naming a peer that doesn't exist,
  an htable key that no route reads. One controller rendering all tables from typed resources can check these.

## Peer

```yaml
apiVersion: sip.instruments.com/v1alpha1
kind: Peer
metadata:
  name: carrier-a                     # the peer's tag: X-Edge-Peer, metrics label, permissions tag
spec:
  parentRefs: [{name: edge}]          # KamailioCluster(s), same namespace (#46)
  sources: [203.0.113.0/28]           # recognise the peer by source address (#46)
  destinations:                       # where calls to the peer go, in failover order (#49)
  - uri: sip:sip.carrier-a.example:5060;transport=udp
  - uri: sip:sip2.carrier-a.example:5060;transport=udp
    healthCheck: false                # default true: probed with OPTIONS
  numbers:                            # how the peer writes numbers (#48)
    format: E164                      # E164 | E164NoPlus | National
    countryCode: "1"                  # with National
    requestURIHost: termination.carrier-a.example
  authSecretRef: {name: carrier-a}    # answer the peer's 401/407 at the edge (#48)
  refer: Edge                         # Edge | Pass (#48, #52)
  registrations:                      # (#50)
  - user: "+15550100"
    registrar: sip:reg.carrier-a.example
    secretRef: {name: carrier-a}
    expiresSeconds: 120
  # tls: {caSecretRef, verify}        # (#53)
  # media: {encryption: Required}     # (#54)
  # dtmf: INFO                        # (#55)
status:
  parents:
  - parentRef: {name: edge}
    setID: 101                        # its dispatcher set, from 100 up
    conditions:
    - {type: Accepted, status: "True"}
    - {type: ResolvedRefs, status: "True"}        # Secrets exist and hold the keys needed
    - {type: Available, status: "True", message: "2/2 destinations up"}
    registrations:
    - {user: "+15550100", state: Registered, pod: edge-kamailio-1, expires: "..."}
```

What each part decides:

- **The name is the tag.** #46 sketched a separate tag field; the name already is unique where it matters (one
  namespace, one parent) and is what people will search metrics and logs for.
- **`sources`** become `permissions` address rows. Two Peers claiming overlapping sources set `Accepted=False`
  (`Conflicted`) on the newer one; the older keeps working. `spec.trustedPeers` renders into the same table, each
  entry as an address row with its name as the tag, and a `Deprecated` condition on the `KamailioCluster`.
- **`destinations`** become the peer's dispatcher set. The list order is the failover order (dispatcher's priority
  algorithm). Each is probed unless `healthCheck: false`. The probe interval and thresholds stay cluster-wide,
  because the dispatcher's are global; a per-peer interval would need a second probing mechanism, so the API doesn't
  offer one.
- **`numbers`** is the peer's dialect. Inbound from the peer, numbers are normalised to E.164; outbound to it, they
  are written in its format with its Request-URI host. Inside the edge (routes, FreeSWITCH, backends) every number is
  E.164, so a route never needs to know which peer's format a number came in. Rendered as fixed `dialplan` rules per
  peer, generated from the enum.
- **`authSecretRef`** feeds `uac_auth()` through AVPs filled from the peer's credentials (the #44 spike confirms
  this works).
- **`refer`, `media`, `dtmf`** are flags FreeSWITCH acts on. Each becomes an `htable` entry, and Kamailio stamps it
  as an `X-Edge-*` header on calls to and from the peer. This is the one mechanism every per-peer FreeSWITCH
  behaviour uses (see [Extension points](#extension-points)).
- **A registered peer gets From right without a field.** The registrar on the deployment this edge replaces requires
  From to be the registered user, with the caller's number in `P-Asserted-Identity` (#50). The edge does that for any
  peer with `registrations`; it isn't a separate setting.

Left out until a peer needs it: per-destination weights and round-robin (`strategy`), `perReplica` registrations,
inside-network peers, symmetric signaling (#45 decides it, [Open questions](#open-questions)).

## SIPRoute

Shaped like Gateway API's `HTTPRoute` (#31), cut to what M5's stories use:

```yaml
apiVersion: sip.instruments.com/v1alpha1
kind: SIPRoute
metadata:
  name: support-line
spec:
  parentRefs: [{name: edge}]
  rules:
  - matches:
    - number: {prefix: "+1555010"}     # Request-URI user, after the peer's normalisation
      fromPeer: carrier-a              # optional
    backendRefs:                       # in failover order, like spec.dispatch
    - {kind: FreeswitchCluster, name: edge-east}
    - {kind: FreeswitchCluster, name: edge-west}
---
kind: SIPRoute
metadata:
  name: outbound-us
spec:
  parentRefs: [{name: edge}]
  rules:
  - matches: [{number: {prefix: "+1"}, fromBackend: true}]
    filters:
    - type: SetCallerID                # (#51) the edge owns the caller ID
      setCallerID: {numbers: ["+15550100", "+15550101"], default: "+15550100"}
    backendRefs: [{kind: Peer, name: carrier-a}, {kind: Peer, name: carrier-b}]
    maxConcurrentCalls: 50             # (#51), see Open questions
    suspended: false                   # (#51) kill switch: refuse new calls at once
  - matches: [{number: {prefix: "+1900"}}]
    filters: [{type: Reject, reject: {code: 403}}]
```

- **Inbound with no matching route** keeps today's behaviour (`spec.dispatch`), so existing clusters don't change.
- **Outbound with no matching route is refused** (403, counted). Default deny (#51).
- **Precedence:** longest prefix, then `fromPeer` over none, then the oldest route. Two rules equal on all three set
  `Conflicted` on the newer route.
- **Filters in M5:** `SetCallerID`, `Reject`, `RewriteNumber` (regex; the one escape hatch, for what the Peer's
  `numbers` enum can't say). Rendered into `dialplan` rules, ordered by prefix length.

Left out: weights across backends, time-of-day schedules (#56's screening hook covers after-hours decisions without
a recurrence engine), `SetHeader`, `drouting` and least-cost routing, cross-namespace attachment.

## What renders where

| User writes | Kamailio table | Reloaded by | Story |
| --- | --- | --- | --- |
| `Peer.sources`, `trustedPeers` | `permissions` address | `permissions.addressReload` | #46 |
| `Peer.destinations` | dispatcher list (sets 100+) | `dispatcher.reload` (exists) | #49 |
| `Peer.numbers`, `RewriteNumber`, route matches | `dialplan` | `dialplan.reload` | #48, #31 |
| `Peer` flags, route IDs, caller ID lists | `htable` `peer`, `route` | `htable.reload` | #48, #51 |
| `Peer.authSecretRef`, registration secrets | `htable` `cred`, `uacreg` (Secret) | `htable.reload`, `uac.reg_reload` | #48, #50 |
| `Peer.registrations` | `uacreg` | `uac.reg_reload`, `uac.reg_enable` per pod | #50 |

- **One `db_text` directory per fleet,** mounted from a projected volume: the non-secret tables from a ConfigMap,
  the credential tables from a Secret, so a password never lands in a ConfigMap. The volume updates in place, so the
  existing `reloadDelaySeconds` wait applies to every table, not just the dispatcher's.
- **The `admitted` htable stays memory-only.** Reloading a db-backed table replaces it, so peer data goes in its own
  htables.
- **Modules load whether or not a Peer exists.** Adding the first Peer must not roll the fleet. M5's first release
  changes the rendered config once (permissions in place of today's `ipops` check), then data does the rest.
- **FreeSWITCH's side is one fixed extension** the operator ships, acting on `X-Edge-*` headers. No per-peer or
  per-route XML is ever generated.

## The reconcile loop

The `KamailioCluster` reconciler gains watches on `Peer`, `SIPRoute` and the Secrets they name, mapped to their
parents, as it already watches `FreeswitchCluster`. Each pass:

1. **Collect** the Peers and routes attached to this cluster; validate them as a whole (overlapping sources, refs
   that don't resolve, conflicting rules). Invalid ones are left out and say why in their `status.parents`; valid
   ones keep working.
2. **Render** each table and hash it.
3. **Write** the changed ones to the ConfigMap and Secret.
4. **Reload** each changed table on every ready pod once `reloadDelaySeconds` have passed, then read it back and
   retry until every pod holds it. This is today's dispatcher loop (`dispatcher.go`: write, wait, reload, verify,
   `status.dispatcherHash` / `dispatcherReloadedHash`), generalised to a list of tables with a hash pair each.
5. **Report:** `status.parents` on each Peer and route, `status.tables` on the cluster.

Changes coalesce in the work queue, and only changed tables reload, so a burst of edits costs one reload per table.

### Health checks: Kamailio detects, the operator reports

A reconcile loop is the right place for *desired* state and the wrong place for *detection*:

- **Speed.** The dispatcher probes every 10 s and drops a destination after two misses, per pod, and a `503` drops
  it at once. An operator-driven failover would add a watch, a render and a file sync on top of detection.
- **Source address.** Peers allow-list the edge's signaling address. Kamailio's probes come from it; the operator's
  would come from a pod address, or, behind #45's load balancer, a NAT egress the peer may refuse.
- **Blast radius.** With the operator down, routing must still fail over. The data plane can't depend on it.

So the operator's part is to set the probing flag per destination (`healthCheck`), and to observe:
`event_route[dispatcher:dst-down]` and `dst-up` set a gauge per destination in Kamailio's own metrics
(`peer_destination_up{peer,uri}`), which carries the detail and drives the alert when all of a peer's destinations
are down (#49). The reconciler reads `dispatcher.list` on its periodic pass and sets the Peer's `Available`
condition, writing status only when the count changes, so a flapping destination costs metrics samples, not API
writes.

### Registrations: where the loop is active

Registrations are state at the carrier, which Kubernetes can't see, so here the operator does drive:

- **It picks the registering pod** (in `single` mode, the first ready pod), enables the registration there with
  `uac.reg_enable` and disables it on the others. All pods hold the same `uacreg` table; only one sends.
- **It moves the registration** when that pod drains or goes unready: unregister-all (`Contact: *`, `Expires: 0`)
  first where the carrier keeps stale bindings (#50's comment), then register from the new pod.
- **It reads `uac.reg_info`** back into the Peer's `status.parents[].registrations` and a metric.

The operator already reaches every pod over JSON-RPC and already tracks readiness, so this needs no Lease or leader
election in the pods (#45 suggested one). If the operator is down, the registered pod keeps refreshing; only a move
waits for it.

## Expressiveness against efficiency

- **Name the common case; escape only where proven.** Enums for number format, REFER handling, transport,
  encryption and DTMF cover the peers we know of. One regex filter, on routes, covers the rest. A new enum value is
  cheaper for users than a regex they have to get right.
- **Normalise at the boundary.** Numbers are E.164 inside. Peers translate in and out, so routes stay simple and
  are matched once.
- **Data, not code.** Every lookup in the routing script is a hash or table lookup keyed by peer tag or number
  prefix. Adding the hundredth peer adds rows, not script, and costs what the first did.
- **Reload, never roll.** User-layer changes never restart Kamailio. Only changed tables reload.
- **Status for decisions, metrics for detail.** Conditions change on transitions; per-destination and per-call detail
  goes to Prometheus, which is built for that cardinality.

## Extension points

Places later work plugs into without reshaping anything:

- **A per-peer FreeSWITCH behaviour** is a Peer field, an `htable` key and an `X-Edge-*` header that the shipped
  extension reads. REFER (#48) builds the path; SRTP (#54) and DTMF (#55) reuse it.
- **A table** is something the reconciler can render, hash, reload and read back. pike exemptions (#57) and anything
  later add one.
- **A route filter** is a typed entry in `filters`. Screening (#56) is a filter with a URL and a Secret; time of
  day or header setting would be more filters when someone needs them.
- **A backend kind** in `backendRefs`. `FreeswitchCluster` and `Peer` now; another kind later without changing the
  route shape.
- **A number list** is inline in `SetCallerID` for now. If the same list is repeated across routes, it becomes its
  own resource referenced by name, a change that adds a field and keeps the inline one.

## Effect on the M5 stories

| Story | Change from this design |
| --- | --- |
| #44 spike | Also check: `db_text` from a projected volume (ConfigMap and Secret in one directory, with its `version` table); `uac.reg_enable` / `reg_disable` per pod; `dispatcher:dst-down` updating a metric. |
| #45 LoadBalancer | Unchanged here; it decides symmetric signaling, which becomes a Peer field. |
| #46 Peer | Name as tag; `parentRefs`; `status.parents`; the generalised table loop with `permissions` as its second table. |
| #48 | `numbers` as an enum, not regex rules; `refer` builds the `X-Edge-*` mechanism. |
| #49 | Ordered destinations; per-destination `healthCheck`; health from Kamailio's own metrics, status on transitions. |
| #50 | Operator-driven pod choice through `uac.reg_enable`, not a Lease. |
| #31 | Cut to prefix and peer matches, three filters, ordered backends. Weights and schedules wait. |
| #51 | `SetCallerID`, default deny, `suspended`; caps need the decision below. |
| #52–#57 | Fields and filters on the same two resources, using the extension points above. |

## Rejected

- **A resource per Kamailio table** (above).
- **The operator probing peers.** Slower, from the wrong address, and in the failover path.
- **A separate Peer controller.** Two controllers would race to reload the same tables on the same pods.
- **Kamailio tables in PostgreSQL.** Call tracking already runs one, but it would put a database on the signaling
  path's startup and make Kubernetes no longer the source of truth. `db_text` files from the cluster keep both.
- **Generated FreeSWITCH XML per peer or route.** FreeSWITCH config stays fixed; Kamailio decides and says so in
  headers.

## Open questions

- **Concurrent-call caps (#51).** Kamailio is transaction-stateful only, and after #45 any pod can carry any
  dialog, so it can't count calls without the `dialog` module and shared state. FreeSWITCH holds the calls, but its
  `limit` hash is per node. Options: per-node caps (the route's cap divided across nodes, approximate), or a shared
  counter. Decide before #51.
- **Symmetric signaling (#45).** A Peer needing one address both ways (some PBX trunks, a registrar that answers
  the REGISTER's source) needs `addressing: Node` or a pinned egress. Likely a Peer field once #45 settles how.
- **Peers sharing source addresses.** A platform used by two customers signals from the same addresses. Today that's
  a conflict. If it happens, a Peer also matches on the Request-URI host or the called number.
- **Is the number format enum enough?** It covers every peer known so far. A peer that needs more gets
  `RewriteNumber` on its routes until a pattern repeats.
