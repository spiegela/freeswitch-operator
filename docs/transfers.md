# Transfers

Design for #52: transfers a backend asks for with a REFER (blind and attended), REFERs from the far end, and what
the backend, the call record and the alerts learn about each one. It routes transfers through
[the outbound path](outbound.md) (#51), by the same rules, and uses each [Peer](peers.md)'s `refer` flag (#48) to
decide who carries a transfer out. The [open questions](#open-questions) at the end need answers before the build.

Today a backend's REFER is handled by FreeSWITCH's built-in blind transfer (`transfers.xml`): it answers `202`,
sends `NOTIFY 200` at once, drops the backend, and bridges the caller to `TRANSFER_HOST`. If the target is busy or
doesn't answer, the caller hears the fallback tone and is hung up. The backend has already been told the transfer
worked. Headers the backend puts on the REFER are lost. A REFER passed to a peer is a bench-only `deflect`.

## Mark's requirements

From Mark's review of the SBC config (2026-12-01): what went into #52's body, its transfer findings comment, and the
transfer rows of the trunk table. Each row says where this design covers it and the sipbench scenario that checks it.

| Requirement | Covered in | sipbench |
| --- | --- | --- |
| Per peer: pass the REFER or handle it at the edge | [Decisions](#decisions) 1 and 4, [passed to the peer](#passed-to-the-peer) | `transfer-pass`, `transfer-edge-answered` |
| A peer that needs `+1` and its own host on the Refer-To | [Passed to the peer](#passed-to-the-peer) | `transfer-pass` |
| User-to-User kept as a header on a passed REFER (PBX screen pops) | [Passed to the peer](#passed-to-the-peer) | `transfer-pass` |
| A passed REFER to a short extension (`7555`) arrives untouched, with User-to-User | [Extensions](#extensions), [question 10](#open-questions) | `transfer-pass` |
| Replaces at the edge for a peer that needs it | [Replaces](#attended-transfers-and-replaces) (two readings, one to confirm with Mark) | `transfer-attended`, `transfer-replaces-from-peer` |
| Bridged transfer with fallback: busy, no answer, `603`, unroutable | [The path](#the-path), [what a transfer can reach](#what-a-transfer-can-reach) | `transfer-edge-fallback` |
| `202` and no `NOTIFY` counts as a failed transfer, with the caller kept if possible | [Passed to the peer](#passed-to-the-peer), [question 2](#open-questions) | `transfer-pass-fallback` |
| PSTN targets on that carrier handled at the edge | [Question 3](#open-questions) | `transfer-pass-edge-prefix` |
| A PBX family that can't take a blind REFER over third-party trunks: bridged transfer required | [A transfer back into the PBX](#a-transfer-back-into-the-pbx) | `transfer-pbx-hairpin`, `transfer-edge-fallback` |
| A voice agent's conversation ID (`X-` header) and User-to-User on the REFER reach the new leg | [Context](#context-on-the-transfer-leg), [question 1](#open-questions) | `transfer-headers` |
| The IVR's User-to-User and caller name reach the new leg | [Context](#context-on-the-transfer-leg), [question 9](#open-questions) (PBX peers set `callerName: Pass`) | `transfer-headers`, `transfer-pbx-hairpin` |
| The target sees the original caller's number, per the route's caller ID policy | [Caller ID on a transfer](#caller-id-on-a-transfer), [question 4](#open-questions) | `transfer-caller-id` |
| A transfer back into the PBX the call went out through, passed or bridged | [A transfer back into the PBX](#a-transfer-back-into-the-pbx) | `transfer-pbx-hairpin` |
| Attended transfers, and a REFER from the far end | [Attended transfers](#attended-transfers-and-replaces), [far end](#a-refer-from-the-far-end) | `transfer-attended`, `transfer-from-peer` |
| Outcomes on the call record, metrics by peer and outcome, an alert on a peer's failure rate | [Outcomes](#outcomes), [metrics and alerts](#metrics-and-alerts) | `transfer-record`; the alert by promtool |
| The transfer leg gets the peer's own call handling (3xx, session timers) | [What a transfer can reach](#what-a-transfer-can-reach): #80 | #80's scenarios |

## Decisions

1. **The caller stays on the edge until the target answers.** With the Peer's `refer: Edge` (the default), the edge
   places the new call and keeps the backend's leg parked. A target that is busy, doesn't answer, declines, or can't
   be routed puts the caller back to the backend, which gets a `NOTIFY` with the target's final status. No caller is
   dropped by a failed transfer.
2. **FreeSWITCH's own `confirm_blind_transfer` does it.** No new state machine: FreeSWITCH 1.11.4 already parks the
   transferor, sends the final `NOTIFY` when told the outcome, and re-bridges the caller on a failure
   ([below](#how-freeswitch-holds-the-backend)).
3. **A transfer leg is an outbound call.** It goes from the node to Kamailio and out by the outbound rules: default
   deny, the kill switch, the fleet's limit, the Peer's cap and destination limits. It's tagged so Kamailio can count
   it and apply the transfer's caller ID policy.
4. **`refer: Pass` sends the REFER to the peer,** rebuilt for it: Refer-To and Referred-By in its number format and
   host, User-to-User kept. The edge waits a bounded time for the peer's final `NOTIFY`, and falls back the same way
   if the peer's transfer fails or the `NOTIFY` never comes.
5. **Context crosses with a named list.** User-to-User, and the `X-` headers the fleet names, reach the transfer leg
   from the REFER and from the original call. Other `X-` headers don't: on a transfer leg they came from a third
   party (often the caller's carrier) and shouldn't leak to another peer.
6. **Every transfer has an outcome,** the same words for the `NOTIFY`, the call record (#32), the metric and the
   alert.

## The path

```
caller ──trunks──▶ FreeSWITCH ◀──backend leg── backend
                     │   ▲ REFER, 202 ─────────┘ (the backend leg is parked; NOTIFY comes with the outcome)
                     │
                     └─ transfer leg: sofia/trunks/<Refer-To user>@<signaling address>, X-Edge-Transfer: edge
                          ──▶ Kamailio ──outbound rule, caller ID, admission, Peer's set──▶ peer
```

- **The backend's leg gets `confirm_blind_transfer=true`** when FreeSWITCH bridges to it (the `trunks` context's
  `to-backend`), and so does a backend's own outbound call (the `backend` context, #51), so a backend can transfer
  either.
- **The caller (the transferee) runs the `transfers` context.** It checks the Refer-To
  ([what can be routed](#what-a-transfer-can-reach)), sets the transfer headers, and bridges to Kamailio at the
  `KamailioCluster`'s signaling address, as #51's `backend` context does. `TRANSFER_HOST` goes away: transfers reach
  peers only through Kamailio.
- **While the target rings, the caller hears ringback,** generated by FreeSWITCH or the target's early media. The
  target rings for `spec.transfers.ringSeconds` (default 30), separate from the backend's `ring_timeout`.
- **On answer** FreeSWITCH acknowledges the transfer (`bridge_pre_execute_aleg_app=blind_transfer_ack`, `true`):
  the backend gets `NOTIFY` `SIP/2.0 200 OK`, hangs up, and the caller talks to the target.
- **On failure** the context copies the target's status to `sip_invite_failure_status` and acknowledges with
  `false`. The backend gets `NOTIFY` with that status (`486`, `480`, `603`, the edge's `403`, ...), and FreeSWITCH
  re-bridges the caller to the backend's leg (`intercept`). The backend picks the call up again: a voice agent
  apologises and tries something else.
- **If the caller hangs up while the target rings,** the leg is cancelled, the backend gets `NOTIFY 487`, and its
  leg ends.
- **If the backend hung up after the `202`** instead of waiting for the `NOTIFY`, there's nothing to fall back to.
  The caller gets the fleet's fallback, as for a backend that never answers. A backend that wants fallback waits for
  the final `NOTIFY` ([what a backend must do](#what-a-backend-must-do)).

### How FreeSWITCH holds the backend

Read from mod_sofia at the pinned version (v1.11.4), not yet run:

- With `confirm_blind_transfer` set on the transferor's channel, `sofia_handle_sip_i_refer` answers `202`, flags the
  transferee `CF_CONFIRM_BLIND_TRANSFER`, and parks the transferor (`park_timeout` 600 s) instead of sending
  `NOTIFY 200` and letting it go.
- The dialplan app `blind_transfer_ack <true|false>`, run on the transferee, sends the transferor its `NOTIFY` and
  clears the flag, so a second ack does nothing. With `false`, the transferor then runs `intercept:<transferee>`,
  which bridges the caller back.
- The failure `NOTIFY` reads the status from the transferee's `sip_invite_failure_status`, and FreeSWITCH reads the
  reason phrase from the same variable, so the body is `SIP/2.0 486 486`. That is valid sipfrag, and backends read
  the code. The phrase is fixed only if we patch our build ([question 1](#open-questions)).
- The first build step is a spike that runs this on `freeswitch:dev` against sipbench, before any operator code,
  as #44 did for Kamailio's modules.

## Passed to the peer

With `refer: Pass` on the Peer whose leg is being transferred, FreeSWITCH sends the REFER on that leg (`deflect`)
instead of placing a call. The peer carries the transfer out and releases our leg. This is the only way some PBXes
get the User-to-User they use for screen pops, and it leaves no trunk channels held on the edge.

- **Kamailio rebuilds the REFER for the peer.** The Refer-To and Referred-By numbers are already written in the
  Peer's format (#48). The Refer-To host becomes the Peer's `hosts.requestURI`, the host it expects for its own
  numbers. The Referred-By host becomes `hosts.from`. This covers the peer that refuses a Refer-To without its host
  or a number without `+1`.
- **User-to-User rides the REFER as a header,** and in the Refer-To URI too when the backend put it there
  (RFC 7433). FreeSWITCH puts it on the REFER from the transferee's `sip_h_User-to-User`.
- **The edge waits for the peer's final `NOTIFY`** for `spec.transfers.notifySeconds` (default 10). `200` acks the
  backend with `200`, and the peer hangs up our leg. A failure status, or no final `NOTIFY` in time, acks `false`
  with that status (or `408` when there was none). The backend gets the peer's leg back, if the peer hasn't hung it
  up. The wait loops in the dialplan, checking `sip_refer_target_status_code`, with a scheduled transfer as the
  timeout. FreeSWITCH's own `deflect` waits 10 s and then hangs our leg up whatever the outcome, so it can't be used
  as is ([question 2](#open-questions)).
- **A peer that refuses the REFER** (a `4xx` to the REFER itself) is a failed transfer too, with that status.
- **An attended REFER is never passed,** whatever `refer` says. Its `Replaces` names a dialog between a backend and
  a node, which the peer has never seen ([attended transfers](#attended-transfers-and-replaces)).
- **The Refer-To's URI headers survive the rebuild.** Kamailio's host substitution today runs to the next `;` or
  `>`, so it would eat a `?User-to-User=...` part. The build stops it at `?` as well.
- **The case behind the wait:** a registering carrier took a passed REFER to a PSTN number with `202`, sent no
  `NOTIFY`, hung up our leg, and never reached the target. A REFER to an extension on the carrier's own PBX worked.
  That leg is lost before the edge can do anything, so it is counted (`no_notify`), and the Peer can have its PSTN
  numbers transferred at the edge while its extensions are still passed ([question 3](#open-questions)).

### Extensions

A PBX peer takes passed REFERs to its own extensions, such as `7555`. The extension has to reach it exactly as the
backend wrote it.

- **#48's formats would rewrite a 4-digit extension.** A format rule takes 4 to 15 digits, and Kamailio applies the
  fleet's format and then the Peer's to a REFER's numbers. A fleet in `E164NoPlus` turns `7555` into `+7555`, and one
  in `National` with country code 1 turns it into `+17555`. A fleet in `E164` with an `E164` or `National` Peer
  leaves it alone, but only by luck. Extensions of 3 digits or fewer already pass.
- **So the number formats get `extensionDigits`** ([question 10](#open-questions)): on a Peer's `spec.numbers`
  and a fleet's `spec.dispatcher.numbers`. A user of only digits, no longer than that, is an extension. No format
  rule touches it, in a REFER's Refer-To and Referred-By, or in a call's Request-URI and To. Unset, it's 0, which
  is today's behaviour.
- **An extension never matches `referAtEdge.prefixes`.** The prefixes are E.164 and must start with `+`, and an
  extension is never made E.164. A REFER to an extension on a `Pass` Peer is always passed.
- **At the edge, an extension is routed by a rule's `user: {exact: "7555"}`,** like a SIP user name. That needs the
  fleet's `extensionDigits`, so the fleet's format doesn't make it a number first.

## What a transfer can reach

A transfer at the edge reaches exactly what the backend could reach by placing a call. The leg carries
`X-Edge-Transfer: edge`, Kamailio finds the fleet by the node it came from, and the call goes through
[#51's table](outbound.md#default-deny-dialling-codes-and-the-kill-switch) row by row:

| Check | Refused with, in the backend's `NOTIFY` | Outcome |
| --- | --- | --- |
| The Refer-To is `sip:` or `sips:` with a user, or `tel:` with a global number ([question 6](#open-questions)) | `404 Not Found` (FreeSWITCH, before any leg) | `unroutable` |
| The Refer-To host is the edge's ([question 5](#open-questions)) | `404 Not Found` | `unroutable` |
| An outbound rule for the number, not `Reject`ed, not `suspended` | `403 No Route`, the rule's code, `403 Route Suspended` | `unroutable` |
| The rule's caller ID policy for transfers ([below](#caller-id-on-a-transfer)) | `403 Caller ID Not Allowed` | `unroutable` |
| The fleet's outbound limit, the Peer's destinations and cap | `503 Outbound Limit`, `403 Destination Not Allowed`, `503 Peer Limit` | `limited` |

- **The number is the Refer-To user,** normalised from the fleet's format to E.164 as a backend's called number is.
  A dial code works as it does for a call.
- **Admission counts the transfer leg** against the fleet's limit and the Peer's cap, as a call the backend placed.
  The caller's leg was inbound and wasn't counted, so a transfer adds one call.
- **The leg gets the Peer's own call handling,** as any outbound call does: the per-Peer behaviour #80 adds
  (following a `3xx` at the edge, session timers, an offer in every INVITE) applies to transfer legs with nothing
  more here. A Peer that needs those has transfers that depend on #80.
- **Kamailio trusts `X-Edge-Transfer` from nodes only.** The `backend` context already removes `X-Edge-*` from
  backends' calls, and the `transfers` context removes any `X-Edge-*` the REFER carried before setting its own.

### Caller ID on a transfer

The leg's From is the original caller's number, which isn't in any `SetCallerID` list. #51's check would replace it
with the rule's default. Whether the target sees the real caller is the rule's choice
([question 4](#open-questions)):

```yaml
filters:
- type: SetCallerID
  setCallerID:
    numbers: ["+15550100"]
    default: "+15550100"
    transfers: Caller        # Caller (the default) | Rule
```

- **`Caller`:** the original caller's number goes out in From, made E.164 and written in the Peer's format, and
  Kamailio adds `Diversion: <sip:+15550100@...>;reason=deflection` with the rule's `default`, or its first number.
  Carriers attest a diverted call by the diverting number, which is ours. An anonymous caller gets `Rule` instead.
- **`Rule`:** the transfer leg is treated as the backend's own call, under the same check.
- The display name is removed toward peers, as on any call (#51 decision 9), unless the Peer passes it
  ([question 9](#open-questions)).

## Context on the transfer leg

```yaml
kind: FreeswitchCluster
spec:
  transfers:
    headers: [X-Conversation-Id, X-Caller-Id]   # X- headers carried onto transfer legs (up to 16)
    ringSeconds: 30
    notifySeconds: 10
    hosts: [sip.edge.example]                   # Refer-To hosts the edge takes as its own (question 5)
```

- **User-to-User is always carried,** from the REFER's header, the Refer-To URI's embedded header, or the original
  call, in that order.
- **Each named `X-` header** comes from the REFER if it has one, and otherwise from the caller's original INVITE.
  A voice agent puts its conversation ID on the REFER. The original call already carried it.
- **Anything else is removed from the transfer leg** by Kamailio, toward the peer:
  `remove_hf_exp("^X-", "<the fleet's names>")`, with the names in the `peer` htable under the fleet's set. `X-CID`
  stays, so #32's tracer puts the transfer leg in the same trace as the call.
- **The REFER's own headers need our FreeSWITCH build to keep them.** The blind-transfer code path copies only
  Refer-To and Referred-By onto the transferee. Its proxy-REFER path copies the REFER's `X-` and User-to-User
  headers with `sofia_glue_set_extra_headers`. The build adds the same call to the blind path, as a patch in
  `images/freeswitch-base` ([question 1](#open-questions)).
- **The values reach FreeSWITCH** written on each pod, as the backend sources are (#51), and picked up by the
  readiness reload. Changing them doesn't roll the fleet.

## Attended transfers and Replaces

#52 asks for "Replaces at the edge" for a cloud phone platform that needs it. That could mean either of two things,
and this design covers both. To confirm with Mark which one the platform does. If it sends a REFER whose Replaces
names one of its own dialogs, that is a third case, not designed here.

- **The backend's attended REFER is handled at the edge, never passed** ([below](#a-backends-attended-refer)).
- **An INVITE with `Replaces` from the peer** reaches the node that holds the dialog it names
  ([below](#an-invite-with-replaces-from-a-peer)).

### A backend's attended REFER

A backend that consulted the target first sends a REFER whose Refer-To carries `Replaces` for the consultation
call. FreeSWITCH bridges the caller straight to the consultation call's far end, and both backend legs end.

- **The consultation call goes through the edge,** as an outbound call (#51) or another inbound call. The edge
  can't replace a dialog it doesn't hold.
- **On one node** FreeSWITCH finds the dialog itself. `confirm_blind_transfer` doesn't apply: there's no new call to
  wait for.
- **Across nodes** FreeSWITCH sends an INVITE with `Replaces` from the caller's node to the node holding the
  consultation call (its "nightmare transfer"), at the Refer-To's address, which is that node's backend profile. The
  5080 ACL admits only backends, so the operator adds the fleet's own nodes to the list. The `backend` context
  refuses a node's INVITE that has no `Replaces` ([question 8](#open-questions)).
- **If the Replaces doesn't match** (the consultation call ended), the backend gets `NOTIFY 481` and keeps its call.
- **The Peer's `refer` doesn't apply.** A Refer-To with `Replaces` always takes this path. A peer can't resolve a
  dialog between our backend and our node.

### An INVITE with Replaces from a peer

A peer can finish a transfer on its own side by sending the edge a new INVITE whose `Replaces` names a call the edge
already has with it. Say a platform user is talking to one of our voice agents, consults a colleague, and the
platform has the colleague's phone take the user's place.

- **Kamailio sends it to the node holding the call, not by the routes.** When a call between a peer and a node is
  answered, in either direction, Kamailio stores the Call-ID with the node and the Peer in a `replaces` htable. The
  entry is deleted at the BYE and expires after 4 hours, as #51's dialogs do. A new INVITE from a peer with a
  `Replaces` header is looked up there by its Call-ID:
  - found, from the same Peer: relayed to that node, with `X-Edge-Peer` as usual;
  - found, from another Peer: `403`, so one peer can't take over another's call;
  - not found: `481 Call/Transaction Does Not Exist`.
- **FreeSWITCH replaces the leg itself.** The trunks profile matches the Call-ID and both tags to its dialog, bridges
  the new leg to the backend's leg, and ends the old one. The backend may see a re-INVITE, nothing more. The spike
  confirms mod_sofia does this with no dialplan extension of ours.
- **It is recorded as a transfer**, mode `replaces`, peer the sender, outcome `completed` or the refusal.
- **The table lives in the active proxy.** After a failover, calls answered before it can't be replaced (`481`)
  until they end. This is the same bounded trade-off as #51's admission counts.

## A REFER from the far end

A peer (a PBX that called one of our numbers, say) can REFER our leg elsewhere. Today FreeSWITCH would transfer the
backend's leg to the target with no checks.

- **The edge carries it out, as a new call from that peer** ([question 7](#open-questions)). The transfer leg goes
  to Kamailio with `X-Edge-Transfer: peer` and `X-Edge-Peer: <the peer>`, and Kamailio routes it by the inbound
  rules, as if the peer had called the Refer-To number. A peer can transfer a call only to where it could call
  itself: another of our numbers, a fleet, or a Peer an inbound rule names. It can't reach the PSTN through us.
- **The backend's leg is the transferee.** The target, a backend again, gets a new call with the named headers.
  The old backend leg ends when the target answers.
- **The peer's leg is parked and gets the `NOTIFY`** (`confirm_blind_transfer` on the trunks leg), so on a failure
  the peer keeps its call to the old backend.

## A transfer back into the PBX

A backend places a call out through a PBX Peer (#51), then transfers it back into that PBX, to a queue, say.

- **`refer: Pass`, for a PBX that takes a REFER:** the PBX connects the call internally and releases our leg. No
  trunk channels are held afterwards.
- **`refer: Edge`, for one that doesn't** (a common PBX family can't take a blind REFER over third-party trunks):
  the edge bridges a second call into the same PBX. The call then holds two of the PBX's trunk channels until it
  ends, and both count against the Peer's `maxCalls`. Size the PBX's trunk and the cap for it.
- The conversation ID header rides either way: on the REFER, or on the bridged leg.

## Outcomes

| Outcome | Meaning | Status in the backend's `NOTIFY` |
| --- | --- | --- |
| `completed` | The target answered (edge), or the peer reported `200` (pass) | `200` |
| `busy` | `486`, `600` | the status |
| `no_answer` | `480`, `408`, or `ringSeconds` ran out | the status, or `480` |
| `declined` | `603` | `603` |
| `refused` | Another `4xx`–`6xx` from the target or its peer | the status |
| `failed` | A `5xx` from the target or its peer | the status |
| `unroutable` | The edge refused it: scheme, host, no rule, `Reject`, suspended, caller ID | the edge's code |
| `limited` | An admission limit refused it | `503` or `403` |
| `rejected` | Pass: the peer refused the REFER itself | the peer's code |
| `no_notify` | Pass: `202`, then no final `NOTIFY` in `notifySeconds` | `408` |
| `cancelled` | The caller hung up while the target rang | `487` |

- **The backend learns the outcome from its `NOTIFY`.** A SIP stack hands the final status to the code that asked
  for the transfer, which is what a voice agent's fallback needs: it asked, and it hears how it ended.
- **The call record gets a `transfers` list** (#32, PR #103). The tracer already sees every leg through HEP and links
  the transfer leg by `X-CID`. Each entry has `mode` (`edge`, `pass`, `peer` or `replaces`), `kind` (`blind` or `attended`),
  `target` (the Refer-To number), `peer`, `outcome`, `sip_status`, `q850_cause` when one came back, `fallback`
  (whether the caller went back to the backend), and the leg's `call_id`. The call's own `outcome` is unchanged.
  The schema change adds fields only. The build follows #103.

## Metrics and alerts

Kamailio sees every transfer: the transfer leg (edge and peer modes), and the passed REFER with its `NOTIFY`s
(pass). It counts each once, when the outcome is known:

- `kamailio_transfers_total{peer,mode,outcome}`. `peer` is the Peer that took the transfer leg or the REFER, or
  `none` when the edge refused it before choosing one. In modes `peer` and `replaces` it's the Peer that sent the REFER or the INVITE.
- **`no_notify` needs a timer in Kamailio.** On a passed REFER's `202`, Kamailio stores the dialog in an `xfer`
  htable that expires after `notifySeconds`. A final `NOTIFY` removes it, and
  `event_route[htable:expired:xfer]` counts what's left.
- **A ring-out and a caller's hang-up** both end the leg with a CANCEL (`487`). They're told apart by the CANCEL's
  `Reason` (cause 19, no answer, which FreeSWITCH sets on its own timeout). The spike checks it does.
- **`TransferFailuresHigh` (warning):** for 10 minutes, over the last 15 minutes and at least 10 transfers to a
  Peer, more than 20% were `refused`, `failed`, `rejected`, `no_notify` or `unroutable`. `busy`, `no_answer`,
  `declined` and `cancelled` are the callee's choice, and `limited` has its own alerts (#51). Change the thresholds
  in the copy of the rules you deploy.

## What a backend must do

| A backend has to | Because |
| --- | --- |
| Wait for the final `NOTIFY` before hanging up | The fallback needs its leg. A backend that hangs up after the `202` leaves the caller to the fleet's fallback |
| Put context in headers the fleet names, on the REFER or the original call | Only those headers, and User-to-User, cross to the transfer leg |
| Use a Refer-To the edge can route: its own host, a number or a SIP user an outbound rule allows | Anything else is `unroutable` |
| Place an attended transfer's consultation call through the edge | The edge can only replace a dialog it holds |

## What a peer must allow

On top of [#51's list](outbound.md#what-a-peer-must-allow):

| A peer has to | Because |
| --- | --- |
| With `refer: Edge`: take a call whose From is someone else's number, with our number in `Diversion` (or its rules set `transfers: Rule`) | That is a transferred call's caller ID |
| With `refer: Pass`: send a final `NOTIFY` within `notifySeconds` | Without one the edge reports `no_notify` |
| A PBX bridged back into itself: trunk channels for two calls per transferred call | Both legs stay up until the call ends |

## Changes

| Where | What |
| --- | --- |
| `FreeswitchCluster` | `spec.transfers`: `headers`, `ringSeconds`, `notifySeconds`, `hosts` |
| `Peer` | `hosts.requestURI` and `hosts.from` also apply to a REFER's Refer-To and Referred-By. With question 3: `spec.referAtEdge.prefixes`. With question 9: `spec.callerName`. With question 10: `spec.numbers.extensionDigits` |
| `FreeswitchCluster` numbers | with question 10: `spec.dispatcher.numbers.extensionDigits` |
| `SIPRoute` | `setCallerID.transfers: Caller \| Rule` |
| The 5080 ACL | the fleet's own nodes, for attended transfers across nodes |
| FreeSWITCH config (sipbench's) | `confirm_blind_transfer` on backend legs and peer legs; the `transfers`, `peer-transfers` and far-end contexts; `TRANSFER_HOST` removed |
| FreeSWITCH build | the patch for the REFER's headers (question 1) |
| Kamailio | `X-Edge-Transfer` routing, caller ID for transfers, the Refer-To host (keeping URI headers), extensions, header filtering, `kamailio_transfers_total`, the `xfer` htable, the `replaces` htable and its routing |
| Call tracer | the record's `transfers` list |
| Alerts | `TransferFailuresHigh`, with promtool tests |

## sipbench

The runner plays the backend and the caller, and peer mocks play the targets. The runner's own transfer target
goes away: transfers reach a Peer mock through Kamailio, so concurrent runners no longer share `TRANSFER_HOST`.
The mocks gain REFER handling: answer `202` and send a scripted `NOTIFY` (a status, after a delay, or none), and
record the REFER's headers.

| Scenario | Checks |
| --- | --- |
| `transfer-edge-answered` | the backend's REFER reaches a Peer mock through the outbound rule; the backend gets `NOTIFY 200` only once the target answers; caller and target hear each other |
| `transfer-edge-fallback` | busy, no answer, `603`, and an unroutable Refer-To (an unknown host, a number no rule allows): the backend gets `NOTIFY` with the status and hears the caller again |
| `transfer-edge-caller-hangs-up` | the caller hangs up while the target rings; the backend gets `NOTIFY 487`; the outcome is `cancelled` |
| `transfer-edge-limited` | a transfer over the Peer's cap gets `503 Peer Limit` and falls back |
| `transfer-headers` | the conversation ID (from the REFER, and from the original call) and User-to-User reach the target; an unnamed `X-` header and an `X-Edge-*` on the REFER don't |
| `transfer-caller-id` | with `Caller` the target sees the original caller and our number in `Diversion`; with `Rule`, the rule's number |
| `transfer-pass` | a passed REFER reaches a mock that needs `+1` and its own host on the Refer-To; a PBX-shaped mock gets a REFER to extension `7555` untouched, with User-to-User as a header, from a fleet in `E164NoPlus` |
| `transfer-pass-fallback` | the peer's `NOTIFY 486`, and a `202` with no `NOTIFY`: the backend gets the caller back, outcomes `busy` and `no_notify` |
| `transfer-pass-edge-prefix` | on a `Pass` Peer, an extension is passed and a PSTN number is transferred at the edge (with question 3) |
| `transfer-attended` | on one node, and across two nodes: the caller ends up with the consultation call's target, and both backend legs end; on a `Pass` Peer too, where the REFER isn't passed |
| `transfer-replaces-from-peer` | a peer mock's INVITE with `Replaces` reaches the node holding the call and takes the old leg's place with the backend; an unknown Call-ID gets `481`; another Peer naming the call gets `403` |
| `transfer-from-peer` | a peer's REFER to another of our numbers reaches that number's backend; a REFER to a PSTN number is refused and the peer keeps its call |
| `transfer-pbx-hairpin` | a call out through a PBX mock transferred back into it: passed where the mock takes a REFER, bridged where it doesn't (two calls on the PBX's cap), with the conversation ID, User-to-User and the IVR's caller name arriving (`callerName: Pass`) |
| `transfer-record` | the call record's `transfers` entry for an answered, a fallen-back and a passed transfer; `kamailio_transfers_total` follows |

`30-blind-transfer` becomes `transfer-edge-answered`. The gap list in `sipbench/README.md` drops transfers from the
far end and attended transfers. The conformance record's `i3f-5.2-refer` moves to covered, with progress and the
final status in the `NOTIFY` and a leg placed toward a carrier peer.

## Open questions

Each has options and a recommendation. Aaron decides; the answers move into a "Decided in review" section, as in
[outbound](outbound.md#decided-in-review).

1. **The REFER's headers.** FreeSWITCH's blind transfer drops every header on the REFER except Refer-To and
   Referred-By, and voice agents put their conversation ID and sometimes User-to-User there.
   - (a) Patch our FreeSWITCH build: the blind path copies the REFER's `X-` and User-to-User headers onto the
     transferee, with the function the proxy-REFER path already uses. The same patch can read the failure `NOTIFY`'s
     reason phrase from `sip_invite_failure_phrase`.
   - (b) No patch: backends put context in the Refer-To URI (`?User-to-User=...&X-Conversation-Id=...`), which
     FreeSWITCH keeps.
   - (c) No patch, and context comes only from the original call.

   *Recommended: (a), still reading the Refer-To URI's embedded headers.* We already build FreeSWITCH from source.
   The patch is a few lines on a path we test. (b) asks every backend to change. (c) loses the ID a voice agent sets
   mid-call.
2. **A passed REFER that fails.** FreeSWITCH's `deflect` waits 10 s for a final `NOTIFY` and then hangs up our leg,
   whatever the outcome.
   - (a) Keep `deflect` as it is. A failed passed transfer drops the caller.
   - (b) Wait in the dialplan with a timeout (`notifySeconds`), and fall back when the peer still holds our leg.
   - (c) Patch FreeSWITCH to ack the backend from the `NOTIFY` handler.

   *Recommended: (b).* It's config only, and it keeps the promise that no caller is dropped by a failed transfer
   wherever the peer allows it. (c) is the fallback if the loop proves fragile in the spike.
3. **Pass for some targets, edge for others.** The registering carrier took passed REFERs to its PBX's extensions
   but lost one to a PSTN number.
   - (a) `refer` stays per Peer. That carrier is set `Edge`, and its extensions are bridged too.
   - (b) `spec.referAtEdge.prefixes` on the Peer: Refer-To numbers (E.164) starting with one of these are
     transferred at the edge even when `refer` is `Pass`. For that carrier: `["+"]`.
   - (c) Decide by the outbound rules: pass only when a rule would send the number to the same Peer.

   *Recommended: (b).* It answers the finding with a list, the same shape as `allowedDestinations`. (a) holds
   trunk channels for every extension transfer. (c) is clever and hard to predict.
4. **Caller ID on a transfer leg.** The issue asks that the target see the original caller "per the route's caller
   ID policy", and #51's policy replaces any number we don't own.
   - (a) No exception: transfers go out with the rule's number.
   - (b) Always the original caller, with `Diversion` naming ours.
   - (c) Per rule, `setCallerID.transfers: Caller | Rule`, defaulting to `Caller` with `Diversion`.

   *Recommended: (c).* A person taking a transferred call wants to see who is calling. Diversion is how carriers
   attest it. A rule whose carrier refuses that sets `Rule`.
5. **The Refer-To host.**
   - (a) Ignore it: route by the user alone.
   - (b) Take only the edge's own hosts: the node's address, the signaling addresses, and `spec.transfers.hosts`.
     Anything else is `404`, and the caller goes back to the backend.
   - (c) (b), plus a Peer's name, which narrows the rule's Peers to that one.

   *Recommended: (b).* A REFER to another company's host is a mistake the backend should hear about, not a call
   the edge quietly routes somewhere else. (c) can come when a backend needs to pick the carrier.
6. **`tel:` URIs.** The issue lists `tel:` as unroutable. Voice platforms send `tel:+15551230000` for a PSTN
   transfer.
   - (a) Refuse every `tel:` (`404`).
   - (b) Route a global number (`tel:+...`) as `sip:` with that user, and refuse a local one.

   *Recommended: (b).* A global `tel:` names one number unambiguously. The unroutable scenario uses an unknown host
   and a local `tel:` instead.
7. **A REFER from the far end.**
   - (a) Carry it out at the edge, routed by the inbound rules as a call from that peer.
   - (b) Pass it to the backend.
   - (c) Refuse it (`403`).

   *Recommended: (a).* A peer reaches only what it could call itself, so the edge never places a PSTN call for a
   peer. Backends rarely handle an incoming REFER. (c) breaks PBXes that move calls between our numbers.
8. **Attended transfers across nodes.**
   - (a) Admit the fleet's own nodes on 5080, for INVITEs with `Replaces` only.
   - (b) Same node only. Across nodes the backend gets `NOTIFY 403` and can fall back to a blind transfer.
   - (c) Route `Replaces` through Kamailio. This can't work: Kamailio doesn't see the backend's dialog with the node.

   *Recommended: (a).* Backends don't choose which node their consultation call lands on, so (b) fails at random.
   The operator already lists each fleet's nodes.
9. **The caller's name on transfer legs.** The IVR puts a caller name on its transfers, and #51 removes display names
   toward peers.
   - (a) Keep removing it.
   - (b) `spec.callerName: Remove | Pass` on the Peer, default `Remove`, for every call to it. PBX peers set
     `Pass`.
   - (c) Pass it on transfer legs only.

   *Recommended: (b).* A PBX shows the name to the person answering, and carriers use CNAM whatever we send. It's a
   property of who receives the call, not of how the call got there. Mark's requirement that the IVR's caller name
   survive onto the new leg is met only where the receiving Peer is set `callerName: Pass`. Every PBX peer that
   takes the IVR's transfers must set it. `transfer-pbx-hairpin` checks the name arrives. The default stays
   `Remove` for carriers.
10. **Extensions.** #48's formats treat 4 to 15 digits as a number, so a fleet in `E164NoPlus` or `National` rewrites
    a PBX extension such as `7555` ([extensions](#extensions)).
    - (a) `extensionDigits` on both number formats, Peer and fleet, default 0: a user of only digits, no longer
      than that, is never rewritten.
    - (b) Raise #48's minimum for every format from 4 digits to 7. Few real E.164 numbers are shorter, but some
      countries' are, and it changes every Peer at once.
    - (c) Never rewrite a REFER's Refer-To; rewrite only calls.

    *Recommended: (a).* It is opt-in, so nothing changes for existing Peers. A PBX peer and the fleets that transfer
    to it set it to their extension length. (c) breaks the peer that needs `+1` added to a 10-digit Refer-To.
