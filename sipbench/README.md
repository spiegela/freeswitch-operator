# sipbench

A SIP test bench for an edge: a FreeSWITCH SBC that takes calls from carriers and PBXs ("trunks") and
bridges them to whatever sits behind it ("the backend"). sipbench plays every other party:

- **the far end**: places calls into the edge with chosen headers and codecs, plays and detects tones, sends
  and receives RFC 2833 digits, cancels, and hangs up;
- **the backend**: `mockbackend`, a scriptable user agent server that stands in for the real thing (a SIP
  gateway in front of a voice agent, a PBX, anything) until it exists, and records what each call received;
- **transfer targets**: the runner answers the calls the edge places when the backend asks for a transfer.

Every scenario then checks what each end saw: SIP response codes, audio in both directions, digits, headers,
who hung up, and the codec. Swap the mock for a real backend later and the same scenarios keep running; the
checks that need the mock's records are skipped.

```
 far end (runner)          edge (FreeSWITCH)                 backend (mockbackend)
 ─────────────────  5060   ───────────────────────   5080 →  ─────────────────────
  INVITE + X- hdrs  ─────► trunks ── bridge ── backend ─────►  route by R-URI user
  600 Hz   ◄───────────────────── RTP ─────────────────────►   1000 Hz
                                     ▲  REFER (ended here)  ◄──
 transfer target  ◄── INVITE ── transfers context
 (runner :5090)       1800 Hz
```

## Quick start

Needs Docker with Compose. No accounts, nothing leaves the machine.

```sh
docker compose up -d --build                                   # edge, mock backend and mock IVR application
docker compose run --rm --use-aliases sipbench run scenarios   # run every scenario
docker compose run --rm --use-aliases sipbench run -run 'dtmf|transfer' -json reports/run.json -junit reports/junit.xml scenarios
docker compose down
```

`--use-aliases` matters: the edge places transfers to `sipbench:5090`, so the runner must answer to that
name on the compose network.

`-short` leaves out the scenarios marked `long: true`. `-parallel <n>` runs up to n scenarios at once, first, among
those that leave the edge and the network alone: no `setup`, `actions`, `impairments`, `peers`, `routes` or `metrics`, which would
disturb or count each other's calls. The rest then run one at a time. Results stay in file order either way.

Unit tests and the integration test:

```sh
go vet ./... && go test ./...           # unit tests, including real calls between the runner and an in-process mock
docker compose up -d --build
docker compose run --rm integration     # go test -tags integration: every scenario as a subtest
docker compose down
```

On a cluster, behind Kamailio and a `FreeswitchCluster`: `make kind-up kind-deploy kind-bench` from the repository
root (see [the edge on kind](../docs/development.md#the-edge-on-kind)). The same configuration and scenarios run there:
[`freeswitch/kustomization.yaml`](freeswitch/kustomization.yaml) turns `freeswitch/conf` into one ConfigMap per
directory, and [`k8s/`](k8s/) holds the mock backend, the runner's transfer Service and the runner Job. Add a file
under `freeswitch/conf` to that kustomization too; `go test ./...` fails until you do. `hack/kind.sh bench <regexp>`
runs only the scenarios whose names match.

The [report card](report-card/README.md) records the latest release's runs on kind and in compose, and how much of
the [conformance record](conformance/README.md) the scenarios check. `sipbench report-card` writes it from the two
runs' JSON reports; `make report-card-run` at the repository root runs both benches and writes it, and CI does the
same after every release.

Each of `-edge`, `-mock`, `-mock-sip`, `-esl`, `-esl-password`, `-target`, `-caps`, `-run` and `-json` takes its default from
`SIPBENCH_<FLAG>` (`SIPBENCH_ESL_PASSWORD` for `-esl-password`). `-json -` writes the report to stdout and the
summary to stderr. A variable set to the empty string counts as set,
so `SIPBENCH_ESL=""` turns the event socket off rather than falling back to `freeswitch:8021`.

Set `SIPBENCH_SIP_DEBUG=true` with `-log-level debug` to log every SIP message the runner sends and receives. The mock backend does the same with `MOCK_SIP_DEBUG=true` (`kubectl -n telephony set env deploy/mockbackend MOCK_SIP_DEBUG=true`).

## Peer mocks

A mock route can stand in for a peer (a carrier, a PBX) instead of a backend. The peer features at the edge are
tested against these; scenarios 160–164, 166 (TeamUp-shaped) and 167 (Zoom-shaped) show each one on its own, called straight with `at: mock` (no edge).

```yaml
backend:
  routes:
    "*":                                    # "*" takes every user no other route names
      require: {host: carrier.test, e164: true}   # else 404 (host) or 484 (not E.164)
      steps: [{answer: {}}]
    zoom:
      require: {host: zoom.test, toHost: true, referTo: "+1"}  # To names host too (else 404); REFER to +1… (else 403)
      steps: [{answer: {}}]
    teamup:
      require: {fromName: true}             # From host must be a name, not an IP (else 403)
      steps: [{answer: {}}]
    proxy-auth:
      challenge: {code: 407, realm: carrier.test, username: edge, password: s3cret}  # 401 (default) or 407
      steps: [{answer: {}}]
    "+15555550123":
      registrar: {mode: all, ringMs: 2000}  # all | latest | single
      steps: [{answer: {}}]                 # run on the caller's leg once a contact answers
```

- **require** refuses a Request-URI, To or From the peer wouldn't take, after any challenge. A REFER it takes, the
  mock carries out: it calls the Refer-To and holds that leg until the call ends. A call sends a REFER with a
  `refer: {to: user}` step and checks the answer with `expect: {referStatus: 202}`; `domain: zoom.test` names that host in its Request-URI and To while still sending
  to `at`'s address, and `from: user@host` names its From host.
- **challenge** asks for digest credentials on every INVITE and REGISTER without valid ones. The mock records how
  many challenges a call needed (`backend: {challenged: 1}`); the challenged INVITEs aren't legs of their own. A
  call answers a challenge with `auth: {username, password}`.
- **refer** answers a REFER as scripted instead of carrying it out: `{status: 405}` refuses it; `{notify: 486,
  afterMs: 1000}` takes it (202) and sends a NOTIFY with that status a second later (after a 200 the mock hangs up, as
  a peer that took the caller does); `{}` takes it and never sends one. What arrived is checked with
  `backend: {referReceived: {to: "sip:7555@", by: "@edge.test", headers: {User-to-User: ...}}}` (`to` and `by` are
  looked for in the Refer-To and Referred-By), or `{none: true}`.
- **registrar** keeps the REGISTERs for its user, and sends a call to that user on to the registered contacts:
  `all` keeps every contact and tries each in the order they registered (`ringMs` each, default 10 s) until one
  answers; `latest` keeps only the newest; `single` refuses a second contact with 403 while the first is
  registered. Registrations are kept per run when the REGISTER carries `X-Sipbench-Call`, and for every run
  otherwise.

`at: mock` on a call or raw message sends it to the mock's SIP address (`-mock-sip`, by default `-mock`'s host on
port 5060) instead of the edge; in a raw message `{{edge}}` is then the mock's address, and `{{target}}` is the
runner's transfer target, which answers any call. `at: node` on a raw message sends it straight to an Active
FreeSWITCH member's own address (port 5060, or the message's `port`), past Kamailio, as anything else in the cluster
could; it needs `requires: [fleet]`. With `from: node-pod` the runner sends it from a pod it starts on that member's
node instead (`sipbench send`, from the `-blackout-image` image), for a message that must come from somewhere other
than the runner; only `expect.status` is checked. `at: backend` on a call places it into an Active member's backend
profile (5080), as the fleet's backends do: a call out through the edge ([outbound calls](../docs/outbound.md)). The
runner is one of the kind fleet's `spec.backends`. `member: 2` places it into the second Active member's, for two
calls on different nodes. `replaces: <call>` puts a `Replaces` on a call's INVITE, naming another of the scenario's
calls once that is answered. A scenario's routes may carry `secrets:` (credentials kept in
Secrets of those names while the route exists, for a backendRef's `authSecretRef`), and a `suspendRule` action sets
a rule's kill switch. A `reject` step takes `q850:` for a carrier's `Reason: Q.850` header.

## Results

On the project's FreeSWITCH 1.11.4 (`images/freeswitch`, git 795228a): amd64 by CI at commit ddb4704, arm64 locally on this change:

| Run | Architecture | Passed | Failed | Skipped |
|---|---|---:|---:|---:|
| Through Kamailio on kind, 3-node `FreeswitchCluster` ([report card](report-card/README.md), CI) | amd64 | 63 of 66 | 0 | 3 |
| Compose, one FreeSWITCH ([report card](report-card/README.md), CI) | amd64 | 37 of 66 | 1 | 28 |
| Compose, one FreeSWITCH, three consecutive runs (local) | arm64 | 37 of 66 | 0 | 29 |

The amd64 compose failure was `barge-in-vad-mode`: it needs the exporter's relay, which compose doesn't run, and now
skips there (`barge-in-relay`). It failed the same way on drachtio's build. `raw-message-api-proto`, added after
these runs, passes in compose on arm64. Skips are scenarios whose capabilities a run lacks; the report card names
each one's reason. The kind bench wasn't re-run on arm64. The three runs on drachtio's FreeSWITCH 1.10.10
(`drachtio/drachtio-freeswitch-mrf:0.9.6`) are in this file's history, at commit ddb4704.

## Bench conventions

Each end plays a frequency only it uses, so hearing it proves the path from that end:

| Tone | Played by |
|---|---|
| 600 Hz | far end (runner caller) |
| 1000 Hz | backend (mock) |
| 1400 Hz | edge fallback |
| 1800 Hz | transfer target (runner) |

Tones are detected with a Goertzel filter on 20 ms frames; a tone counts as heard after 200 ms. Each end also
records, per tone, the longest it went missing once it had started (`audioGapsMs`), timed by arrival and up to the
call's end, so a tone that stops arriving for good counts as missing from its last frame to the hangup. A far end
that plays a tone throughout can then be checked for "audio both ways the whole time" with `maxAudioGapMs`.

Every call carries `X-Sipbench-Call: <run>-<scenario>-<call>-<n>`. The edge passes X- headers through (which is
itself under test), so the mock and the transfer target can file what they saw under the call that caused it.
`<run>` is fresh for every scenario run (8 random hex digits from the runner, then a counter), and the mock keeps
each run's routes and records apart: runners sharing one mock don't see or clear each other's. The mock also
records where each INVITE came from (`source`), which on a cluster is the edge node that sent it.

## Scenarios

One YAML file per scenario in `scenarios/`. An example with the common fields (the rest, such as `peers`, `routes` and
`names`, are in `internal/scenario/scenario.go`):

```yaml
name: example
area: transfers
requires: [mock]                 # skipped unless the run provides every capability listed
long: false                      # true: sipbench -short leaves it out (pull requests' CI runs -short)
setup: []                        # FreeSWITCH API commands over the event socket before ...
teardown: []                     # ... and after
backend:                         # routes added to the mock for this scenario only
  routes:
    transfer:
      steps:
        - answer: {}
        - tone: {hz: 1000, ms: 1000}
        - refer: {to: target}
target:                          # how the runner answers transfers (default: answer, 1800 Hz)
  steps: [{answer: {}}, {tone: {hz: 1800, ms: 3000}}, {wait: {ms: 30000}}]
  routes: {"+15555550101": [{reject: {code: 486}}]}   # other scripts for some called users
options: {expectStatus: 200}     # optional OPTIONS check
calls:
  - id: a
    to: transfer                 # the user dialled; the mock picks its route by it
    startMs: 0                   # delay, so calls can overlap
    transport: tls               # over TLS, from the runner's own certificate (needs tls); unset: UDP
    srtp: true                   # offer SRTP and nothing else (RTP/SAVP with keys); needs transport: tls
    legacyCipher: true           # offer TLS 1.2 with AES256-SHA and nothing else; needs transport: tls
    keepaliveMs: 5000            # OPTIONS this often on the call's connection, reconnecting when one goes unanswered
    codecs: [pcmu, pcma]         # offered, in order; telephone-event is always offered
    headers: {X-Conversation-Id: 2b9e4c71}
    cancelAfterMs: 0             # >0: CANCEL if not answered by then
    steps:                       # after answer: tone, speech, digits, wait, echo, refer, hangup
      - tone: {hz: 600, ms: 7000}
      - hangup: {}
    maxDurationMs: 30000
    startAfter: ""               # an action's name: start once that action is done (startMs counts from then)
    expect:
      status: 200                # or tlsRefused: true: the edge refuses the TLS handshake
      responseHeaders: {}        # X- headers and Reason on the final response; "" means present with any value
      tonesHeard: [1000, 1800]
      tonesNotHeard: []
      maxAudioGapMs: 0           # >0: no tone in tonesHeard may go missing longer than this once started
      audioBack:                 # when audio came back both ways after a failover's outage (the later end's longest gap)
        afterFailoverMs: 5000    # from the operator starting the failover; needs a waitFailover action
        afterDarkMs: 15000       # from the node going dark; needs a blackoutNodeOf action
      digits: null               # e.g. "4321"
      endedBy: local             # local: the runner hung up; remote: the edge did
      codec: PCMU
      answer: RTP/SAVP+keys      # the answer's audio sections: each one's profile, +keys with SRTP keys (or RTP/AVP)
      mediaAddress: fleet        # the answer's SDP c= (audio's, else the session's): an IP, or fleet (see below)
      backend:                   # what the mock recorded (needs the mock)
        calls: 1                 # legs that reached it; 0 means none must have
        referAccepted: true
        referNotify: 200         # the final NOTIFY its REFER got; also on the caller (expect.referNotify)
        referNotifyMs: {min: 2000, max: 5000}   # and how long after the REFER
        otherNodeThan: ""        # another call's id: this one must have come from a different edge node
        endedBy: remote
        infos:                   # INFOs received mid-call (keypad ones aside); each entry counts its matches
          - {contentType: application/x-barge-in+json, fields: {party: caller}}  # min 1 by default
          - {contentType: application/x-barge-in+json, fields: {party: agent}, max: 0}
      target:                    # what the transfer target recorded
        answered: true
        offer: RTP/AVP           # the audio sections it was offered, as answer above; also on backend
        tonesHeard: [600]
        headers: {X-Conversation-Id: 2b9e4c71}
      livekit:                   # what the stand-in LiveKit agent saw of the call (needs livekit)
        joined: true             # default; false: no participant may join for the call
        attributes: {sipbench.bargeIn: freeswitch}   # the participant's, LiveKit SIP's own or mapped from headers
        data:                    # data packets the call's participant sent the room; each entry counts its matches
          - {topic: barge-in, fields: {party: caller, event: speech-started}}
          - {topic: barge-in, fields: {party: agent}, max: 0}
      callTrace:                 # what the call tracer made of the call (needs call-trace and sip-trace)
        outcome: answered        # the call span's call.outcome
        failed: false            # the call span is an error
        ackMissing: false        # the call span's call.ack_missing
        invites: 2               # INVITE spans in the trace (0: unchecked)
      cdr:                       # the call tracer's call detail record (needs cdr and sip-trace)
        outcome: busy            # answered, busy, no_answer, cancelled, refused or failed
        hangup: ""               # caller or callee; empty must be empty
        sipStatus: 486           # the final status to the caller's INVITE (0: unchecked)
        legs: [486]              # each leg's final status, in order (empty: unchecked)
        incomplete: false        # the record says complete: false
        talked: false            # the record has a talk time
        transfers:               # the record's transfers, in order, every field as given
          - {mode: edge, kind: blind, target: "+15555550102", peer: targets, outcome: busy, sipStatus: 486, fallback: true}
        minSetupMs: 0            # the record's setup time is at least this
```

Capabilities a run provides are set with `-caps` (default `mock,esl,codec:pcmu,codec:pcma,sip-trace`): `mock` when
the backend is mockbackend, `ivr` when the edge can reach `mockivr`, the stand-in IVR application
([docs/ivr.md](../docs/ivr.md)), `esl` when the runner can reach FreeSWITCH's event socket, `codec:*` for codecs the
edge and runner both support, `proxy` when the edge address is Kamailio rather than a FreeSWITCH node, `fleet`, added by `-fleet namespace/name` (`SIPBENCH_FLEET`), when the runner
can act on the FreeswitchCluster under test, `netem` when the runner may impair its own traffic with tc (it
needs `NET_ADMIN`; compose and the kind Job provide both), `sip-trace` when the edge address is a SIP node's
own address, not a Service VIP, so a call can keep all its SIP on one socket (see Impairments below),
`tls`, added by `-tls-edge` (`SIPBENCH_TLS_EDGE`), when the runner can call the edge over TLS and has a certificate of
its own in `-tls-dir` (a Peer's destination can then be `srtp` or `tls`, the transfer target over TLS with and without
SRTP; `tls-legacy`, which negotiates only `AES256-SHA`; or `tls-runner-ca`, `tls-expired`, `tls-wrong-name` or
`tls-unknown-ca`, whose certificates come from the runner's own CA, the Secret `sipbench-runner-ca` while a Peer names
it), and
`address-pool` when the FreeswitchCluster under test draws its external address from a SIPAddressPool,
`chat-unauthenticated` when the edge is one FreeSWITCH whose profiles take SIP MESSAGE without authentication
(`ENABLE_CHAT=true`, `AUTH_MESSAGES=false`; compose), `barge-in-relay` when an exporter runs beside each FreeSWITCH node to relay its barge-in detections to the
backend as SIP INFO (a fleet with `spec.metrics`; compose has none), `spare-node` when the fleet has an edge node it doesn't use, holding no pool address of its own (see
`moveFreeswitchOf` below; the kind Job offers it: two FreeSWITCH nodes on three edge nodes), `proxy-standby` when the
edge address is a pool address the active Kamailio holds, with a standby waiting for it (the kind Job), `call-recovery`,
added with `-fleet` when the FreeswitchCluster's `spec.env` sets `TRACK_CALLS=true` and a `CORE_DB_DSN` and its
`spec.recovery` is set, so its calls survive a crash in a shared recovery table and come back when FreeSWITCH
starts again, and
`node-blackout`, added by `-blackout-image` (`SIPBENCH_BLACKOUT_IMAGE`) with `-fleet`, when the runner may take an
edge node off the network (see `blackoutNodeOf` below), and `livekit`, added by `-lkagent <url>`
(`SIPBENCH_LKAGENT`), when calls to `lk<number>` reach LiveKit SIP and the stand-in agent below can be asked what
its room saw, and `call-trace`, added by `-call-tracer <host:port>` (`SIPBENCH_CALL_TRACER`), when a call tracer
(`cmd/call-tracer`) takes HEP there and exports its spans to the runner at `http://127.0.0.1:4318/v1/traces`: the
runner sends it copies of the SIP of each call whose scenario checks `callTrace`, as the far end would capture them
(what the runner sent that got through, and all it was sent). The kind Job runs one beside the runner; compose
doesn't, so those scenarios skip there. `cdr`, added by `-cdr-dsn <pgx DSN>` (`SIPBENCH_CDR_DSN`) with
`-call-tracer`, when that call tracer writes its call detail records to that PostgreSQL with
`-cdr-conversation-header=X-Conversation-ID`: the runner puts a conversation id (the call's bench id) on the INVITE
of each call whose scenario checks `cdr`, and reads its record back by it, as a backend would. A call at the mock gets
its record from the runner's own copies; one through the edge needs `edge-capture`, added by `-edge-capture`
(`SIPBENCH_EDGE_CAPTURE=true`) with `-cdr-dsn`, when Kamailio and the FreeSWITCH fleet capture to a call tracer
writing to that database (on kind, `deploy/kind/call-tracer.yaml`): its record has every hop, so failovers, the
node and the backend's leg show, and the runner sends no copies of such a call. `failovers: <n>` in `cdr` checks
the first.

### LiveKit: the stand-in agent

`lkagent` (in the same image) stands in for a LiveKit agent. It does not yet stand in for the agent runtime. At
start it replaces LiveKit SIP's `sipbench` inbound trunk and dispatch rule. The new trunk takes calls from private
addresses and copies `X-Sipbench-Call` and `X-Barge-In-VAD` into the participant's attributes (`sipbench.call`,
`sipbench.bargeIn`). The new rule sends every call to the room `sipbench`. It then joins that room, publishes a
voice track of silence and subscribes to the callers. LiveKit SIP answers a call only after its participant has
subscribed to someone's track. It records each participant and the data packets they send, and serves them at
`GET /calls?benchCall=...` for the runner. Two things follow from the room being shared:

- Calls in it at the same time hear each other's callers, so a scenario that checks what the edge hears from the
  agent runs its calls one after another.
- LiveKit SIP names a participant `sip_<caller number>`, so concurrent calls need different `from` numbers.

On kind, `hack/kind.sh livekit` deploys it with Valkey, the LiveKit server and our patched LiveKit SIP
(`deploy/kind/livekit`). `hack/kind.sh bench` then gives the runner `SIPBENCH_LKAGENT`.

### Raw messages: what sipgo won't send

The runner's SIP stack only builds well-formed requests. `raw:` sends hand-written messages to the edge byte for
byte, one exchange after another before the calls: Max-Forwards 0, a missing Call-ID, an unknown scheme or SIP
version, broken Content-Length, a CANCEL or response that matches nothing, legal but tortuous syntax.

```yaml
requires: [proxy, mock]          # proxy: the edge address is Kamailio (the kind runner)
raw:
  - id: invite-udp
    transport: udp               # or tcp
    waitMs: 3000                 # for a final response, or for silence (noResponse)
    message: |                   # LF becomes CRLF; a header-only message gets its closing blank line
      INVITE sip:agent@{{edge}} SIP/2.0
      Via: SIP/2.0/{{transport}} {{local}};branch={{branch}}
      Max-Forwards: 0
      From: <sip:sipbench@{{localHost}}>;tag={{tag}}
      To: <sip:agent@{{edge}}>
      Call-ID: {{callId}}
      CSeq: 1 INVITE
      X-Sipbench-Call: {{bench}}  # so the mock files anything that gets through under this exchange
      Content-Length: {{len}}      # the body's length, computed
    expect:
      status: 483                # the final response; or noResponse: true; or closed: true (tcp)
      provisional: [100]         # must arrive before the final response
      withinMs: 200              # the first response, from sending
      headers: {Unsupported: x}  # on the final response; the value must contain this ("" = present)
      copied: [Via, From, To]    # the first response carries these as sent (Via may gain received/rport)
      kamailioReply: true        # Kamailio made the final response itself: its To-tag has the form Kamailio's own
                                 # replies get (an MD5 in hex, then a suffix). Server can't tell: the edge sets
                                 # Server: edge on every reply. Not for a request with a To-tag.
      backend: {calls: 0}        # what the mock recorded under {{bench}}
```

Placeholders: `{{edge}}`, `{{local}}`, `{{localHost}}`, `{{localPort}}`, `{{transport}}`, `{{branch}}`,
`{{callId}}`, `{{tag}}`, `{{bench}}`, `{{len}}`, `{{target}}` (the runner's transfer target), `{{nul}}` (a zero byte) and
`{{pad:N}}` (N filler bytes); any other is an error. Over UDP the message is resent at 500 ms,
1 s and 2 s while nothing has come back, from an unconnected socket, since the edge may answer from another
address than the one it was sent to. An INVITE answered 2xx is acknowledged and hung up (`hangupAfterMs`, default
500), and the BYE must get 200; a non-2xx is acknowledged. `port: 5080` sends a message to another port on the
edge's host (a FreeSWITCH node's other profile), and `{{edge}}` names that address. Messages are written in our own words, never copied from
the RFC 4475 or ETSI texts.

### Actions: driving the fleet during a scenario

`actions:` is a timeline that runs alongside the calls, one action after another. Each waits for its triggers
(`afterAnswered: <call>`, `afterEnded: <call>`, then `afterMs`) and does one thing:

| Action | Effect |
|---|---|
| `drainNodeOf: <call>` | what `kubectl drain` does to the call's edge node: cordon it, evict the FreeSWITCH pod |
| `crashFreeswitchOf: <call>` | crash FreeSWITCH in the call's pod (`fsctl crash`: no drain, its calls left in the recovery table); done once the kubelet has restarted it and it is ready, and fails if it doesn't crash. Needs `call-recovery` |
| `expectRecovered: <call>` | check the recovery on start in the call's pod (the operator's postStart hook, which runs `sofia recover`; it writes what it did to `/run/freeswitch-operator/recovered`); waits for it, and fails unless it took exactly the legs of the scenario's live calls on that pod. Needs `call-recovery` |
| `moveFreeswitchOf: <call>` | move the call's pod to a spare edge node, as a lost node's would move: cordon its node, delete the pod, crash FreeSWITCH under its drain (so the kubelet doesn't restart it in place, where it would recover the calls itself), then delete the pod at once; done once the replacement takes calls on another node, and fails unless the pod has an external address and the replacement holds the same one. Needs `spare-node` and `call-recovery` |
| `killAppOf: <call>` | kill, with no grace, the `mockivr` replica that answered the call's first request (its log says which). Fails unless another is ready. Needs `ivr` |
| `expectAppElsewhere: <call>` | check that another replica answered a later request of the call, after `killAppOf` |
| `failOverOf: <call>` | ask the operator to fail over the call's member now, as a person would: annotate its pod `sip.instruments.com/fail-over=true`; done at once (`waitFailover` waits for the replacement). The operator fences the node, which the runner unfences when the scenario ends. Needs `spare-node` |
| `uncordon: {}` | uncordon every node this scenario cordoned |
| `rollFleet: {}` | set `SIPBENCH_ROLL` on the fleet's pod template, so the operator rolls every pod |
| `breakConfig: {configMap, key, replace or match, with}` | edit a ConfigMap the fleet reads: the first `replace` (literal text) or the first match of `match` (a Go regular expression; `with` may use `$1`) |
| `restoreConfig: {}` | put back every ConfigMap `breakConfig` edited |
| `waitMember: {of: <call>, state, timeoutMs}` | wait until the call's pod is `Active`, `Draining`, `Starting` or `Gone` |
| `waitFleetCurrent: {timeoutMs}` | wait until every pod runs the latest template and takes calls, and every KamailioCluster dispatching to the fleet holds a list of all of them (a reload after that would restart its probes of a node a later scenario takes away) |
| `expectRollStuck: {forMs, timeoutMs}` | wait for a roll's first replacement, then fail if the roll goes further within `forMs`, more than one pod stops taking calls, or the replacement takes calls |
| `blackoutNodeOf: {of, forMs}` | take the call's edge node off the network for `forMs` (at most 10 minutes), as if it had lost power; done once the node is dark |
| `waitNode: {of, state, timeoutMs}` | wait until the call's node is `Ready` or `NotReady`, as Kubernetes reports it |
| `waitFailover: {of, timeoutMs}` | wait until the operator has failed the call's pod over: a pod of the same name takes calls on another node |
| `blackoutProxy: {forMs}` | as `blackoutNodeOf`, for the node of the Kamailio that holds the edge's address. Needs `node-blackout` and `proxy-standby` |
| `waitProxyTakeover: {timeoutMs}` | wait until another Kamailio than the one `blackoutProxy` took dark holds the edge's address and is ready |
| `removePeers: {}` | delete the scenario's Peers, and wait until every Kamailio has loaded the change |
| `moveName: {name, addresses}` | give one of the scenario's `names` new addresses, and wait until every Kamailio has followed it |
| `downDestination: <endpoint>` | a peer endpoint the runner serves stops answering |
| `waitPeerAvailable: {peer, message, timeoutMs}` | wait until the Peer's `Available` condition has the message on every KamailioCluster |
| `suspendRule: {route, rule, suspended}` | set or clear a route rule's kill switch |
| `renewCertificate: {timeoutMs}` | have cert-manager renew the edge's certificate, and wait until a new connection gets it. Needs `tls` |
| `hangup: <call>` | the runner hangs the call up |

A call's pod is found from where the mock received the INVITE: the fleet runs on the host network, so that is a
member's address. Whatever happens, a scenario ends with its cordoned nodes uncordoned and its edited ConfigMaps
put back. Every action but `hangup` needs the `fleet` capability, and a scenario using them must say
`requires: [fleet]`; `blackoutNodeOf` also needs `node-blackout`, `blackoutProxy` that and `proxy-standby`,
`renewCertificate` `tls`, `crashFreeswitchOf` and `expectRecovered` `call-recovery`,
`moveFreeswitchOf` both `spare-node` and `call-recovery`, `failOverOf` `spare-node`, and `killAppOf` `ivr`. The runner's access is in
`k8s/runner-rbac.yaml`.
Results carry a `timeline` of what each action did and when. A scenario that waits for a failover also gets a
breakdown of it (`phases`, and under the result in the summary): the node going dark, the member's signals beginning,
it turning Failed, the failover starting and the pod deleted (from the operator's `status.lastFailover`), the
replacement created, scheduled and started, its recovery on start finding its SIP profiles running and recovering the
calls, each call's audio coming back at either end, and the replacement turning ready. The operator's and
Kubernetes' times are to the second; the runner's and the recovery hook's to the millisecond.

`blackoutNodeOf` can't reach a node from the runner's pod, so it runs `sipbench blackout` on the node: a pod placed
there by `nodeName`, tolerating every taint, on the host network and as root with `NET_ADMIN`, from the image
`-blackout-image` names (the runner's own; the namespace must admit privileged pods). Three seconds after it starts,
so the kubelet can still report it running, it hangs tc `matchall` drop filters off a `clsact` qdisc on the
interface holding the node's address, both ways: nothing gets in or out, ARP included, while the node's processes
keep running. After `forMs` it removes them, or sooner if the pod is deleted (once the node hears of it). Its log
says when the node went dark and came back, and goes into the timeline. A scenario doesn't end until the pod is
seen to finish, so the next one finds the node back. The pod must be allowed to finish: a blackout killed outright
(SIGKILL, the node's container runtime restarted) leaves its node dark until someone removes the filters on the
node itself (`tc qdisc del dev eth0 clsact`; on kind, through `docker exec`).

`expect.mediaAddress: fleet` also needs it: the address the edge's answer gives for media must be one of the
fleet's pods' external addresses, as the operator records them in each pod's `sip.instruments.com/external-address`
annotation (a SIPAddressPool's binding, such as an Elastic IP). They are read after the calls, so a pod replaced
during the scenario counts with its replacement's. Every answered call's result carries `mediaAddress`, checked
or not.

### Impairments: a bad network between the carrier and the edge

`impairments:` puts a scenario's calls behind a worse network, in the vocabulary of
[`conformance/impairment.yaml`](conformance/impairment.yaml):

```yaml
requires: [mock, netem, sip-trace]
impairments:
  - {link: carrier-edge, direction: both, traffic: rtp, delay: 40ms, jitter: 3ms, loss: 1%, burst: 2}
  - {link: carrier-edge, direction: both, traffic: all, loss: 100%, at: 5s, for: 2s}     # a 2 s blackhole
  - {link: carrier-edge, direction: from-edge, traffic: sip, drop: first 100 and first 180}   # needs sip-trace
  - {link: carrier-edge, direction: to-edge, traffic: sip, match: ACK, delay: 1s}
```

Two mechanisms, chosen by the knobs:

- **tc netem** for `loss`, `burst`, `delay`, `jitter`, `reorder` and `duplicate`, on the runner's own interface
  toward the edge: the runner is the carrier, so this is the carrier-edge link. A `prio` qdisc sorts packets by
  port into one band per impairment, and a `netem` qdisc hangs off each band while it is on. `traffic: sip` is UDP
  and TCP to or from the edge's SIP port, `rtp` is the runner's RTP ports (it keeps its media to 20480-24575 so
  one u32 mask matches them), `all` is both; DNS, the mock's API and the Kubernetes API are never touched.
  `from-edge` needs what arrives to be delayed too, and tc only shapes what leaves an interface: matching arrivals
  are redirected out of a veth pair (`sbnetem0`/`sbnetem1`), then marked and sent back in through the interface
  they arrived on, where marked packets skip the redirect. (The ifb device does this usually; the Docker Desktop
  kernel, and so kind's, has none. They go back in through that interface, not the address-less peer, because
  reverse-path filtering (`rp_filter` 1 or 2, as on Ubuntu hosts) would drop them there.) `burst` turns `loss` into Gilbert-Elliott
  loss with that mean run length. `at`/`for` turn an impairment on that long after the first call is answered, and
  off again. The runner removes everything when the scenario ends, and clears leftovers before it starts.
- **The runner's SIP layer** for `drop` and `match`: each call has its own UDP socket, and named messages are
  dropped (`drop: first INVITE`, `drop: every ACK`, `drop: first 200 to INVITE`) or held and lost
  (`match: ACK` with `delay` and `loss`) on their way in or out. Ordinals count per call. These need no
  privilege, but every request of the call, in-dialog ones included, must leave from that socket, and that needs
  the `sip-trace` capability, as `sip:` expectations do: the edge address must be a node's own. Behind a Service
  VIP (`kamailio-sip` on kind) the ACK and BYE go to the Kamailio pod's own address (its Record-Route), and from
  the INVITE's socket they collide in conntrack with the VIP's NAT entry and are dropped. So on kind
  `hack/kind.sh bench` makes the edge address the proxies' pool address, which the active Kamailio holds, and the Job
  offers `sip-trace`. The Job file's own default, for a KamailioCluster without a pool, is `proxy-kamailio:5060`, the
  headless Service, which resolves to each ready Kamailio node's own address.

tc needs the `netem` capability and `NET_ADMIN`: compose's runner has `cap_add: [NET_ADMIN]`, and the Job in
`k8s/runner-job.yaml` adds it to the container (it changes the runner pod's network namespace only). The image
runs as a non-root user, so `sipbench` carries `cap_net_admin` as a permitted file capability and hands it to `tc`
and `ip` as an ambient one. Other links (`proxy-node`, `edge-backend`) are part of the vocabulary and need the
`netem:<link>` capability, which no runner offers yet: those scenarios skip. Adding one means running the same
`tc` plan in that pod's network namespace.

With an impairment comes a set of measurements per call, in the report and as expectations:

| Expectation | Checks |
|---|---|
| `minToneCoverage: 0.95` | each tone in `tonesHeard` detected in at least that share of its 20 ms frames |
| `rtpLossPct: {min, max}` | RTP loss the caller measured on what it received, in percent |
| `maxSetupMs: 1200` | INVITE to final response |
| `echoMs: {min, max}` | round trip of an `echo` route's audio |
| `durationMs: {min, max}` | answer to end |
| `sip: [{out: INVITE, min: 2}, {in: 200 INVITE, max: 3, deliveredWithinMs: 1500, oneToTag: true}]` | (needs `sip-trace`) copies of a message on the caller's socket, those the SIP layer dropped included: how many, when the first was seen (`firstMs`, from just before the INVITE), how soon after it one got through, all with one To tag |
| `backend.tonesNotHeard` | tones the backend must not have heard |

`repeat: {count: 50, everyMs: 500, setupP95Ms: 1700}` on a call places it that many times (ids `a-1`, `a-2`, ...),
each with the call's expectations, and checks the setup time p95 across them. Results carry `impairments`, and
each call `setupMs`, `durationMs`, `toneCoverage`, `echoMs`, `rtp` (packets, expected, lost) and, with `sip`
expectations or SIP-layer impairments, `sip`: every message on the caller's socket and what was done to it.

To run the netem scenarios in compose beside another checkout, give the stack its own project and image:
`SIPBENCH_IMAGE=sipbench:netem docker compose -p sipbench-netem run --rm --use-aliases sipbench run -run netem- scenarios`.

### Metrics: counters the edge should move

`metrics:` lists counters a scenario should raise, each a PromQL query giving one number and the least it must rise
by: `{query: 'sum(kamailio_rejected_requests_total{reason="uri_scheme"})', increase: 4}`. No result counts as 0.
The runner queries the Prometheus HTTP API named by `-prometheus` (`SIPBENCH_PROMETHEUS`; on kind the Prometheus
the Collector sends to, see [development](../docs/development.md#the-edge-on-kind)). Before the scenario it waits for each value to hold still for
12 s, so a count from the scenario before can't land in this one; after it, it waits up to a minute for the rise.
Without `-prometheus` the checks are reported as not checked and don't fail the scenario. Results carry `metrics`:
each query's value before and after.

## mockbackend

Routes live in `backends/mock.yaml` and are picked by the Request-URI user; unmatched users go to
`defaultRoute`, or get 404. Steps run in order:

| Step | Effect |
|---|---|
| `ring: {ms}` | 180, then wait; `ms: 0` rings until cancelled |
| `reject: {code, reason}` | final failure response; must be last |
| `earlyMedia: {hz, ms}` | 183 with SDP, playing a tone |
| `answer: {}` | 200 OK (after early media if any) |
| `tone: {hz, ms}` | play a tone |
| `speech: {ms, seed}` | talk: synthetic speech that voice detectors take for a person (Silero scores it 0.97 to 0.99), with no pauses of its own; it passes for no tone |
| `digits: {digits, gapMs}` | send RFC 2833 events; put a `wait` first to send them at an offset |
| `wait: {ms}` | pause; the line carries silence |
| `echo: {ms}` | play back what is received |
| `refer: {to, headers, replaces}` | REFER; a bare user goes to the far end's own address, which is the edge, `{{edge}}` in a URI is that address, and `{{target}}` (a call the runner places) the runner's transfer target. `headers` go on the REFER. `replaces: <call>` (a call the runner places) makes it an attended transfer to another of the scenario's calls |
| `hangup: {}` | BYE |

An answered call is held after its last step until the other end hangs up or `holdMs` passes. Throughout,
the mock records X- headers, the codec, digits and tones heard, who hung up, REFER outcomes, and the INFO requests
it receives (type and body; it answers them 200, or 481 outside a call), which `infos` checks. An INFO's `fields`
match the top-level members of its JSON body, compared as text.

HTTP API (default `:8080`):

| | |
|---|---|
| `GET /healthz` | 200 when serving |
| `GET /calls[?benchCall=id]` | call records, oldest first |
| `GET /bindings[?run=id]` | the registrars' current bindings, by user |
| `POST /runs/{run}/routes` | add or replace routes for one run's calls only (the runner does this per scenario) |
| `DELETE /runs/{run}` | forget one run's calls and routes (the runner does this when a scenario ends) |
| `POST /reset` | forget every call and run; return to the starting config |
| `GET /config`, `PUT /config` | read or replace the whole config (YAML or JSON) |
| `POST /routes` | add or replace routes for every run (YAML or JSON map of name to route) |

## The edge configuration (`freeswitch/conf`)

A minimal SBC, deliberately small enough to read in one sitting:

- **Profiles.** `trunks` on 5060 faces far ends (and is where a SIP proxy such as Kamailio dispatches on a
  cluster). `backend` on 5080 faces the backend. RFC 2833 on both (payload type 101). Codecs PCMU, PCMA and,
  last, G.722.
  `sip-options-respond-503-on-busy` makes OPTIONS answer 503 when the node is paused or full, so a dispatcher
  probe takes it out of rotation. On a cluster both run under names of the node's external address
  (`trunks-203-0-113-10`, [`bin/profile-name.sh`](freeswitch/conf/bin/profile-name.sh)), with the plain names as
  aliases, so `sofia recover` takes only that address's calls ([call tracking](../docs/call-tracking.md)).
- **Dialplan.** `trunks` context: bridge `sofia/backend/<user>@$${backend_host}`, carrying X- headers. A called
  number `lk<number>` is bridged as `<number>` to `$${livekit_host}` instead: LiveKit SIP, where an agent answers
  (the backend when `LIVEKIT_HOST` is unset).
  `inherit_codec` keeps the backend leg on the caller's codec.
- **Fallback.** When the bridge fails (the backend rejects, doesn't answer within `RING_TIMEOUT`, or can't be
  reached), the edge does not pass the failure back. It answers with `X-Fallback-Reason: <originate
  disposition>` (`USER_BUSY`, `CALL_REJECTED`, `NO_ANSWER`, ...), plays a tone and hangs up. A real deployment
  replaces the tone with a fallback number or announcement. Bench only: the user `unreachable` is routed to a
  TEST-NET address that never answers.
- **Transfers** ([docs](../docs/transfers.md)). A REFER, the backend's or a peer's, runs the `transfers` context
  (`force_transfer_context`) on the other leg. FreeSWITCH answers 202, holds the leg that asked, and bridges the other
  to the target through Kamailio (in compose, with none, to `$${transfer_host}`), or passes the REFER to a peer that
  takes them. NOTIFY 200 comes when the target answers; on a failure, NOTIFY with its status, and the two are bridged
  again.
- **Admission.** `max-sessions` in `switch.conf.xml` (1000), changed live with `fsctl max_sessions N`; past it,
  new INVITEs get 503. Each bridged call uses two sessions.
- **Calls from the backend** (`backend` context) go out through the Kamailio that dispatches to the fleet
  (`kamailio_address`, from the operator; with none, 503), with the backend's `X-Edge-*` headers removed; a failed
  call answers the backend with the peer's own status ([outbound calls](../docs/outbound.md)). The backend profile
  admits the fleet's backends only (`bin/kamailio-acl.sh backend`).
- **Inbound routes to a Peer**: a call Kamailio marks `X-Edge-To-Peer` is bridged back out through the Kamailio that
  sent it, to the called number at that Peer (`to-peer` in `trunks.xml`).
- **Barge-in detection** is the agent's (`livekit`, the default) or the edge's (`freeswitch`: echo cancellation and
  a voice detector on what the caller sends, another on what the backend sends, each detection sent to the backend
  as a SIP INFO by the exporter's relay; the backend leg sets `fs_send_unsupported_info` so FreeSWITCH sends them), set
  by `BARGE_IN_VAD` and overridden per call by the caller's `X-Barge-In-VAD` header; the backend leg is told the
  mode in `X-Barge-In-VAD`. The detector is `BARGE_IN_VAD_ENGINE`'s (`silero` or `webrtc`), or the caller's
  `X-Barge-In-VAD-Engine`; both are `mod_speech_detect`'s, which is loaded for it. See [barge-in](../docs/barge-in.md).
- **Variables** come from the environment at start through `X-PRE-PROCESS cmd="exec-set"` (`bin/env.sh`):
  `BACKEND_HOST`, `LIVEKIT_HOST`, `IVR_URL`, `TRANSFER_HOST`, `UNREACHABLE_HOST`, `RING_TIMEOUT`, `MEDIA_TIMEOUT_MS`,
  `MEDIA_HOLD_TIMEOUT_MS`, `CORE_DB_DSN`, `TRACK_CALLS`, `SIP_CAPTURE`, `CAPTURE_SERVER`, `FALLBACK_TONE_HZ`,
  `FALLBACK_TONE_MS`, `ESL_LISTEN_IP`, `ESL_PORT`, `ESL_PASSWORD`, `ESL_ACL`, `BARGE_IN_VAD`, `BARGE_IN_VAD_ENGINE`,
  `BARGE_IN_ECHO_CANCEL`, `ENABLE_CHAT` and `AUTH_MESSAGES` (`enable-chat` and `auth-messages` on both profiles, `false` and `true` by
  default; compose sets the opposite so a MESSAGE reaches the chat protocol selector, for `raw-message-api-proto`).
- **External address.** `ext-rtp-ip` on `trunks` comes from
  `/etc/freeswitch-operator/podinfo/external-address` (override the path with `FS_EXTERNAL_ADDRESS_FILE`), or this
  host's first IPv4 address when the file is absent (`bin/podinfo.sh`; dual-stack hosts may list IPv6 first). With a
  `bind-address` file (`FS_BIND_ADDRESS_FILE`) RTP binds that address (`rtp-ip`), on `backend` as on `trunks`: a call
  another node recovers binds both legs' RTP where they were, so both must be on the address that moves. `ext-sip-ip` is always
  `local_ip_v4`, where SIP listens and Kamailio reaches it. FreeSWITCH uses the `ext-` addresses only for peers outside the profile's
  `local-network-acl`, and every call on a cluster comes from Kamailio's private address, so `trunks` sets it to
  `nowhere`, an ACL that matches nothing (`acl.conf.xml`): every caller, sipbench inside the cluster too, is offered
  the external address. With the default (`localnet.auto`) an AWS pool's carriers were offered the private bind
  address, and their media never arrived.
- **Who may send SIP.** `trunks` takes requests only from the `kamailio` ACL (`acl.conf.xml`, written by
  `bin/kamailio-acl.sh`): on a cluster, the addresses Kamailio sends from, which the operator lists in
  `FS_KAMAILIO_SOURCES_FILE`, plus this node and loopback; in compose, the bench network. `backend` takes them
  only from the `backend` ACL, the fleet's `spec.backends` (in compose, the bench network), and from `fleet-nodes`, the
  fleet's own nodes, for attended transfers across nodes.
- **Event socket** on `ESL_PORT` (8021) with `ESL_PASSWORD` (`ClueCon` when unset, for compose only), taking
  connections only from loopback unless `ESL_ACL` names another list: compose sets `bench` (private ranges) for the
  runner's admission tests. On a cluster the operator sets the port and password from `spec.eventSocket`; also set
  `ESL_LISTEN_IP=127.0.0.1`, where `fs_cli` and the operator's scripts reach it.

### Image

The project's own FreeSWITCH 1.11.4 image ([`images/freeswitch`](../images/freeswitch/Dockerfile)), which compose
builds as `freeswitch:dev` on the published base (`ghcr.io/spiegela/freeswitch-base`). To try a change to the base
itself, build it first and name it: `docker build -t freeswitch-base:dev ../images/freeswitch-base`, then
`FREESWITCH_BASE=freeswitch-base:dev docker compose up -d --build` (or `make compose-bench FREESWITCH_BASE=build`
from the repository root, which does both). Compose runs the binary against `freeswitch/conf`.

Until 2026-11 the bench ran on drachtio's public build of 1.10.10 (`drachtio/drachtio-freeswitch-mrf:0.9.6`); its
results are in this file's history (see [Results](#results)).

## Conformance record

[`conformance/`](conformance/) records, case by case, what the edge should do according to published test plans
and standards (an i3 Forum interop plan, ETSI TS 102 027-2, RFC 4475) plus our own cases and impairment
profiles, and which scenario checks each one. A new scenario needs an entry there; `go test ./...` checks that.

## Known gaps

- **G.722** is untested end to end: the edge has it (`mod_spandsp`, offered after G.711), but the runner has no
  G.722 codec (diago has none; a pure-Go encoder would do), so `codec-g722` is still skipped.
- **Early media** has a mock step (`earlyMedia`), but the runner doesn't listen before answer, so no scenario
  asserts it yet.
- FreeSWITCH adds its own `X-FS-Support` header to legs it originates; a production edge may want to strip it.
- Calls over TLS can't be impaired by the SIP layer or have their SIP recorded (`sip:`): both work on a UDP socket.
- The runner's caller drops early media and can't send re-INVITEs (hold/unhold).
- `sipgo` logs a harmless `UDP ref went negative` warning when the OPTIONS client closes.
- Runners can share a mock backend, but in compose not a transfer target: FreeSWITCH sends transfers to one address
  (`TRANSFER_HOST`), so concurrent runners each need their own. Scenarios that
  change the edge itself (setup commands, fleet actions) disturb whatever else runs on it.
- **Impairments**: tc works on the runner's interface, so one runner runs one impairment scenario at a time (the
  runner runs scenarios one after another). Only the carrier-edge link is impaired; RFC 3550 jitter, MOS (the
  E-model), SSRC and timestamp continuity, and loss as the backend measures it aren't measured yet. SIP-layer
  rules apply to calls, not to `raw:` messages or the OPTIONS check, and can't be timed with `at`/`for`.

## Layout

```
cmd/sipbench        runner CLI: run, validate, report-card; blackout and send, which the runner starts in pods
cmd/mockbackend     mock backend
cmd/mockivr         stand-in IVR application (docs/ivr.md)
cmd/lkagent         stand-in LiveKit agent: sets up LiveKit SIP's trunk and rule, records its room
cmd/srtpcall        the far ends of hack/check-srtp-call.sh
internal/runner     places calls, answers transfers, checks expectations, reports (summary, JSON, JUnit)
internal/uas        answering side shared by the mock and transfer targets; call records
internal/script     steps and the media engine (tones, digits, echo; continuous 20 ms RTP)
internal/tone       tone generator and Goertzel detector
internal/speech     synthetic speech that voice detectors take for a person
internal/scenario   scenario files
internal/fleet      the FreeswitchCluster scenario actions act on (client-go)
internal/rawsip     hand-written SIP messages over UDP and TCP, and a lenient parser for what comes back
internal/netem      impairments: the scenario vocabulary, tc plans, and the SIP layer's drops and holds
internal/mock       mock config and HTTP API
internal/lkagent    the LiveKit agent's records and HTTP API
internal/esl        minimal FreeSWITCH event socket client
internal/reportcard the report card, from the runs' JSON reports and the conformance record
freeswitch/conf     the edge configuration (freeswitch/kustomization.yaml: the same as ConfigMaps)
backends/mock.yaml  the mock's starting routes
scenarios/          the scenarios
conformance/        the conformance record: cases per source and the scenarios that check them
k8s/                the bench on a cluster: mock backend, mock IVR application, transfer Service, runner Job
```
