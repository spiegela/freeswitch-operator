# Routes

Design for `SIPRoute` (#31): where a call goes, by the number dialled, as a resource. It fills in the SIPRoute
sketch in [the edge's user API](edge-api.md#siproute) and follows the pattern the [Peer](peers.md) resource built:
typed resources rendered into Kamailio as `db_text` tables, reloaded over JSON-RPC by the table loop, with no route
block written per route and no FreeSWITCH XML. Built (#31): the resource, its status and admission, the `route` and
`dialplan` tables, `kubectl sip route`, and the sipbench scenarios, with `FreeswitchCluster` backends. #51 added
`Peer` backends, per-route credentials, `suspended` and the outbound direction ([outbound calls](outbound.md)), and #58
[IVR applications](ivr.md#sending-a-number-to-an-application) as what a route can name.
The [review's decisions](#decided-in-review) are recorded at the end.

## Decisions

1. **Shaped like Gateway API's `HTTPRoute`, cut to what M5 uses:** `parentRefs` to a `KamailioCluster`, `rules` of
   `matches`, `filters` and `backendRefs`, and `status.parents`. Our own group; Kamailio isn't a Gateway API
   implementation and Gateway API has no SIP route.
2. **Matches:** an exact called user (a number, a name or a SIP user name, up to 32 characters) or a number prefix,
   optionally narrowed to the Peer the call came from. Nothing else in #31.
3. **Filters:** `RewriteNumber` (regex), `SetHeader` (`X-Edge-*` only), `Reject`; `SetCallerID` for outbound rules
   (#51).
4. **Backends in failover order,** like `spec.dispatch`: `FreeswitchCluster`s, or `Peer`s (#51), not both in one
   rule. An inbound rule's Peer is reached through FreeSWITCH ([inbound to a Peer](outbound.md#inbound-to-a-peer)). An
   outbound rule's are Peers, or fleets when it names an
   [IVR application](ivr.md#transferring-a-call-to-an-application).
5. **No match keeps today's behaviour.** An inbound call that matches no route goes to `spec.dispatch`, so a cluster
   with no routes is unchanged. An outbound call that matches none is refused (#51's default deny).
6. **Routes are data.** Matching is a hash lookup in a `route` htable; rewrites are `dialplan` rules. Adding a route
   reloads two tables and never restarts or rolls the fleet.
7. **Same namespace only.** Cross-namespace attachment waits for a second team.
8. **Left out of #31:** schedules, weights across backends, `drouting`, least-cost routing (see
   [decided in review](#decided-in-review)).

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
      rewriteNumber: {regex: '^\+1(\d{10})$', replacement: '1\1'}
    - type: SetHeader
      setHeader: {name: X-Edge-Assistant, value: support}
    backendRefs:                             # in failover order
    - {kind: FreeswitchCluster, name: edge-east}
    - {kind: FreeswitchCluster, name: edge-west}
  - name: ai-numbers
    matches: [{user: {exact: "+15550199"}, fromPeer: teamup}]
    backendRefs: [{name: voice-ai}]          # a FreeswitchCluster; {kind: Peer, name: ...} for a Peer (#51)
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
```

- **`number` and `user`** match the Request-URI user; a match has exactly one. `number.prefix` is digits with an
  optional leading `+`; `user.exact` is a number or a name. Both see the number after the source Peer's `numbers`
  format (#48) has made it E.164.
- **`fromPeer`** names a Peer (or a `spec.trustedPeers` entry, by the same tag) attached to the same parent. It is
  the tag Kamailio has already set by the time routes run, shared sources included.
- **`RewriteNumber`** rewrites the Request-URI user once the rule is chosen; matching uses the number before it.
  One per rule. The replacement is the whole new number, with `\1`..`\9` for the regex's groups (Kamailio's
  `dialplan` semantics); a number the regex doesn't match is left as it is. It is the escape hatch for what a Peer's `numbers` enum can't say.
- **`SetHeader`** adds an `X-Edge-*` header to the request, for the one fixed FreeSWITCH extension to act on: the
  [driver](#why) is choosing an AI assistant by the number dialled, and `X-Edge-App` names an [IVR
  application](ivr.md#sending-a-number-to-an-application). `X-Edge-Peer` and `X-Edge-Route` can't be set, and the
  edge's other headers (`X-Edge-Refer`, `X-Edge-To-Peer`, `X-Edge-Transfer`) aren't for a route to set either, though
  admission doesn't refuse them. Kamailio strips every `X-Edge-*` a peer sends, so a route's header can't be forged,
  and strips them toward peers.
- **`Reject`** answers with the code (400–699) and nothing else: no backends, no other filters.
- **`suspended: true`** on a rule is its kill switch: new calls it matches, inbound or outbound, get
  `403 Route Suspended` ([kill switch](outbound.md#default-deny-dialling-codes-and-the-kill-switch)).
- **Every routed call carries `X-Edge-Route: <route>/<rule>`,** so FreeSWITCH, call tracking and the logs know
  which rule chose its path.

## Precedence and conflicts

For one call, the first of these that holds picks the rule:

1. an exact user match over any prefix;
2. the longer prefix;
3. a match with `fromPeer` over one without (outbound, `fromBackend` with a `fleet` over one for any fleet);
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
| `Accepted` | `False` (reason `NothingRouted`): not one match of the route is in the parent's tables (all conflict, a regex doesn't compile, or every `fromPeer` fails). The message says which. |
| `ResolvedRefs` | `False` (reason `RefNotResolved`): a `backendRef` or `fromPeer` doesn't resolve: a `FreeswitchCluster` not in the parent's `spec.dispatch` (its nodes aren't in the dispatcher list or `status.media` otherwise), a `fromPeer` that isn't an accepted Peer or `spec.trustedPeers` entry of the parent, a `Peer` backend that isn't an accepted Peer of the parent with destinations, a `fromBackend.fleet` that isn't dispatched, or an `authSecretRef` Secret that is missing or lacks a username or password. The message names each. |
| `Conflicted` | `True`: one or more of its matches lost to another route's. |

- **An unresolved backend is dropped from the failover list, never replaced.** A rule left with no backend answers
  `503 No Backend Available` rather than falling through to `spec.dispatch`: a typo must not quietly send a number somewhere else.
- **A rule whose `fromPeer` doesn't resolve is left out** (a missing Peer means no call can match it anyway).
- **The cluster's `status.tables`** gains `route` and `dialplan` entries, each with its `hash` / `reloadedHash`.
  `reloadedHash == hash` is "every pod routes by the current routes".

## Admission

CRD validation (OpenAPI and CEL, as the existing CRDs do; the project runs no webhook):

- 1–16 `parentRefs`, 1–64 rules, 1–32 matches, 0–8 filters and 0–8 `backendRefs` per rule; rule names unique and DNS
  labels.
- A match has exactly one of `number` and `user`. `prefix`: `^\+?[0-9]{1,15}$`. `exact`: `^[A-Za-z0-9+._-]{1,32}$`.
- A rule has `backendRefs` or a `Reject`, not both; a `Reject` is its only filter; at most one `RewriteNumber`.
- `SetHeader` name `^X-Edge-[A-Za-z0-9-]{1,32}$` and not a reserved one; value up to 128 characters, no CR or LF.
- `Reject` code 400–699.
- A rule's matches are all inbound or all outbound (`fromBackend`), its backends all fleets or all Peers, and an
  outbound rule has a `SetCallerID` or a `Reject` ([outbound calls](outbound.md#routes-to-peers)).

What CEL can't check, the controller does, and reports in `Accepted`: the regex compiles (with Go's `regexp`,
RE2, which accepts a subset of what Kamailio's PCRE does, so a regex that passes runs the same in both) and has every
group the replacement names; and refs resolve.

## How it renders

Two tables, beside the dispatcher list, `permissions` and `peermatch` in the fleet's ConfigMap, through the same
table loop: render, hash, write, reload each changed one on every ready pod after `reloadDelaySeconds`, read back,
retry.

**`route` htable** (`db_text`, reloaded with `htable.reload route`, read back with `htable.dump`). Keys:

| Key | Value |
| --- | --- |
| `in::<peer>::u::<user>`, `in::*::u::<user>` | rule ID: an exact user, from that peer or from any |
| `in::<peer>::p::<prefix>`, `in::*::p::<prefix>` | rule ID: a prefix |
| `r::<id>::ds` | the backends as a `ds_select_routes` rule string (`1=4;2=4`): the fleets' sets |
| `r::<id>::p::<n>` | a `Peer` backend's name, in failover order (#51), in place of `ds` |
| `r::<id>::reject`, `r::<id>::reason` | the code and reason phrase (`Rejected`, or `No Backend Available` for 503) |
| `r::<id>::dp` | the rule's `dialplan` ID |
| `r::<id>::h::<n>` | `Name: value`, one per `SetHeader` |
| `r::<id>::suspended` | set while the rule is suspended |
| `out::<set>::u::<user>`, `out::<set>::p::<prefix>` | an outbound match (#51): `<set>` is the fleet's dispatcher set or `*`, then `~<code>` with a dial code |
| `oc::<set>::<code>` | a dial code that some outbound rule names |
| `r::<id>::cid::<number>`, `cidd`, `cidv`, `cidx` | `SetCallerID`: each number allowed, the default, and how transfers are treated |

The rule ID is `<route>/<rule>`, which is also the `X-Edge-Route` value. Only the winning match of a conflict gets
a key, so the table never has to choose.

**`dialplan`** (`dialplan.reload`, read back with `dialplan.dump` per `dpid`): one rule per `RewriteNumber`, its
`dpid` 1000 or more (peers' number formats, #48, take those below), from a hash of the rule ID: the same rule keeps
the same `dpid` across renders and operator restarts with nothing stored, so a reload never points a key at another
rule's rewrite (a collision takes the next free one). `dialplan` reloads before `route` (the table loop holds `route`
back until `dialplan` is loaded everywhere), so a new key never names a `dpid` that isn't loaded yet.

**The script** gains one fixed `route[SIPROUTE]`, after the peer's tag is set and before today's
`ds_select_routes("{{.Rules}}")`, in the same shape as `route[SHARED_PEER]`:

```
exact:   $sht(route=>in::$avp(peer)::u::$rU), then in::*::u::$rU
prefix:  for n = len($rU) down to 1 (at most 16):
             $sht(route=>in::$avp(peer)::p::<first n>), then in::*::p::<first n>
found:   suspended or reject → sl_send_reply; else dp_translate, append the headers and X-Edge-Route,
         ds_select_routes($sht(route=>r::<id>::ds), "0") and on into today's failover
         (a rule to a Peer: X-Edge-To-Peer, and spec.dispatch's sets)
none:    today's path, spec.dispatch
```

That walk is precedence 1–3 exactly; 4 was settled when the table was rendered. It costs at most 34 hash lookups a
call, the same for the thousandth route as the first.

`make check-kamailio-routes` (`hack/check-kamailio-routes.sh`) confirms in the pinned image what the build relies on:
`ds_select_routes` takes its rule string from a variable; `htable.reload` loads a changed table live; `dp_translate`
takes a `dpid` from a variable (with `{s.int}`: htable values are strings); and `dialplan.dump` shows the rule as the
operator reads it back. It also places the calls `checkRoutes()` renders, including failover order across two
dispatcher sets, which kind (one fleet) can't show.

## Asking which route a call would take

A `kubectl` plugin, `kubectl sip route`, that answers from the API before any call is placed:

```sh
go build -o ~/bin/kubectl-sip ./cmd/kubectl-sip
kubectl sip route edge --number +15550101234 --from carrier-a
# +15550101234 from carrier-a: support-line/main (number prefix +1555010 from carrier-a)
#   number: 15550101234 (^\+1(\d{10})$ -> 1\1)
#   headers: X-Edge-Route: support-line/main; X-Edge-Assistant: support
#   backends, in failover order: edge-east, edge-west
#   tables: reloaded on every ready pod (2/2 ready)
```

- It reads the `route` and `dialplan` tables the operator wrote to the cluster's ConfigMap and walks them with the
  same Go function (`internal/siproute`) that mirrors the script's walk, so its answer is the tables' own;
  `status.tables` tells it whether the pods hold them yet, and `status.sets` names each set's fleet.
- Anyone who can read the `KamailioCluster` and ConfigMaps in its namespace can run it; it needs no access to the pods.
- A call that matches nothing gets `no route matches; spec.dispatch: ...`.
- `--from-fleet <FreeswitchCluster>` in place of `--from` asks about a call a backend places through that fleet
  ([outbound calls](outbound.md)). `-n`, `--context` and `--kubeconfig` work as `kubectl`'s do.

## What later stories need from this

- **#51 outbound (built, [outbound calls](outbound.md)):** a `fromBackend` match (calls from our FreeSWITCH nodes),
  rendered as `out::` keys; the same lookup on the node-to-peer path; default deny when nothing matches;
  `SetCallerID`; `suspended`.
- **#51 per-route credentials (moved from #48, which built a Peer's own; built):** `authSecretRef` on a Peer `backendRef` renders into the `cred` htable (from the
  Secret) under the rule ID, read before the Peer's own credentials when answering a 401 or 407. The rule ID rides
  in `X-Edge-Route`, which FreeSWITCH's fixed extension copies to its outbound leg, so the edge knows it there.
- **#52 transfers (built, [transfers](transfers.md)):** a transfer FreeSWITCH places for a backend is an outbound call,
  routed by #51's rules, and one a peer's REFER asked for goes by the inbound rules, as a call from that peer;
  `SetCallerID.transfers` (`Caller`, the default, or `Rule`) says whose number a transfer shows. Refer-To is written
  in the peer's format by #48.
- **#49 Peer destinations (built):** a `Peer` backend needs the Peer's dispatcher set, from 100 up. #31 left `kind` in
  `backendRefs` (its enum `FreeswitchCluster` only), so adding `Peer` was an enum value and a resolver, not an API
  change. With question 1's answer, "four numbers from one peer to a voice AI peer" also needed #51's outbound path.

## sipbench

Scenarios 170–176 (a scenario's `routes:` apply live and are checked loaded on every Kamailio with no restart or
roll, and removed after; `expect:` checks each route's conditions):

| Scenario | Checks |
| --- | --- |
| `route-number-prefix` | a prefix routes, the longer prefix wins, no match goes to `spec.dispatch`; `SetHeader` and `X-Edge-Route` arrive |
| `route-exact-user` | an exact number and a name; exact over prefix |
| `route-from-peer` | `fromPeer` over none at equal prefix; a longer prefix over `fromPeer` |
| `route-rewrite` | `RewriteNumber`: the backend sees the rewritten number |
| `route-reject` | `Reject` answers its code |
| `route-conflict` | the older route wins; the newer says `Conflicted=True` and its other matches still route |
| `route-unresolved-backend` | the backend left out of `spec.dispatch` is dropped; a rule with none answers 503; `ResolvedRefs=False` |

Failover between two fleets is checked by `make check-kamailio-routes` (kind runs one fleet). Four numbers from one
peer to a voice AI peer is `route-to-peer` (#51, [outbound calls](outbound.md#sipbench)).

## Why

An AI assistant is chosen by the number called (`PHONE_NAMES` is empty today) and eONE's DNIS go to the IVR; both
are edits to Kamailio script or FreeSWITCH dialplan now. A SIP address per CBM+ queue (PLAT-41.08) becomes a route
here too.

## Decided in review

Approved as recommended (#95):

1. **An inbound route to a Peer goes through FreeSWITCH,** not relayed directly. Kamailio doesn't carry media, so a
   call relayed from TeamUp straight to a voice AI platform would send audio between the two peers, from addresses
   neither has allow-listed (#81), and outside call tracking. Instead the rule sends to a fleet with the Peer named
   in a header, and the fixed extension bridges out through the edge (#51's path): media stays on our pool
   addresses. "Four numbers to a voice AI peer" therefore depends on #51's outbound path.
2. **No schedules in #31.** The [edge API review](edge-api.md#siproute) deferred them (#56's screening hook covers
   after-hours decisions). Adding them later means several rules per key, tried in order with `tmrec` against a
   recurrence in the table, so the conflict rule above becomes "same key and overlapping schedule".
3. **No weights across backends.** The dispatcher weights destinations within a set, not across sets, so a weighted
   split across fleets needs a combined set per rule. Left out until someone asks for a split.
4. **`SetHeader` stays.** `X-Edge-Route` alone would leave FreeSWITCH to map route names to assistants; `SetHeader`
   lets the route say it.
5. **The edge API's names** (`RewriteNumber`, `number`, `user`, `fromPeer`), not the issue's `RewriteRequestURI`.
6. **The query is a `kubectl` plugin** (above), rather than a status field (a number space can't be listed) or a
   sipbench subcommand (not everyone has sipbench).
