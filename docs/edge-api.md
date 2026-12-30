# The edge's user API

Built: the `Peer` resource by source address or DNS name, shared sources told apart by `spec.match`, with
`parentRefs`, `status.parents` and `status.resolved`, and the table loop (#46;
[peers](peers.md#recognising-a-peer)); `destinations` with their health checks, `status.parents[].setID` and the
`Available` condition (#49; [peers](peers.md#a-peers-destinations)); number formats, hosts, credentials and REFER
handling (#48; [peers](peers.md#what-48-built)); TLS and SRTP (#53, #54; [TLS and SRTP](tls-srtp.md)); `SIPRoute` and
`kubectl sip route` (#31; [routes](routes.md)), with Peer backends, outbound calls, caller ID and limits (#51;
[outbound calls](outbound.md)), transfers (#52; [transfers](transfers.md)) and IVR applications (#58;
[IVR applications](ivr.md)).

Not built: registrations (#50), peers that log in to us (#79), DTMF (#55), session timers (#80), screening (#56) and
rate limiting (#57). What this page says about those is the design.

Design for M5 ("Peers, outbound calls and transfers"): which resources users write, what the operator renders from
them, and which loop keeps them true. It sets the shape that [peers](peers.md) and #31 (SIPRoute) fill in, so each
story adds fields to a resource that already has its place rather than inventing one.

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
6. **The loop is active where state lives outside Kubernetes:** outbound registrations (planned, #50). It picks the
   registering pod, moves the registration on a drain or a failure, and reads the registrar's answer back into status.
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
  sources: [203.0.113.0/28, sip.carrier-a.example]   # addresses or DNS names (#46)
  # match: {header: {name: X-Twilio-AccountSid, value: AC...}}  # with sources another Peer shares (#46)
  # match: {calledNumbers: ["+1555010"]}                         # or by called number prefix (#46)
  destinations:                       # where calls to the peer go, in failover order (#49)
  - uri: sip:sip.carrier-a.example:5060;transport=udp
  - uri: sip:sip2.carrier-a.example:5060;transport=udp
    healthCheck: false                # default true: probed with OPTIONS
  numbers:                            # how the peer writes numbers, each way (#48)
    inbound: National                 # E164 | E164NoPlus | National
    outbound: E164NoPlus
    countryCode: "1"                  # with National
  hosts:                              # (#48)
    from: sbc.instruments.com
    requestURI: termination.carrier-a.example   # and To
  authSecretRef: {name: carrier-a}    # answer the peer's 401/407 at the edge (#48)
  # inboundAuthSecretRef: {...}       # not built: challenge the peer, or take its registrations (#79)
  refer: Edge                         # Edge | Pass (#48, #52)
  # transport: TLS                    # UDP | TCP | TLS (#53); the URIs' own transport must agree
  # tls: {serverName: ..., caSecretRef: {...}, verify: Full}   # with transport TLS (#53)
  # media: {encryption: Required}     # None | Optional | Required; the last two need transport TLS (#54)
  # maxCalls: 50                      # and allowedDestinations: what the peer may be sent (#51)
  # Not built:
  # registrations:                    # (#50)
  # - user: "+15550100"
  #   registrar: sip:reg.carrier-a.example
  #   secretRef: {name: carrier-a}
  #   expiresSeconds: 120
  # dtmf: INFO                        # (#55)
  # sessionTimers: true               # (#80)
status:
  parents:
  - parentRef: {name: edge}
    setID: 101                        # its dispatcher set, from 100 up
    conditions:
    - {type: Accepted, status: "True"}
    - {type: ResolvedRefs, status: "True"}        # Secrets exist and hold the keys needed
    - {type: Available, status: "True", message: "2/2 destinations up"}
    # registrations:                  # not built (#50)
    # - {user: "+15550100", state: Registered, pod: edge-kamailio-1, expires: "..."}
```

What each part decides:

- **The name is the tag.** #46 sketched a separate tag field; the name already is unique where it matters (one
  namespace, one parent) and is what people will search metrics and logs for.
- **`sources`** become `permissions` address rows. A DNS name is resolved by the operator, again at its TTL, with
  the addresses in status (TeamUp is known by its name). Twilio, Genesys Cloud, Zoom and ElevenLabs signal from
  addresses their other tenants share, so two Peers may share sources when each says how to tell them apart: a
  header value (`X-Twilio-AccountSid`), the called number (Zoom, ElevenLabs), or the credential the peer logs in with
  (Genesys Cloud, #79). Overlapping sources with nothing to tell them apart set `Accepted=False` (`Conflicted`) on
  the newer Peer; the older keeps working. `spec.trustedPeers` renders into the same table, each
  entry as an address row with its name as the tag, and a `Deprecated` condition on the `KamailioCluster`.
- **`destinations`** become the peer's dispatcher set. The list order is the failover order (dispatcher's priority
  algorithm). Each is probed unless `healthCheck: false`. The probe interval and thresholds stay cluster-wide,
  because the dispatcher's are global; a per-peer interval would need a second probing mechanism, so the API doesn't
  offer one.
- **`numbers`** is the peer's dialect, each way: TeamUp sends our numbers as 10 digits and takes 1 plus 10. Numbers
  from the peer are normalised to E.164, and numbers to it are written in its format, in the Request-URI, From, To,
  Refer-To and Referred-By. The called user isn't always a number: customer trunks dial a name we give them (up to
  20 characters, eONE's DNIS limit), and voice AI platforms are reached by SIP user name. Those pass untouched. The
  backend fleet has a format of its own too (the eONE media servers use 10 digits), set on the `FreeswitchCluster`.
  Rendered as fixed `dialplan` rules per peer, generated from the enum (built, #48: the fleet's is
  `spec.dispatcher.numbers`). A name or a SIP user name never matches a rule: they match digits only.
- **`hosts`** set the From host (TeamUp needs `sbc.instruments.com`, a domain, never an IP) and the Request-URI and To
  host (Zoom needs its own address). Toward every peer the edge also sets User-Agent and Server, removes Organization
  and Warning (and any `X-Edge-*`), and replaces the SDP session name (built, #48).
- **`authSecretRef`** feeds `uac_auth()` through AVPs filled from the peer's credentials, a username and password
  (the realm is optional; #44 confirmed both). Built (#48): the Secret's `username`, `password` and optional `realm`
  keys, and a `ResolvedRefs` condition per parent that says whether they were found. A route's `backendRef` naming
  other credentials (a customer's calls to ElevenLabs logging in as a different user than the carrier's calls do)
  moved to #51, with Peer backends (built: [per-route credentials](outbound.md#per-route-credentials)).
- **`refer`** (built, #48) and **`dtmf`** (#55) are flags FreeSWITCH acts on. Each becomes an `htable` entry, and
  Kamailio stamps it as an `X-Edge-*` header on calls from the peer and on its answers to calls to it. This is the one
  mechanism every per-peer FreeSWITCH behaviour uses (see [Extension points](#extension-points)). `media` was to be
  another, but Kamailio shapes the SDP itself ([how a call gets SRTP](tls-srtp.md#how-a-call-gets-srtp)).
- **A registered peer needs no special caller ID rule.** TeamUp, which we register with, takes the caller's number
  as the From user, `sbc.instruments.com` as the From host, no `P-Asserted-Identity`, and each INVITE's 407 answered
  with the registration's login (#50). That is `hosts.from` and `authSecretRef`, nothing registration-specific.

Left out until a peer needs it: per-destination weights and round-robin (`strategy`), `perReplica` registrations,
inside-network peers, a codec list (everyone gets G.711 µ-law today).

## SIPRoute

Built as [routes](routes.md) describes, which supersedes this sketch where they differ.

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
  - matches: [{user: {exact: "+15550199"}, fromPeer: carrier-a}]   # or a name, a SIP user
    backendRefs: [{kind: Peer, name: voice-ai, authSecretRef: {name: voice-ai-carrier-a}}]
---
apiVersion: sip.instruments.com/v1alpha1
kind: SIPRoute
metadata:
  name: outbound-us
spec:
  parentRefs: [{name: edge}]
  rules:
  - matches: [{number: {prefix: "+1"}, fromBackend: {}}]   # or {fleet: edge-east}, {dialCode: "9"}
    filters:
    - type: SetCallerID                # (#51) the edge owns the caller ID
      setCallerID: {numbers: ["+15550100", "+15550101"], default: "+15550100"}
    backendRefs: [{kind: Peer, name: carrier-a}, {kind: Peer, name: carrier-b}]
    suspended: false                   # (#51) kill switch: refuse new calls at once
  - matches: [{number: {prefix: "+1900"}, fromBackend: {}}]
    filters: [{type: Reject, reject: {code: 403}}]
```

- **Inbound with no matching route** keeps today's behaviour (`spec.dispatch`), so existing clusters don't change.
- **Outbound with no matching route is refused** (403, counted). Default deny (#51).
- **Matches:** a number prefix, or an exact user (a number, a name, a SIP user name). An inbound route may send to a
  Peer as well as a fleet: four of our TeamUp numbers go to a voice AI platform.
- **Admission is per fleet,** not per route (#51): today's SBC has only its box-wide licence.
- **Precedence:** exact user, then longest prefix, then `fromPeer` over none, then the oldest route. Two rules equal on all three set
  `Conflicted` on the newer route.
- **Filters in M5:** `SetCallerID`, `Reject`, `RewriteNumber` (regex; the one escape hatch, for what the Peer's
  `numbers` enum can't say), and `SetHeader`, added in #31. A `RewriteNumber` renders into a `dialplan` rule; the rest
  are keys of the `route` htable.

Left out: weights across backends, time-of-day schedules (#56's screening hook covers after-hours decisions without
a recurrence engine), `drouting` and least-cost routing, cross-namespace attachment.

## What renders where

| User writes | Kamailio table | Reloaded by | Story |
| --- | --- | --- | --- |
| `Peer.sources`, `trustedPeers` | `permissions` address | `permissions.addressReload` | #46 |
| `Peer.match` | `htable` `peermatch` | `htable.reload` | #46 |
| `Peer.destinations` | dispatcher list (sets 100+) | `dispatcher.reload` | #49 |
| `Peer.numbers`, `RewriteNumber` | `dialplan` | `dialplan.reload` | #48, #31 |
| `Peer` flags, limits and hosts; route matches, caller ID lists | `htable` `peer`, `route` | `htable.reload` | #48, #31, #51 |
| `Peer.authSecretRef`, a `backendRef`'s | `htable` `cred` (Secret) | `htable.reload` | #48, #51 |
| `Peer.tls` | `tls.cfg` | `tls.reload` | #53 |
| `Peer.inboundAuthSecretRef` (planned) | `htable` `subscriber` (Secret) | `htable.reload` | #79 |
| `Peer.registrations` (planned) | `uacreg` (Secret) | `uac.reg_refresh` / `uac.reg_remove` per row, `uac.reg_enable` per pod | #50 |

- **One `db_text` directory per fleet,** mounted from a projected volume: the non-secret tables from a ConfigMap,
  the credential tables from a Secret, so a password never lands in a ConfigMap. The volume updates in place, so the
  existing `reloadDelaySeconds` wait applies to every table, not just the dispatcher's. `db_text` runs with
  `db_mode 1`, or it never re-reads a file, and renders its format exactly ([what #44 found](peers.md#what-the-44-spike-settled)).
- **`uacreg` (planned) changes row by row.** `uac.reg_reload` is refused more than once per 30 s per pod, so the loop
  uses `uac.reg_refresh` for a row added or changed and `uac.reg_remove` for one deleted.
- **The `admitted` htable stays memory-only.** Reloading a db-backed table replaces it, so peer data goes in its own
  htables.
- **Modules load whether or not a Peer exists.** Adding the first Peer must not roll the fleet. M5's first release
  changed the rendered config once (permissions in place of the `ipops` check); since then data does the rest, except
  the cluster's own `spec.tls` ([what restarts](kamailio.md#what-restarts)).
- **FreeSWITCH's side is one fixed extension** the operator ships, acting on `X-Edge-*` headers. No per-peer or
  per-route XML is ever generated.

## The reconcile loop

The `KamailioCluster` reconciler watches `Peer` and `SIPRoute`, mapped to their parents, as it watches
`FreeswitchCluster`. It doesn't watch the Secrets they name: it reads those again every minute. Each pass:

1. **Collect** the Peers and routes attached to this cluster; validate them as a whole (overlapping sources, refs
   that don't resolve, conflicting rules). Invalid ones are left out and say why in their `status.parents`; valid
   ones keep working.
2. **Render** each table and hash it.
3. **Write** the changed ones to the ConfigMap and Secret.
4. **Reload** each changed table on every ready pod once `reloadDelaySeconds` have passed, then read it back and retry
   until every pod holds it. Built in #46 for the dispatcher list, the `peermatch` htable and the `permissions` table,
   in #31 for the `route` htable and the `dialplan` table, and since for the `peer` (#49) and `cred` (#48) htables and
   `tls.cfg` (#53): `status.tables` holds a `hash` / `reloadedHash` pair for each, in place of the old
   `status.dispatcherHash` / `dispatcherReloadedHash`.
5. **Report:** `status.parents` on each Peer and route, `status.tables` on the cluster.

Changes coalesce in the work queue, and only changed tables reload, so a burst of edits costs one reload per table.

### Health checks: Kamailio detects, the operator reports

A reconcile loop is the right place for *desired* state and the wrong place for *detection*:

- **Speed.** The dispatcher probes every 10 s and drops a destination after two misses, per pod, and a `503` drops
  it at once. An operator-driven failover would add a watch, a render and a file sync on top of detection.
- **Source address.** Peers allow-list the edge's signaling address. Kamailio's probes come from it; the operator's
  would come from a pod address the peer may refuse.
- **Blast radius.** With the operator down, routing must still fail over. The data plane can't depend on it.

So the operator's part is to set the probing flag per destination (`healthCheck`), and to observe:
`event_route[dispatcher:dst-down]` and `dst-up` set a gauge per destination in Kamailio's own metrics
(`kamailio_peer_destination_up{peer,uri}`), which carries the detail and drives the alert when all of a peer's
destinations are down (#49). The event routes see only the destination's URI, so the operator renders a `dst::<uri>`
key per destination into the `peer` htable to name its peer. (A TLS destination's gauge and state are set by the
edge's own probes, still in Kamailio: [peers on TLS](tls-srtp.md#peers-on-tls).) A series appears at a destination's
first transition, so the alert is written over `== 0`, not over missing series. The reconciler reads `dispatcher.list`
on its periodic pass and sets the Peer's `Available` condition, writing status only when the count changes, so a
flapping destination costs metrics samples, not API writes.

### Registrations: where the loop is active

Planned (#50). Registrations are state at the carrier, which Kubernetes can't see, so here the operator is to drive:

- **It picks the registering pod** (in `single` mode, the first ready pod) and enables the registration there with
  `uac.reg_enable`. All pods hold the same `uacreg` table, with `single` rows rendered disabled (`flags` 1), so a pod
  sends only once enabled, and a restarted pod comes up silent. A refresh of the row resets it to the table's
  `flags`, so the operator enables it again on the chosen pod after each one.
- **It moves the registration** when that pod drains or goes unready: `uac.reg_refresh` and `uac.reg_enable` on
  the new pod, then `uac.reg_disable` and `uac.reg_unregister` (`Expires: 0`) on the old one, or the old one first
  where the carrier refuses a second contact or keeps stale bindings (#50's comment). `reg_disable` alone sends
  nothing: the carrier would keep the old contact until it expired.
- **It reads `uac.reg_info`** back into the Peer's `status.parents[].registrations` and a metric.

The operator already reaches every pod over JSON-RPC and already tracks readiness, so this needs no Lease or leader
election in the pods (#45 suggested one). If the operator is down, the registered pod keeps refreshing; only a move
waits for it.

## Expressiveness against efficiency

- **Name the common case; escape only where proven.** Enums for number format, REFER handling, transport,
  encryption and DTMF cover the peers we know of. One regex filter, on routes, covers the rest. A new enum value is
  cheaper for users than a regex they have to get right.
- **Normalise at the boundary.** Numbers are E.164 between Kamailio's peer side and its routes; each peer and the
  backend fleet translate in and out, so routes stay simple and are matched once. Names pass as they are.
- **Data, not code.** Every lookup in the routing script is a hash or table lookup keyed by peer tag or number
  prefix. Adding the hundredth peer adds rows, not script, and costs what the first did.
- **Reload, never roll.** User-layer changes never restart Kamailio. Only changed tables reload.
- **Status for decisions, metrics for detail.** Conditions change on transitions; per-destination and per-call detail
  goes to Prometheus, which is built for that cardinality.

## Extension points

Places later work plugs into without reshaping anything:

- **A per-peer FreeSWITCH behaviour** is a Peer field, an `htable` key and an `X-Edge-*` header that the shipped
  extension reads. REFER (#48) built the path; DTMF (#55) reuses it.
- **A table** is something the reconciler can render, hash, reload and read back. pike exemptions (#57) and anything
  later add one.
- **A route filter** is a typed entry in `filters`. Screening (#56) is a filter with a URL and a Secret; time of
  day would be another when someone needs it.
- **A backend kind** in `backendRefs`. `FreeswitchCluster` and `Peer` now; another kind later without changing the
  route shape.
- **A number list** is inline in `SetCallerID` for now. If the same list is repeated across routes, it becomes its
  own resource referenced by name, a change that adds a field and keeps the inline one.

## Effect on the M5 stories

| Story | Change from this design |
| --- | --- |
| #44 spike | Done: every module and check held, with the conditions in [what #44 settled](peers.md#what-the-44-spike-settled). |
| #45 | Ruled out as a LoadBalancer (see [Settled](#settled-by-the-sbc-review-2026-12-01)); now an active and a standby on one pool address. |
| #46 Peer | Name as tag; `parentRefs`; `status.parents`; the generalised table loop with `permissions` as its second table. The template loads `db_text` with `db_mode 1` and `permissions` with `load_backends 1`; one `db_text` renderer (NULL columns, escaping, a newline after every row, `version` rows) serves every table. |
| #48 | `numbers` as an enum, not regex rules; `refer` builds the `X-Edge-*` mechanism. Each `dialplan` rule carries `attrs` (the peer's tag); credentials need no realm. |
| #49 | Ordered destinations; per-destination `healthCheck`; health from Kamailio's own metrics, status on transitions. `dst::<uri>` keys name each destination's peer for the gauge. |
| #50 | Operator-driven pod choice through `uac.reg_enable`, not a Lease. Rows change one at a time (`reg_refresh`, `reg_remove`); `single` rows render disabled and are re-enabled after each refresh; a move unregisters explicitly. |
| #31 | Cut to prefix and peer matches, three filters, ordered backends. Weights and schedules wait. |
| #51 | `SetCallerID`, default deny, `suspended`; a per-fleet limit, no per-route caps. |
| #52–#57 | Fields and filters on the same two resources, using the extension points above. |
| #79 | Peers that log in to us: `inboundAuthSecretRef`, a challenge or a registrar. |
| #80 | Per-peer call handling: session timers, offers, redirects, UPDATE, quiet backends. |
| #81 | The addresses a peer allow-lists, in status and docs (#82 for one media address). |

## Rejected

- **A resource per Kamailio table** (above).
- **The operator probing peers.** Slower, from the wrong address, and in the failover path.
- **A separate Peer controller.** Two controllers would race to reload the same tables on the same pods.
- **Kamailio tables in PostgreSQL.** Call tracking already runs one, but it would put a database on the signaling
  path's startup and make Kubernetes no longer the source of truth. `db_text` files from the cluster keep both.
- **Generated FreeSWITCH XML per peer or route.** FreeSWITCH config stays fixed; Kamailio decides and says so in
  headers.

## Settled by the SBC review (2026-12-01)

- **Concurrent-call caps (#51):** none per route or per customer today, only the box-wide licence, so a per-fleet
  limit is enough.
- **Symmetric signaling:** Kamailio runs active with a standby on one pool address, so signaling comes from one
  address both ways, and #45's load balancer is ruled out.
- **Peers sharing source addresses:** they do (Twilio, Genesys Cloud, Zoom, ElevenLabs), and are told apart as in
  [Peer](#peer).
- **Audio from one address (#81):** each FreeSWITCH node sends media from its own pool address. Peers allow-list the
  pool's addresses, which are fixed and move with a failover. One media address for a peer that can't take a list
  is a follow-up (#82).

## Open questions

- **Is the number format enum enough?** It covers every peer known so far. A peer that needs more gets
  `RewriteNumber` on its routes until a pattern repeats.
