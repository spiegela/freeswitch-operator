# Routes (planned)

Design for `SIPRoute` (#31): where a call goes, by the number dialled, as a resource. It fills in the SIPRoute
sketch in [the edge's user API](edge-api.md#siproute) and follows the pattern the [Peer](peers.md) resource built:
typed resources rendered into Kamailio as `db_text` tables, reloaded over JSON-RPC by the table loop, with no route
block written per route and no FreeSWITCH XML. Nothing here is built yet; [open questions](#open-questions) need an
answer before it is.

## Decisions

1. **Shaped like Gateway API's `HTTPRoute`, cut to what M5 uses:** `parentRefs` to a `KamailioCluster`, `rules` of
   `matches`, `filters` and `backendRefs`, and `status.parents`. Our own group; Kamailio isn't a Gateway API
   implementation and Gateway API has no SIP route.
2. **Matches:** an exact called user (a number, a name up to 20 characters, a SIP user name) or a number prefix,
   optionally narrowed to the Peer the call came from. Nothing else in #31.
3. **Filters:** `RewriteNumber` (regex), `SetHeader` (`X-Edge-*` only), `Reject`. #51 adds `SetCallerID`.
4. **Backends in failover order,** like `spec.dispatch`: `FreeswitchCluster`s, or `Peer`s. One kind per rule.
5. **No match keeps today's behaviour.** An inbound call that matches no route goes to `spec.dispatch`, so a cluster
   with no routes is unchanged. Outbound default deny is #51's.
6. **Routes are data.** Matching is a hash lookup in a `route` htable; rewrites are `dialplan` rules. Adding a route
   reloads two tables and never restarts or rolls the fleet.
7. **Same namespace only.** Cross-namespace attachment waits for a second team.
8. **Left out of #31:** schedules, weights across backends, `drouting`, least-cost routing (see
   [open questions](#open-questions)).

## The resource

```yaml
apiVersion: sip.instruments.com/v1alpha1
kind: SIPRoute
metadata:
  name: support-line
spec:
  parentRefs: [{name: edge}]                 # KamailioClusters, same namespace
  rules:
  - name: main                               # optional; defaults to the rule's index
    matches:
    - number: {prefix: "+1555010"}           # Request-URI user, after the Peer's normalisation (#48)
      fromPeer: carrier-a                    # optional
    - user: {exact: "SUPPORT"}               # a name a customer trunk dials
    filters:
    - type: RewriteNumber
      rewriteNumber: {regex: '^\+1(\d{10})$', replacement: '+1\1'}
    - type: SetHeader
      setHeader: {name: X-Edge-Assistant, value: support}
    backendRefs:                             # in failover order
    - {kind: FreeswitchCluster, name: edge-east}
    - {kind: FreeswitchCluster, name: edge-west}
  - name: ai-numbers
    matches: [{user: {exact: "+15550199"}, fromPeer: teamup}]
    backendRefs: [{kind: Peer, name: voice-ai, authSecretRef: {name: voice-ai-teamup}}]   # authSecretRef: #48
  - name: barred
    matches: [{number: {prefix: "+1900"}}]
    filters: [{type: Reject, reject: {code: 403}}]
status:
  parents:
  - parentRef: {name: edge}
    conditions:
    - {type: Accepted, status: "True"}
    - {type: ResolvedRefs, status: "True"}
    - {type: Conflicted, status: "False"}
    rewriteIDs: {main: 1000}                 # dialplan IDs the operator allocated, kept across renders
```

- **`number` and `user`** match the Request-URI user; a match has exactly one. `number.prefix` is digits with an
  optional leading `+`; `user.exact` is a number or a name. Both see the number after the source Peer's `numbers`
  format (#48) has made it E.164; until #48 lands they see it as the peer sent it.
- **`fromPeer`** names a Peer (or a `spec.trustedPeers` entry, by the same tag) attached to the same parent. It is
  the tag Kamailio has already set by the time routes run, shared sources included.
- **`RewriteNumber`** rewrites the Request-URI user once the rule is chosen; matching uses the number before it.
  One per rule. It is the escape hatch for what a Peer's `numbers` enum can't say.
- **`SetHeader`** adds an `X-Edge-*` header to the request, for the one fixed FreeSWITCH extension (or a peer) to act
  on: the [driver](#why) is choosing an AI assistant by the number dialled. The edge's own headers (`X-Edge-Peer`,
  `X-Edge-Route`, and each Peer flag header) can't be set. Kamailio already strips every `X-Edge-*` a peer sends, so
  a route's header can't be forged.
- **`Reject`** answers with the code (400–699) and nothing else: no backends, no other filters.
- **Every routed call carries `X-Edge-Route: <route>/<rule>`,** so FreeSWITCH, call tracking and the logs know
  which rule chose its path.

## Precedence and conflicts

For one call, the first of these that holds picks the rule:

1. an exact user match over any prefix;
2. the longer prefix;
3. a match with `fromPeer` over one without;
4. the older route (creation time, then name); within one route, the earlier rule.

Two matches equal on 1–3 (same direction, same `fromPeer`, same user or prefix) conflict. The one that loses by 4
is left out of the tables, and its route says so: `Conflicted=True`, naming the match and the route that holds it.
The rest of that route keeps working; `Accepted` stays `True` while at least one of its matches is in the tables.
This differs from a Peer, which is all-or-nothing, because one route often lists many numbers and one overlap
shouldn't take the others down.

## Status

Per parent, as Gateway API's route status and the Peer's `status.parents`:

| Condition | `False` / `True` means |
| --- | --- |
| `Accepted` | `False`: not one match of the route is in the parent's tables (all conflict, a regex doesn't compile, or every rule's refs fail). The message says which. |
| `ResolvedRefs` | `False`: a `backendRef`, `fromPeer` or `authSecretRef` doesn't resolve: missing, not attached to this parent, a Peer not `Accepted`, or a `FreeswitchCluster` not in the parent's `spec.dispatch` (its nodes aren't in the dispatcher list or `status.media` otherwise). |
| `Conflicted` | `True`: one or more of its matches lost to another route's. |

- **An unresolved backend is dropped from the failover list, never replaced.** A rule left with no backend answers
  503 rather than falling through to `spec.dispatch`: a typo must not quietly send a number somewhere else.
- **A rule whose `fromPeer` doesn't resolve is left out** (a missing Peer means no call can match it anyway).
- **The cluster's `status.tables`** gains `route` and `dialplan` entries, each with its `hash` / `reloadedHash`.
  `reloadedHash == hash` is "every pod routes by the current routes".

## Admission

CRD validation (OpenAPI and CEL, as the existing CRDs do; the project runs no webhook):

- 1–16 `parentRefs`, 1–64 rules, 1–32 matches and 0–8 `backendRefs` per rule; rule names unique and DNS labels.
- A match has exactly one of `number` and `user`. `prefix`: `^\+?[0-9]{1,15}$`. `exact`: `^[A-Za-z0-9+._-]{1,32}$`.
- A rule has `backendRefs` or a `Reject`, not both; a `Reject` is its only filter; at most one `RewriteNumber`.
- All `backendRefs` of a rule are one kind.
- `SetHeader` name `^X-Edge-[A-Za-z0-9-]{1,32}$` and not a reserved one; value up to 128 characters, no CR or LF.
- `Reject` code 400–699.

What CEL can't check, the controller does, and reports in `Accepted`: the regex compiles (with Go's `regexp`,
RE2, which accepts a subset of what Kamailio's PCRE does, so a regex that passes runs the same in both), and refs
resolve.

## How it renders

Two tables, beside the dispatcher list, `permissions` and `peermatch` in the fleet's ConfigMap, through the same
table loop: render, hash, write, reload each changed one on every ready pod after `reloadDelaySeconds`, read back,
retry.

**`route` htable** (`db_text`, reloaded with `htable.reload route`, read back with `htable.dump`). Keys:

| Key | Value |
| --- | --- |
| `in::<peer>::u::<user>`, `in::*::u::<user>` | rule ID: an exact user, from that peer or from any |
| `in::<peer>::p::<prefix>`, `in::*::p::<prefix>` | rule ID: a prefix |
| `r::<id>::ds` | the backends as a `ds_select_routes` rule string (`1=4;2=4`): the fleets' sets, or the Peers' (from 100 up, #49) |
| `r::<id>::reject` | the code |
| `r::<id>::dp` | the rule's `dialplan` ID |
| `r::<id>::h::<n>` | `Name: value`, one per `SetHeader` |

The rule ID is `<route>/<rule>`, which is also the `X-Edge-Route` value. Only the winning match of a conflict gets
a key, so the table never has to choose.

**`dialplan`** (`dialplan.reload`, read back with `dialplan.dump`): one rule per `RewriteNumber`, its `dpid` from
1000 up (peers' number formats, #48, take those below), allocated once per rule and kept in the route's status so a
reload never points a key at another rule's rewrite. `dialplan` reloads before `route`, so a new key never names a
`dpid` that isn't loaded yet.

**The script** gains one fixed `route[SIPROUTE]`, after the peer's tag is set and before today's
`ds_select_routes("{{.Rules}}")`, in the same shape as `route[SHARED_PEER]`:

```
exact:   $sht(route=>in::$avp(peer)::u::$rU), then in::*::u::$rU
prefix:  for n = len($rU) down to 1 (at most 16):
             $sht(route=>in::$avp(peer)::p::<first n>), then in::*::p::<first n>
found:   reject → sl_send_reply; else dp_translate, append the headers and X-Edge-Route,
         ds_select_routes($sht(route=>r::<id>::ds), "0") and on into today's failover
none:    today's path, spec.dispatch
```

That walk is precedence 1–3 exactly; 4 was settled when the table was rendered. It costs at most 34 hash lookups a
call, the same for the thousandth route as the first.

Before the build relies on them, sipbench confirms (as #44 did for the peer modules): `ds_select_routes` takes its
rule string from a variable; `htable.reload` swaps the whole table, so a call never sees half of a reload
(`peermatch` relies on this too); and `dp_translate` with a `dpid` from a variable.

## Asking which route a call would take

A `kubectl` plugin, `kubectl sip route`, that answers from the API before any call is placed:

```sh
kubectl sip route edge --number +15550199 --from teamup
# support-line/ai-numbers (exact user, from teamup) -> Peer voice-ai
# rewrite: none; headers: X-Edge-Route: support-line/ai-numbers
# tables: in sync on 2/2 pods
```

- It runs the same Go function the controller renders with (precedence, conflicts, the Peer's number format), so
  its answer is the tables' by construction, and `status.tables` tells it whether the pods hold them yet.
- Anyone who can read SIPRoutes, Peers and the `KamailioCluster` can run it; it needs no access to the pods.
- A sipbench scenario places each call it asks about and checks the plugin was right.

## What later stories need from this

- **#51 outbound:** a `fromBackend: true` match (calls from our FreeSWITCH nodes), rendered as `out::` keys; the
  same lookup on the node-to-peer path; default deny when nothing matches; `SetCallerID`; `suspended`. #31 leaves
  room (the direction prefix on every key) and builds none of it.
- **#48 per-route credentials:** `authSecretRef` on a Peer `backendRef` renders into the `cred` htable (from the
  Secret) under the rule ID, read before the Peer's own credentials when answering a 401 or 407. The rule ID rides
  in `X-Edge-Route`, which FreeSWITCH's fixed extension copies to its outbound leg, so the edge knows it there.
- **#52 transfers:** nothing new. A transfer FreeSWITCH places is an outbound call, routed by #51's rules; Refer-To
  is written in the peer's format by #48.
- **#49 Peer destinations:** a `Peer` backend needs the Peer's dispatcher set. Until #49 lands, a `Peer` backend
  doesn't resolve (`ResolvedRefs=False`, reason `NoDestinations`).

## sipbench

One scenario each (live changes only, no restart in any): prefix, longer prefix wins, exact user (a number and a
name), `fromPeer`, exact over prefix, `fromPeer` over none at equal prefix, the older route wins a conflict and the
newer says `Conflicted`, no match goes to `spec.dispatch`, `RewriteNumber`, `SetHeader`, `Reject`, failover to the
next backend, an unresolved backend answers 503; from Mark's review, four numbers from one peer to a voice AI peer
and the rest to the fleet; and the plugin's answer against each call placed.

## Why

An AI assistant is chosen by the number called (`PHONE_NAMES` is empty today) and eONE's DNIS go to the IVR; both
are edits to Kamailio script or FreeSWITCH dialplan now. A SIP address per CBM+ queue (PLAT-41.08) becomes a route
here too.

## Open questions

1. **An inbound route to a Peer: relay directly, or through FreeSWITCH?** Kamailio doesn't carry media, so a call
   relayed from TeamUp straight to a voice AI platform sends audio between the two peers, from addresses neither has
   allow-listed (#81), and outside call tracking. Through FreeSWITCH, the rule sends to a fleet with the Peer named
   in a header, and the fixed extension bridges out through the edge (#51's path): media stays on our pool
   addresses. Recommended: through FreeSWITCH, which makes "four numbers to a voice AI peer" depend on #51's
   outbound path.
2. **Schedules.** The [edge API review](edge-api.md#siproute) deferred them (#56's screening hook covers after-hours
   decisions); the issue and story list them. Adding them later means several rules per key, tried in order with
   `tmrec` against a recurrence in the table, so the conflict rule above becomes "same key and overlapping
   schedule". Recommended: leave out of #31.
3. **Weights across backends.** The dispatcher weights destinations within a set, not across sets, so a weighted
   split across fleets needs a combined set per rule. Recommended: leave out until someone asks for a split.
4. **`SetHeader` or only `X-Edge-Route`?** The edge API review deferred `SetHeader`. `X-Edge-Route` alone would
   leave FreeSWITCH to map route names to assistants; `SetHeader` lets the route say it. Recommended: keep it, as
   above.
5. **`RewriteNumber` vs `RewriteRequestURI`.** The issue says the latter, the edge API the former; this uses the
   edge API's names throughout (`number`, `user`, `fromPeer`).
6. **The query as a `kubectl` plugin** (above), rather than a status field (a number space can't be listed) or a
   sipbench subcommand (not everyone has sipbench). Confirm.
