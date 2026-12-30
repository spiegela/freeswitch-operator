# The FreeSWITCH fleet

A `FreeswitchCluster` runs one fleet of FreeSWITCH nodes: one pod per node on the host network, kept in Kamailio's
dispatcher list while it can take calls, drained before it goes away, and rolled one node at a time when anything
changes.

## The `FreeswitchCluster` resource

```yaml
apiVersion: sip.instruments.com/v1alpha1
kind: FreeswitchCluster
metadata:
  name: edge
  namespace: telephony
spec:
  replicas: 3                       # one pod per node; keep one spare for updates
  image: ghcr.io/spiegela/freeswitch@sha256:…   # any image with freeswitch and fs_cli; this one adds mod_pgsql
  nodeSelector:                     # pin to the edge node group
    node-role.example.com/sip-edge: "true"
  tolerations: []
  env: []                           # read by the configuration (vars.xml), e.g. call tracking's CORE_DB_DSN
  sip:
    port: 5060                      # the profile Kamailio dispatches to
  rtp:
    portRangeStart: 16384           # must match the node security group; with a pool's bind address both legs of a
    portRangeEnd: 32768             # call draw from that one address, so size it for twice the calls a node takes
  externalAddress:
    source: NodeExternalIP          # NodeExternalIP | AddressPool | None
    # addressPoolRef: {name: edge-media}   # with AddressPool: a SIPAddressPool (address-pools.md)
    required: true                  # the default: a pod isn't ready without its external address
  config:
    mountPath: /usr/local/freeswitch/conf   # point FreeSWITCH here with -conf
    configMapRefs:                  # each ConfigMap's keys become files in its directory; an edit rolls the fleet
      - {name: edge-freeswitch-conf, path: "."}
      - {name: edge-freeswitch-profiles, path: sip_profiles}
  drain:
    maxDrainSeconds: 7200           # upper bound on waiting for live calls to finish
  eventSocket:                      # required: how fs_cli and the exporter reach FreeSWITCH (below)
    port: 8021
    passwordSecretRef: {name: edge-event-socket, key: password}
  # liveness: {}                    # opt-in hang detection (below)
  # recovery:                       # opt-in: take back tracked calls when FreeSWITCH starts (call-tracking.md)
  #   fenceImage: ghcr.io/spiegela/freeswitch-exporter@sha256:...  # the drain's fence check
  dispatcher:
    setID: 1                        # Kamailio dispatcher set for this fleet
    configMapName: edge-dispatcher  # the operator writes dispatcher.list here
    transport: udp                  # udp | tcp, Kamailio to FreeSWITCH
    jsonrpcURL: ""                  # optional, for a Kamailio you run yourself (below)
    # numbers: {format: National, countryCode: "1"}   # how the fleet writes numbers, when not E.164
    # maxOutboundCalls: 100         # calls its backends may have out at once (outbound.md)
  # backends:                       # who may place calls through the fleet (outbound.md); unset, nobody
  #   serviceRefs: [{name: agents}]
  #   sources: ["10.20.0.0/16"]     # CIDRs or DNS names
  # transfers:                      # what a transfer leg carries, and how long it rings (transfers.md)
  #   headers: [X-Conversation-Id]
  #   ringSeconds: 30
  #   notifySeconds: 10
  #   hosts: []                     # further Refer-To hosts the edge takes as its own
  metrics:                          # optional: a Prometheus exporter beside FreeSWITCH in each pod (metrics.md)
    exporterImage: ghcr.io/spiegela/freeswitch-exporter@sha256:…
    port: 9282
  failover:                         # optional: health monitoring and failover to a spare node (below)
    mode: Detect                    # Detect (report only) | Automatic
    signalsRequired: 2              # independent signals that must fail together: 1 or 2
    failAfterSeconds: 5             # ...for this long before a member is Failed
    notReadySeconds: 20             # how long unready counts as a blip
    sipProbe: {periodSeconds: 2, timeoutSeconds: 2, failureThreshold: 3}
status:
  readyReplicas: 2
  updatedReplicas: 2
  members:                          # one entry per pod
    - pod: edge-0
      node: ip-10-0-1-23
      address: 10.0.1.23            # what Kamailio dispatches to (the node's private address)
      externalAddress: 203.0.113.10 # what peers see
      state: Active                 # Starting | Active | Draining
      health:                       # Healthy | Suspect | Failed, and the signals failing now
        state: Healthy
  lastFailover: {}                  # pod, node, trigger, reason, signalsSince, failedAt, startedAt, podDeletedAt,
                                    # completedAt, replacementNode
  currentRevision: edge-7c9d…
  updateRevision: edge-7c9d…
  backendSources: []                # the addresses spec.backends resolves to
  conditions: []                    # Ready, Available, Progressing, Degraded, MembersHealthy
```

[`config/samples`](../config/samples/) has a complete example, and [`deploy/kind/freeswitchcluster.yaml`](../deploy/kind/freeswitchcluster.yaml)
is the one the kind edge runs.

### The event socket

The event socket gives full control of FreeSWITCH. With host networking its `127.0.0.1` is the node's, shared by every
other host-network pod there (Kamailio, the address agent, a gateway), so binding to loopback doesn't protect it.
A password protects it, and the fleet won't be accepted without one.

- `spec.eventSocket.passwordSecretRef` names a key of a Secret in the fleet's namespace (on AWS, an `ExternalSecret`
  from Secrets Manager). Keep it to letters and digits: FreeSWITCH reads it into its XML config.
- The operator gives `ESL_PORT` and `ESL_PASSWORD` to the FreeSWITCH container and the exporter. The probe, drain
  and recovery scripts pass them to `fs_cli` (`-P`, `-p`), and the configuration has to listen with them. sipbench's
  does (`vars.xml`), and takes event socket connections from loopback only (`ESL_ACL`, `loopback.auto` unless set).
- A fleet stored before the password was required keeps working on FreeSWITCH's default until its next edit, which
  must add it.

### Only Kamailio reaches the SIP port

FreeSWITCH listens on the node's address, so anything in the VPC or the cluster could send it an INVITE and skip
Kamailio's checks: its peers, its refusals and its counters. The operator tells each pod where Kamailio sends
from, so the configuration can refuse everything else.

- **The list** is every InternalIP of each node that a `KamailioCluster` dispatching to the fleet may run on (its
  `nodeSelector`), not only where Kamailio runs now, so a standby's node is listed before it takes over. It's
  written on each pod (`sip.instruments.com/kamailio-sources`, one address per line, or `none`) and reaches the
  pod as `FS_KAMAILIO_SOURCES_FILE`. Labelling or replacing a proxy node changes it.
- **Readiness keeps FreeSWITCH on it.** A pod is unready until the list is there. When the list changes,
  readiness runs `reloadacl reloadxml` before the pod counts as ready again, so the change reaches running pods
  without a roll. FreeSWITCH runs the reload in the background and keeps how it went, so a reload slower than a
  probe lands over a few probes instead of being issued again by each. On kind, a node labelled for Kamailio is
  admitted 5 s later.
- **The configuration builds the ACL from it.** sipbench's does (`bin/kamailio-acl.sh` writes the `kamailio` list
  in `acl.conf.xml`, which its `trunks` profile applies): Kamailio's addresses, the node itself and loopback. A
  direct INVITE from anywhere else gets 403. In compose, with no list, it admits the bench network.
- **The ACL guards new calls.** FreeSWITCH applies `apply-inbound-acl` to INVITE and REGISTER, not to every
  method. A request outside a dialog finds no call to act on, and a MESSAGE is dropped with chat off. A request
  inside a call from somewhere else would need that call's Call-ID and tags.
- **The backend profile (5080) admits only the fleet's backends** (#51): `spec.backends` lists them (Services' ready
  endpoints with their nodes' addresses, and CIDRs or DNS names), and the operator writes the addresses on each pod
  (`sip.instruments.com/backend-sources`, `FS_BACKEND_SOURCES_FILE`, in `status.backendSources` too) for the `backend`
  ACL, reloaded the same way. Unset admits only loopback. The profile also admits the fleet's own nodes, for
  [attended transfers](transfers.md#attended-transfers-and-replaces) between them. The operator writes beside the list
  where the backends' calls go out, the signaling address of the KamailioCluster that dispatches to the fleet, or its
  active pod's own address behind an AWS `Secondary` pool (`sip.instruments.com/kamailio-address`). See
  [the 5080 ACL](outbound.md#the-5080-acl).
- **No NetworkPolicy.** FreeSWITCH runs on the host network, and most CNIs don't apply NetworkPolicy to host-network
  pods (Cilium's host firewall can, with a cluster-wide policy of its own). The ACL doesn't depend on the CNI.

## Pods, service and disruption budget

The operator renders a StatefulSet with:

- `hostNetwork: true` and `dnsPolicy: ClusterFirstWithHostNet`, so the pod uses the node's network but can still
  resolve cluster services.
- A required pod anti-affinity on the hostname, so there is never more than one FreeSWITCH per node (ports clash
  otherwise).
- `updateStrategy: OnDelete`, so the operator, not the StatefulSet controller, decides when a pod is replaced.
- `terminationGracePeriodSeconds` set from `drain.maxDrainSeconds`, so a draining pod isn't killed early.
- A `preStop` hook, a startup probe and a readiness probe from scripts the operator ships in a ConfigMap, so any
  image with `freeswitch` and `fs_cli` works:
  - **Startup** passes once FreeSWITCH is ready with a SIP profile running on `sip.port`, the port Kamailio sends
    to. (FreeSWITCH calls itself ready even with no profile loaded.) A pod that doesn't get there within two
    minutes is restarted. That costs nothing: it has never been ready, so it holds no calls.
  - **Readiness** adds "not draining" and, when required, "knows its external address". It keeps re-checking the
    profile, so a profile that stops later takes the node out of dispatch without touching its calls.
  - **Liveness is opt-in** (`spec.liveness`). A failure restarts the container and drops every call on the node,
    and `fs_cli` can be slow under load, so a false positive at peak would do more harm than the hang it guards
    against. A crash needs no probe: the process exits and the container restarts. With `liveness: {}` the probe
    fails only when FreeSWITCH doesn't answer `fs_cli status` at all (not ready, paused and draining all count as
    alive). It checks every 30 s with a 15 s timeout and restarts after 10 misses in a row, about five minutes of
    silence. `fs_cli` gives up two seconds before the probe does, so a slow answer is a counted miss, never a
    killed probe.
  - **Recovery on start is opt-in** (`spec.recovery`): a `postStart` hook that waits for FreeSWITCH's SIP profiles
    and runs `sofia recover`, so the pod turns ready only once the calls tracked under its address are back
    ([call tracking](call-tracking.md#configure-the-freeswitchcluster)).
- A `wait-for-address` init container when the fleet requires an external address, so FreeSWITCH doesn't start
  before it has one ([address pools](address-pools.md)).
- A downward-API volume of the pod's annotations, through which the operator hands the pod its external address
  ([address pools](address-pools.md)).

It also creates a headless Service selecting the pods (readiness decides membership) and a PodDisruptionBudget
with `maxUnavailable: 1`.

## Dispatcher membership

**The headless Service's EndpointSlices are the source of truth: a ready endpoint takes new calls.** The operator
watches them and:

1. Renders Kamailio's `dispatcher.list` (one line per ready node, set `dispatcher.setID`) into the ConfigMap named
   by `dispatcher.configMapName`. A `KamailioCluster` that dispatches to the fleet reads it and drives its own pods
   ([Kamailio](kamailio.md)); a Kamailio you run yourself mounts it.
2. For a Kamailio you run yourself, if `dispatcher.jsonrpcURL` is set, calls Kamailio's JSON-RPC:
   `dispatcher.set_state` to take a draining node out at once, then `dispatcher.reload` once the new list should be
   on disk (`dispatcher.reloadDelaySeconds`, a guess at the kubelet's sync time). After each reload it reads the
   list back (`dispatcher.list`) and reloads again every 10 s until Kamailio holds the one it wrote. Kamailio's
   reload makes every destination active again, so the operator sets the ones Kamailio held inactive before it
   (failed probes, or a drain) inactive again after; the probes bring each back once it answers. When the URL
   names a Service in the cluster, each call goes to every ready Kamailio pod behind it, not just the one the
   Service would pick, so every Kamailio hears of each change. A Kamailio that starts later reads the current list
   from disk.

Kamailio's own OPTIONS probing (`ds_ping_interval`) stays on as a backstop. FreeSWITCH answers new calls with `503`
while paused, so the dispatcher fails over on a `503` in the gap between "not ready" and "Kamailio knows".

## Drains and rolling updates

**One mechanism serves both: a pod is drained by deleting it, and its `preStop` hook does the waiting.**

- `preStop` marks the pod as draining (readiness fails at once, so it leaves dispatch), runs `fsctl pause inbound`,
  and waits until FreeSWITCH holds no sessions (its own count, from `status`) or `maxDrainSeconds` passes. Not
  `show calls count`: that reads the core db, where a database core db can keep rows for calls long gone (a
  statement PostgreSQL refuses rolls back the others batched with it; [call tracking](call-tracking.md#prepare-the-database)
  prepares the database so it refuses none). If FreeSWITCH is still starting, it
  first waits (up to 60 s) for it to be ready: FreeSWITCH loses a SIGTERM that arrives while it starts, and the pod
  would then sit `Terminating` for its whole grace period.
- **Rolling update:** when the pod template changes, the operator replaces one pod at a time, and only while every
  other pod is ready and none is terminating: delete, wait for the replacement to pass readiness, move on. A
  replacement that never gets its SIP profile up stops the roll there, with the rest of the fleet still serving.
- **Node drain, autoscaler consolidation or node expiry:** eviction respects the PodDisruptionBudget, and the same
  `preStop` drain runs under the same long grace period.
- **Keep a spare.** With one pod per node, an update without a spare runs a node short for its whole length.

## Health and failover

**The operator watches every member through three independent signals, and can fence a Failed member's node and
start its pod on a spare.** Every fleet gets the health report, with `spec.failover` or without; acting on it is
`spec.failover.mode`.

| Signal | Fails when | Observer |
| --- | --- | --- |
| `NodeLost` | the node's kubelet hasn't renewed its lease for a renew interval and a half (15 s by default), or the node's Ready condition isn't True, or the Node is gone | the kubelet's lease, and the control plane |
| `NotReady` | a pod that has been ready is unready for `notReadySeconds` (20) on a node that isn't lost: FreeSWITCH fails the kubelet's own checks, or keeps restarting | the kubelet |
| `SIPUnreachable` | `failureThreshold` (3) SIP OPTIONS in a row go unanswered, sent every `periodSeconds` (2) to the member's SIP port over the dispatcher transport | the operator |

- **Any SIP response counts as an answer.** A 403 from an ACL or a 503 while paused still shows a live SIP stack.
  The operator probes itself rather than reading Kamailio's dispatcher state, since a member that goes unready
  leaves the dispatcher list and Kamailio stops probing it. So the operator's pods must reach the edge nodes' SIP
  port, as Kamailio's do.
- **A lost node shows in its lease first.** Each kubelet renews its node's Lease (in `kube-node-lease`) every
  quarter of the lease's duration, 10 s of the default 40 s. The operator notes when it sees each renewal, by its own
  clock (a node's clock may be off), and counts the node lost once none has come for one and a half renew intervals:
  15 s by default. The node lifecycle controller waits its `node-monitor-grace-period` (40 to 50 s, and fixed on a
  managed control plane like EKS) before it marks the node NotReady, which counts too. A shorter kubelet
  `nodeLeaseDurationSeconds` on the edge nodes (on EKS, in the node group's kubelet configuration) shortens the
  lease's grace with it: 3.75 s for 10 s (see [how fast a lost node is failed over](#how-fast-a-lost-node-is-failed-over)).
  The operator needs `list` and `watch` on leases, and after a restart counts
  each lease as renewed when it first sees it.
- **Only a pod that has been ready counts as `NotReady`** (the operator marks it `sip.instruments.com/first-ready`),
  and readiness doesn't count while the node is lost (that would be the node's loss twice).
- **A signal failing for every member that has been ready, when two or more have, is the observer's problem**
  (the operator's network, the control plane), not every member's at once: it is listed but not counted, and
  `FreeswitchHealthSignalBlind` warns. A member that has never been ready (starting, or crash-looping on a bad
  configuration) is left out of that test, so it can't hide another member's real failure.

A member with no failing signal is `Healthy`; one with any is `Suspect`; one with `signalsRequired` (2) counted
signals failing together for `failAfterSeconds` (5) is `Failed`. With 2, a node whose kubelet is lost but whose
FreeSWITCH still answers SIP stays Suspect, as does a member Kamailio still reaches but the operator can't. Each
member's verdict and signals are in `status.members[].health`, the fleet's `MembersHealthy` condition sums them up,
transitions are events on the fleet, and [metrics and alerts](metrics.md) follow them.

**Failover.** `spec.failover.mode` is `Detect` (the default: report, and act only when asked) or `Automatic`. A
person can fail over any member in either mode by annotating its pod `sip.instruments.com/fail-over=true` (any
other value, `false` included, does nothing). In `Automatic`, the operator fails over a `Failed` member on its own,
with these limits:

- One member at a time: the next waits until the last failover's replacement is ready, however long that takes. A
  replacement that never becomes ready most likely has nowhere to run, and failing another member over would only
  fence another node. `FreeswitchFailoverStuck` fires after 5 minutes; add a spare, or fail a member over by hand.
- Never a pod that has never been ready: a configuration or image that never worked fails the same way on any node.
- Never a pod that is shutting down (a drain, a rolling update, a scale-down) unless its node is lost: it is going
  anyway, and its node is likely sound.
- The earliest Failed first.

A failover:

1. Fences the member's node: the label `sip.instruments.com/fenced=true`, which marks it fenced, the taint
   `sip.instruments.com/fenced:NoSchedule`, which keeps other workloads off it, and the annotation
   `sip.instruments.com/fenced-by` saying which member's failover, when, and why.
2. Deletes the pod at once (no grace period, no drain: its node can't end its calls anyway). Its endpoint goes, so the
   dispatcher list drops it and Kamailio takes it out of rotation at once, as for a drain. A member failed over by
   hand with `spec.recovery`, on a node whose kubelet is up, is the exception: see step 5.
3. The StatefulSet starts the pod again. Every fleet's pods have a node affinity rule against the label, so it
   lands on the spare whatever the fleet's `tolerations` (a toleration with no key and `operator: Exists` would
   tolerate the taint).
4. Every `SIPAddressPool` that may fence takes its addresses off the fenced node and treats the node as failed
   ([address pools](address-pools.md)). The replacement gets an address on the spare as any replaced pod does: the
   failed member's own, freed by the fence, unless the spare holds an idle address of its own.
5. With [recovery on start](call-tracking.md#configure-the-freeswitchcluster) (`spec.recovery`), FreeSWITCH takes
   the failed member's calls back as it starts on the spare, before its pod turns ready: they are tracked under the
   address it now holds. The operator lets the spare's address past Kamailio's trusted-peer check while the pod
   starts, so the recovered calls' re-INVITEs aren't dropped before the dispatcher list names the node. That moves
   the calls of a member whose FreeSWITCH died or was cut off. A member a person fails over, whose FreeSWITCH still
   runs, keeps its calls too: its pod is deleted gracefully, and its drain (the preStop hook), which reads the pod's
   `sip.instruments.com/fail-over` annotation from a downward-API file, stops FreeSWITCH at once without hanging them
   up. The operator fences and deletes 5 seconds after recording the failover: the kubelet stops refreshing that
   file once the pod is being deleted, so it needs the time to write the annotation first. A clean stop would hang them up, deleting what recovery reads; and the kubelet restarts nothing in a pod being
   deleted, so FreeSWITCH can't come back on the old node and take them there. A pod still there 30 seconds after
   that delete (a FreeSWITCH that doesn't answer) is deleted at once, and its calls are lost.
   `failover-by-hand-keeps-call` checks it on kind: there the replacement was ready on the spare about 16 s after
   the request, and the call was silent for about 13 s (measured before the 5 s wait was added). An automatic failover always deletes at once: its member's
   calls are lost already, or its kubelet can't run a drain. If its node comes back, the kubelet stops the old pod,
   giving its drain one second, and the drain, finding the API server refuses the pod's own token (the pod is
   gone), stops FreeSWITCH without hanging up the calls the spare recovered
   ([call tracking](call-tracking.md#configure-the-freeswitchcluster)).

`status.lastFailover` records the failover until the replacement is ready (or the fleet is scaled down past it). It
is written before the node is fenced, and only over the copy of the fleet the decision was made from (one written
since may hold a failover still under way), so a failover is never started twice. If fencing or deleting fails, or
the operator restarts part way through, the next reconcile finishes the recorded failover, whatever the pod's health
by then; while it keeps failing, the member's health says why and the rest of the status stays current. **The
operator never unfences:** once someone has found out what happened to the node and it is sound, removing the label
and the taint makes it a spare again (the label is what the operator reads):

```bash
kubectl taint node <node> sip.instruments.com/fenced- && kubectl label node <node> sip.instruments.com/fenced-
```

The operator needs `patch` on nodes for the label and the taint.

Fencing a node takes every pool address off it, whatever fleet uses it: a Kamailio pod on a fenced node loses its
address too, and the operator deletes that pod so it starts elsewhere ([Kamailio](kamailio.md#on-a-fenced-node)).

**A failed member's calls survive only with recovery on start**, call tracking in a shared PostgreSQL, and a spare
that comes up with the failed member's address; they are silent from the node's loss until the replacement has
recovered them ([10 to 17 s on kind](#how-fast-a-lost-node-is-failed-over)). Without those they are lost: FreeSWITCH
ends them at its media timeout, and nothing tells the backend. New calls go elsewhere meanwhile, within Kamailio's 5 s
failover at first. [Call tracking](call-tracking.md#failover-what-tracking-is-for-and-whats-left) has the details, and
when media survives a move.

### How fast a lost node is failed over

A member whose node goes dark is `Failed` once both signals count, plus `failAfterSeconds`:

- `NodeLost` counts one and a half renew intervals (3/8 of `nodeLeaseDurationSeconds`) after the lease's last
  renewal, which came up to one renew interval (a quarter) before the node went dark.
- `SIPUnreachable` counts once `failureThreshold` probes in a row go unanswered: about `failureThreshold - 1` probe
  periods plus a timeout after the node went dark, and up to a period more.

| Setting | Default | Fast (kind) |
| --- | --- | --- |
| kubelet `nodeLeaseDurationSeconds`, on the edge nodes | 40 (renewed every 10 s) | 10 (every 2.5 s) |
| `spec.failover.sipProbe` | period 2 s, timeout 2 s, threshold 3 | period 1 s, timeout 1 s, threshold 2 |
| `spec.failover.failAfterSeconds` | 5 | 2 |
| `NodeLost` counts, after the node goes dark | 5 to 15 s | 1.25 to 3.75 s |
| `SIPUnreachable` counts | 6 to 8 s | 2 to 3 s |
| The failover starts | 11 to 20 s | 4 to 6 s |

The fence and the delete then take under a second. The rest of a call's silence is the replacement starting on the
spare: 1 to 3 s for the moved address to be bound there (the address pool confirms a binding with its provider
1 s after making it) and 4 to 8 s for FreeSWITCH to start and run every SIP profile, after which `sofia recover`
brings the audio back within a fraction of a second. On kind (sipbench's `node-lost-mid-call` and
`node-blip-mid-call`) the audio came back 26 to 31 s after the node went dark with the default settings, and 10 to
17 s after with the fast ones (five runs), the failover starting 4 to 5 s after.

What the fast settings cost:

- **False failovers.** A member is failed over once its kubelet's lease and its SIP have both gone unanswered for
  the time in the table: a network partition between its node and the control plane and operator does it as surely
  as a dead node. With the fast settings a partition of about 4 to 6 s fails the node over: it is fenced (until
  someone unfences it), and its calls move to the spare with a gap of their own (recovered with `spec.recovery`, lost
  without it). A shorter blip does nothing, and `signalsRequired: 2` keeps either observer alone from failing a node
  over. Only one member fails over at a time, so a partition that cuts off several nodes moves one of them.
- **API server writes.** Each edge kubelet writes its Lease four times as often: every 2.5 s, which is small for an
  edge pool of tens of nodes. Leave the other node groups at the default.
- **Probe traffic and reach.** The operator sends each member an OPTIONS every second, and a 1 s timeout needs a
  round trip from the operator's pods to the edge's SIP port well under a second (it retransmits at 500 ms).
- The node lifecycle controller is unaffected: it still marks the node NotReady after its own
  `node-monitor-grace-period`.

On EKS, `nodeLeaseDurationSeconds` goes in the edge node group's kubelet configuration (on AL2023,
`spec.kubelet.config` of nodeadm's `NodeConfig`). On kind, [`deploy/kind`](../deploy/kind/) sets the fast settings.

## Configuration from ConfigMaps

The operator assembles FreeSWITCH's configuration directory from ConfigMaps (applied from git by Flux, say). Each
reference names a directory under `config.mountPath` (`.` for the top, `autoload_configs`, `sip_profiles`, ...).
The operator lays the ConfigMaps' keys out there as one read-only projected volume, so a whole tree like
FreeSWITCH's own fits.

- **An edit rolls the fleet; it never lands in a running pod.** Pods never mount the ConfigMaps themselves: the
  kubelet would push an edit into every running pod within a minute, ahead of any drain. Instead the operator
  copies each one into an immutable ConfigMap named by a hash of its contents (`<cluster>-config-<hash>`), and each
  revision of the pod template mounts its own copies. An edit makes a new template, which is rolled through one
  drained node at a time, while pods not yet replaced keep the files they started with. Copies that no template or
  pod uses any more are deleted.
- **A bad reference stops everything.** A missing or empty ConfigMap, or two claiming the same path, marks the fleet
  `Degraded`, leaves the running pods alone and pauses any roll in progress. An empty one is nearly always an
  accident, and rolling it out could remove a whole directory, such as every SIP profile. To ship an empty directory
  on purpose, drop the reference. A StatefulSet the API server refuses marks the fleet `Degraded` too, with the reason
  `StatefulSetRejected`.

sipbench's edge configuration ([`sipbench/freeswitch/conf`](../sipbench/freeswitch/conf/)) is the working example,
with [`sipbench/freeswitch/kustomization.yaml`](../sipbench/freeswitch/kustomization.yaml) turning it into
ConfigMaps.
