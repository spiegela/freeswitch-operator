# #52 spike: FreeSWITCH's transfer behaviour

Started as the #52 spike; kept as the test of our FreeSWITCH patch (`make check-freeswitch-transfers`). It checks, on `freeswitch:dev` (FreeSWITCH 1.11.4), what [docs/transfers.md](../../docs/transfers.md)
took from reading FreeSWITCH's source, before any operator code. `run.sh` starts two FreeSWITCH containers with
sipbench's config and the spike's dialplans (`dialplan/`), plus one container for the spike's user agent (`ua/`).
The agent plays the caller, the backend, the target and the peer. Every party sends RTP with its own payload byte,
so "who talks to whom" is measured, not inferred from signaling.

```sh
hack/spike-52/run.sh                  # results/run.txt
SPIKE_VERBOSE=1 hack/spike-52/run.sh  # with every SIP message
```

## What it settled (2026-12-07): 16 of 16

| Read from the source | On freeswitch:dev |
| --- | --- |
| Without `confirm_blind_transfer`, the backend gets `NOTIFY 200` at once | Yes: 0.02 s after the REFER, while the target was still ringing |
| The blind path drops the REFER's own headers | Yes: neither the REFER's `X-Conversation-Id` nor its `User-to-User` reached the target. The original INVITE's `X-` headers did (all of them) |
| With `confirm_blind_transfer`, `NOTIFY 200` waits for the target's answer | Yes: 2.06 s, for a target answering after 2 s |
| `blind_transfer_ack false` sends the status, and `intercept` puts caller and backend back together | Yes, for 486, 603 and a ring-out: RTP flowed both ways again, and no BYE was sent |
| The failure `NOTIFY`'s phrase is the code again | Yes: `SIP/2.0 486 486`, even with `sip_invite_failure_phrase` set |
| `deflect` waits up to 10 s, then hangs up our leg whatever the outcome | Yes: BYE 1.1 s after the peer's `NOTIFY 486`, and 9.4 s after no `NOTIFY`. The backend got no `NOTIFY` at all and stayed parked |
| The wait loop (`sip_refer_continue_after_reply`, polling `sip_refer_target_status_code`, `sched_transfer` as the timeout) falls back | Yes: 486, no NOTIFY (408 after 4 s), and a refused REFER (`403`, from `sip_refer_status_code`) each put caller and backend back, still bridged 3 s after the timeout would have fired. A `NOTIFY 200` acks `200` |
| Attended, same node: FreeSWITCH finds the Replaces dialog | Yes |
| Attended, across nodes: the "nightmare transfer" INVITEs the other node with Replaces | Yes: the caller ended up with the target through both nodes, and the consultation leg got a BYE |

What the build has to add, none of it a change of design:

- **A ring-out has no SIP status.** FreeSWITCH cancels the leg, so `last_bridge_proto_specific_hangup_cause` is
  empty and the ack would send `403 Forbidden`. The dialplan maps `NO_ANSWER` (and other timeouts) to `480`
  (`failed-no-answer` in `dialplan/transfers.xml`).
- **After `NOTIFY 200` the backend's leg stays parked until the backend hangs up** (FreeSWITCH's `park_timeout` is
  600 s). The transfers context ends it a few seconds after the ack, for a backend that doesn't.
- **The phrase fix** goes in decision 1's patch (FreeSWITCH reads `sip_invite_failure_status` twice).

## The patch's test

`images/freeswitch-base/patches/0001-transfer-refer-headers.patch` makes the blind path keep the REFER's `X-` and
User-to-User headers, and reads the failure `NOTIFY`'s phrase from `sip_invite_failure_phrase`. The checks now
expect both. On an image built with both patches all 35 pass (`results/patched.txt`, 2026-12-16). On the stock image four fail:
the headers, and the phrase in three `NOTIFY`s (`results/stock.txt`).

`0002-transfer-transferee-gone.patch` acks a transfer whose transferee ended before its dialplan could, and keeps a
refused REFER's reason phrase. The kind bench found both (2026-12-16); sections 3b and 3c check them against the
edge's own context.

## The edge's own transfers context

Section 1 also runs against sipbench's `dialplan/transfers.xml` (copied in as `edge-transfers.xml`; `EDGE_TRANSFERS`
names another file), with targets ringing 4 s. Every fallback case then has the backend hang up, as an agent does
after its closing line, and checks that the caller gets a BYE rather than staying on a parked, silent leg. On the
stock image (2026-12-09) the edge's context passes all eight; the four failures are the spike context's, above.

## Attended transfers without their call, Replaces, and a REFER from the far end (2026-12-16)

Sections 5 to 7, run on the patched image before the second half of #52's build:

| Question | Answer |
| --- | --- |
| An attended REFER whose Replaces names no call | The backend gets a failure `NOTIFY` and keeps its call, whether the host is this node's or the other's. It needs the dialplan's help: an INVITE whose Replaces matches nothing runs the context as a new call, with the Call-ID in `sip_replaces_call_id`, and `replaces-nothing` answers it `481` |
| An INVITE with Replaces on the trunks side | The new leg takes the old one's place with the backend, the old leg gets a BYE, and no dialplan runs |
| A REFER from the caller, with `confirm_blind_transfer` on the caller's leg | The backend's leg runs the transfers context and talks to the target. The REFER's `X-Edge-Transfer` and `X-Edge-Peer` reach the new leg. The caller gets the outcome in its `NOTIFY`, and the backend back on a failure |

```sh
docker build -t freeswitch-base:dev images/freeswitch-base
docker build --build-arg BASE=freeswitch-base:dev -t freeswitch:dev images/freeswitch
make check-freeswitch-transfers
```
