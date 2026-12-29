# Call tracking and failover

**Call tracking, recovery on start and failover work on any cluster today.** With call tracking on, each FreeSWITCH
node records every live call leg in a PostgreSQL that the whole fleet shares. With `spec.recovery`, a FreeSWITCH that
starts takes back the calls tracked under its address: after a crash, or in a pod the operator's
[failover](freeswitch-fleet.md#health-and-failover) started on a spare with the failed member's address. This page
covers setting tracking and recovery up, and how failover uses them.

## What it takes

- **An image with `mod_pgsql`.** The project's own, `ghcr.io/spiegela/freeswitch`
  ([`images/freeswitch`](../images/freeswitch/Dockerfile)), has it. Pin it by
  digest in `spec.image`, or build it yourself:

  ```sh
  docker build -t <registry>/freeswitch:<tag> images/freeswitch
  ```

- **A PostgreSQL that every edge node can reach.** It holds only live state: rows go when calls end. Each node keeps
  two connections open.
  - **kind and small clusters:** a small instance in the cluster. [`deploy/kind/postgres`](../deploy/kind/postgres/postgres.yaml)
    is a starting point. On a real cluster, set a storage class and size, and take the Secret from your secret store
    instead of the committed kind value.
  - **A managed service,** such as Aurora PostgreSQL, through its writer (cluster) endpoint.
- **[`deploy/postgres/freeswitch-core-db.sql`](../deploy/postgres/freeswitch-core-db.sql) run once in that
  database,** below.
- **Five settings in the FreeSWITCH configuration**, below.

## Prepare the database

**Run [`freeswitch-core-db.sql`](../deploy/postgres/freeswitch-core-db.sql) once, before or after FreeSWITCH first
starts**, as a user allowed to create event triggers (a superuser; on Aurora or RDS, the master user):

```sh
psql "host=<writer endpoint> dbname=freeswitch user=<master user> sslmode=require" -v ON_ERROR_STOP=1 \
  -f deploy/postgres/freeswitch-core-db.sql
```

FreeSWITCH creates its tables with length limits (`varchar(1024)` for a caller's name) that SQLite never enforces
and PostgreSQL does. One call over a limit loses other calls' writes: FreeSWITCH writes the core db in batches of
one transaction each, a refused statement ends its batch, and the batch's COMMIT rolls back everything before it,
never retried. That takes the call tracking failover needs, and the deletes of ended calls, leaving `channels` rows
for calls long gone. The script turns every length-limited column into `text`, now and, through an event trigger,
whenever FreeSWITCH creates or alters a table later (a first start, an upgrade). FreeSWITCH keeps the tables it
finds, so the change lasts. Use a database FreeSWITCH alone uses: the script changes every table in it.

Without the right to create event triggers, leave the trigger out and run `SELECT freeswitch_unbound_columns()`
after FreeSWITCH first starts and after each upgrade. `hack/kind.sh deploy` runs the script on kind, and
`hack/kind.sh bench` fails if PostgreSQL refused any statement during the run (sipbench's `raw-large-messages`
sends a caller name over the limit).

## Configure FreeSWITCH

sipbench's configuration ([`sipbench/freeswitch/conf`](../sipbench/freeswitch/conf/)) already has all five. Each one is
read from the environment, so the same ConfigMaps serve compose (tracking off) and a cluster (tracking on).

1. **Load `mod_pgsql` before the core db opens.** Use [`pre_load_modules.conf.xml`](../sipbench/freeswitch/conf/autoload_configs/pre_load_modules.conf.xml),
   not `modules.conf.xml`, which loads too late:

   ```xml
   <configuration name="pre_load_modules.conf">
     <modules><load module="mod_pgsql"/></modules>
   </configuration>
   ```

2. **Point the core db at PostgreSQL** in [`switch.conf.xml`](../sipbench/freeswitch/conf/autoload_configs/switch.conf.xml).
   An empty value leaves it in SQLite:

   ```xml
   <param name="core-db-dsn" value="$${core_db_dsn}"/>
   ```

3. **Turn on `track-calls` on every SIP profile a call crosses.** Here that's `trunks` and `backend`. A bridged call
   can only be recovered with both legs, so tracking one profile isn't enough:

   ```xml
   <param name="track-calls" value="$${track_calls}"/>
   ```

4. **Read both values from the environment** in [`vars.xml`](../sipbench/freeswitch/conf/vars.xml)
   ([`bin/env.sh`](../sipbench/freeswitch/conf/bin/env.sh) prints a variable, or a default when it's unset):

   ```xml
   <X-PRE-PROCESS cmd="exec-set" data="core_db_dsn=/bin/sh /usr/local/freeswitch/conf/bin/env.sh CORE_DB_DSN"/>
   <X-PRE-PROCESS cmd="exec-set" data="track_calls=/bin/sh /usr/local/freeswitch/conf/bin/env.sh TRACK_CALLS false"/>
   ```

5. **Name each SIP profile for the node's address, and keep its plain name as an alias.** Each tracked leg's row
   names its profile, and `sofia recover` takes over every row another FreeSWITCH wrote under the name of a profile
   it runs, whichever node wrote it. With the same `trunks` and `backend` on every node, recovering on one node takes
   every other node's calls too, and breaks them: on kind, a restarted node recovered six legs (its own call's two,
   and four from two live nodes, whose calls then dropped). Named for the address, a node's profiles match only rows
   written under that address: its own from before a restart, or a lost node's once failover moves the address to
   it. [`bin/profile-name.sh`](../sipbench/freeswitch/conf/bin/profile-name.sh) prints the name from the pod's
   external address (`trunks-203-0-113-10`), or the plain name where the pod has none, and
   [`vars.xml`](../sipbench/freeswitch/conf/vars.xml) reads it at start:

   ```xml
   <X-PRE-PROCESS cmd="exec-set" data="trunks_profile=/bin/sh /usr/local/freeswitch/conf/bin/profile-name.sh trunks"/>
   ```

   ```xml
   <profile name="$${trunks_profile}">
     <aliases>
       <alias name="trunks"/>
     </aliases>
   ```

   The alias keeps dial strings (`sofia/trunks/…`) and commands (`sofia status profile trunks`) as they were. The
   exporter reports a profile named `<alias>-<anything>` under its alias, so the `profile` label on the
   `freeswitch_sofia_*` series stays `trunks` and `backend` ([metrics](metrics.md)). Both profiles need it: a call
   is recovered only with both legs. It needs an address per node, known when FreeSWITCH starts, since the name is
   fixed then: a fleet with `externalAddress.source: None` (every node plain `trunks`) still recovers everyone's
   calls, so don't run `sofia recover` there (`spec.recovery` refuses such a fleet). The address must be `required`
   (the default), on a pool or from the
   node (`NodeExternalIP`): the operator then holds FreeSWITCH back until it has the address (the `wait-for-address`
   init container), and FreeSWITCH never names its profiles plainly. With `required: false` a pod can start before
   its address and keep plain names until it restarts.

   A copy of this configuration (platform-gitops' voice edge keeps one) must ship `bin/profile-name.sh` with the rest
   of `conf/bin`: without it the profile names come out empty and FreeSWITCH never turns ready.

Only the core db moves. Each SIP profile's own tables, such as registrations it holds, stay in the pod's SQLite.
Recovery doesn't need them.

## Configure the `FreeswitchCluster`

Set the image and three variables in `spec.env`, as [`deploy/kind/freeswitchcluster.yaml`](../deploy/kind/freeswitchcluster.yaml)
does:

```yaml
spec:
  image: ghcr.io/spiegela/freeswitch@sha256:…  # images/freeswitch
  env:
    - name: CORE_DB_DSN                         # libpq keywords after pgsql://
      value: >-
        pgsql://host=postgres.telephony.svc.cluster.local dbname=freeswitch user=freeswitch
        connect_timeout=5 tcp_user_timeout=9000 target_session_attrs=read-write
    - name: PGPASSWORD                          # libpq reads it; keep it out of the DSN
      valueFrom: {secretKeyRef: {name: postgres, key: password}}
    - name: TRACK_CALLS
      value: "true"
```

For RDS or Aurora, use the writer (cluster) endpoint as `host` and add `sslmode=require`. Keep `connect_timeout`,
`tcp_user_timeout` and `target_session_attrs`: they carry FreeSWITCH through the database's failover
([below](#through-a-managed-postgresql-failover)).

**Turn on recovery on start** with `spec.recovery`, naming the image the drain's fence check comes from (the
operator's freeswitch-exporter image, pinned by digest; see the last item below):

```yaml
spec:
  recovery:
    fenceImage: ghcr.io/spiegela/freeswitch-exporter@sha256:...
```

Each time FreeSWITCH starts in a pod (a new pod, or the kubelet restarting a crashed one), the operator's postStart
hook waits for every SIP profile in FreeSWITCH's `sofia.conf` to run, then runs `sofia recover`, which takes over
every call leg tracked under the name of a profile it runs and re-invites both far ends. The kubelet runs no probe
until the hook returns, so the pod turns ready, and Kamailio sends it new calls, only once the old ones are back.
The hook:

- **Recovers only under names made for the pod's address.** Every profile must be named `<name>-<address>` (step 5
  above). One that isn't would take other nodes' live calls, so the hook recovers nothing and says which profile
  stopped it. The API refuses `recovery` on a fleet whose address isn't required (`source: None`, or `required:
  false`).
- **Waits for every profile.** A bridged call is recovered only with both legs, and FreeSWITCH starts its profiles
  one by one. When one isn't running within 120 s (as long as the startup probe gives FreeSWITCH) the hook recovers
  nothing: the calls drop, as they would without it.
- **Never fails.** A failed postStart hook kills the container, and FreeSWITCH restarting wouldn't recover the calls
  either.
- **Says what it did** in the container's log (`freeswitch-operator: recovery: Recovered 4 call(s)`) and in
  `/run/freeswitch-operator/recovered`, on a volume the exporter shares: with `spec.metrics`, the
  `freeswitch_recovery_*` series report it ([metrics](metrics.md)), and `FreeswitchRecoverySkipped` fires when a
  start recovered nothing because something was wrong. sipbench reads the file too.
- **Lets a failed-over pod go without hanging up.** A member failed over for its lost node is deleted at once. If
  the node comes back, its kubelet finds the pod gone and stops it, giving the drain (the preStop hook) one second,
  and FreeSWITCH stopping cleanly would hang up, with a BYE, every call its replacement had recovered on the spare.
  So the drain first asks the API server whether it still takes the pod's own service account token, which is bound
  to the pod: it refuses it once the pod is gone, and takes it while a graceful delete runs. Refused, the drain stops
  FreeSWITCH at once without hanging up (`fsctl crash`). Anything else (the token taken, no answer within 600 ms)
  drains as usual. The check is `freeswitch-fence`, from `fenceImage`, which an init container copies onto the
  pod's run volume. It reads a token of its own from a projected volume, with the cluster's CA, so it needs no RBAC
  and works whether or not the service account mounts its token. The API server keeps a token it accepted as good
  for about ten seconds, but the pod uses this one for nothing else, so the drain's look is never answered from
  that. sipbench's `node-blip-mid-call` checks it. A force delete by hand (`kubectl delete pod --force
  --grace-period=0`) refuses the token the same way, so it too leaves the pod's calls up for its replacement to
  recover instead of hanging them up: a call the replacement can't recover stays up at the far end until its own
  timeout.

Turning it on, or off, changes the pod template, so it rolls the fleet one drained node at a time.

Things to know:

- **Keep the password out of the DSN.** FreeSWITCH logs the DSN when a connection fails. In `PGPASSWORD` it never
  reaches the logs.
- **FreeSWITCH reads the password only when it starts.** A rotated Secret reaches a node only when its pod restarts,
  so don't let a secret store rotate it on its own schedule. One way is to generate it once (an External Secrets
  password generator with `refreshPolicy: CreatedOnce`).
- **Bring the database up first.** With a DSN set, FreeSWITCH won't start until the database answers. A node that
  can't reach it never becomes ready, so a roll stops there.
- **Once running, a database restart is harmless.** FreeSWITCH logs the lost connection, keeps its calls and
  reconnects by itself. This was checked on kind by restarting PostgreSQL under a live edge. A managed database's
  failover is too, with the DSN above: [through a managed PostgreSQL failover](#through-a-managed-postgresql-failover).
- **The edge runs on the host network.** The operator sets `ClusterFirstWithHostNet`, so Service names resolve. But
  the database sees connections coming from the nodes' own addresses, not pod addresses. A NetworkPolicy or
  security group in front of it must allow the edge nodes' addresses.
- **Set a DSN only on an image that has `mod_pgsql`.** On another image the module fails to load, and FreeSWITCH
  only logs that. After changing images, check the edge's log for a `mod_pgsql` load error.

## Check it

While a call is up, each of its legs is a row in the `recovery` table under its node's name. The rows go when the
call ends:

```sh
kubectl -n telephony exec postgres-0 -- psql -U freeswitch -d freeswitch \
  -c 'select hostname, profile_name, uuid from recovery'
```

The core db's tables (`channels`, `calls`, `registrations`, `recovery`, ...) are listed by `\dt` in the same database.
None should have a length limit left:

```sh
kubectl -n telephony exec postgres-0 -- psql -U freeswitch -d freeswitch -c "select table_name, column_name \
  from information_schema.columns where table_schema = current_schema() and character_maximum_length is not null"
```

PostgreSQL's log should show no refused statements beyond the `create index` ones FreeSWITCH repeats at every start
(`relation ... already exists`, harmless: they run on their own, not in a batch).

## Through a managed PostgreSQL failover

**Calls ride through the database's failover, and so does their tracking, with three settings in the DSN.** A
managed PostgreSQL with a standby (RDS Multi-AZ, Aurora) fails over by promoting the standby and moving its endpoint's
name to it. FreeSWITCH's connections to the old writer break: closed, when the old writer shuts down, or left hanging,
when its host is simply gone and nothing answers or resets them.

```text
pgsql://host=<writer endpoint> dbname=freeswitch user=freeswitch sslmode=require connect_timeout=5 tcp_user_timeout=9000 target_session_attrs=read-write
```

- **`tcp_user_timeout=9000`** has the kernel drop a connection whose data has gone unacknowledged for 9 s. Without
  it, a connection to a writer that vanished hangs FreeSWITCH's core db writes for about 15 minutes. Keep it under
  10 s, mod_pgsql's own wait for a result: past that wait it still waits for the connection, so a longer value only
  holds the writes longer.
- **`target_session_attrs=read-write`** has libpq refuse a server that isn't the writer: the endpoint answered by the
  standby before it is promoted, or by an old writer back as a reader. FreeSWITCH connected to one loses the writes
  it refuses.
- **`connect_timeout=5`** bounds each attempt to connect to an address nothing answers (by default libpq waits as
  long as the kernel retries).

Keepalives (`keepalives_idle` and the rest) don't help here: they probe only an idle connection, and the connection
that hangs is the one with a write waiting on it.

**What was checked:** [`sipbench/hack/pg-failover.sh`](../sipbench/hack/pg-failover.sh) runs the compose bench with
a primary that streams synchronously to a hot standby, as RDS Multi-AZ does, both reached through one name
([`compose.pg-failover.yaml`](../sipbench/compose.pg-failover.yaml)). With four calls up, it fails the primary,
either stopped or black-holed (everything it sends dropped), and 10 s later promotes the standby and moves the name to
it. Calls are set up and hung up throughout. Then it compares the `recovery` table on the new writer with the calls
up, crashes FreeSWITCH, and recovers on start from the new writer. FreeSWITCH 1.11.4 (libpq 15):

| Old writer | DSN | Live calls | Tracking writes | All of FreeSWITCH on the new writer | Recovery after |
| --- | --- | --- | --- | --- | --- |
| stopped | `connect_timeout=5` | no gap | held, none lost | 1 s after the name moved | 12 legs of 12 |
| stopped | the one above | no gap | held, none lost | 1 s | 12 of 12 |
| black-holed | `connect_timeout=5` | no gap | held 15.5 minutes | 928 s | not tried: 6 legs missing, 2 rows of ended calls |
| black-holed | `connect_timeout=5` and keepalives | no gap | held | not within 60 s | not tried: the same |
| black-holed | `connect_timeout=5 tcp_user_timeout=9000` | no gap | held, none lost | 7 s | 12 of 12 |
| black-holed | the one above, with or without keepalives | no gap | held, none lost | 1 to 7 s | 12 of 12 |
| stopped, the name on the standby 10 s before it's promoted | `connect_timeout=5` | no gap | about 90 refused and lost | at the promotion | 12 of 12 |
| the same | the one above | no gap | held, none lost | at the promotion | 12 of 12 |

What that says:

- **Live calls never notice.** Media doesn't touch the database: the two calls up through the failover alone had no
  audio gap over 75 ms either way. New calls set up in 26 to 30 ms throughout, the same as before: FreeSWITCH queues
  its core db writes, and nothing on a call's path waits for them. (The recovered calls' gap, 2.1 to 2.4 s, is the
  crash and restart.)
- **A broken connection loses no writes.** FreeSWITCH writes the core db from one queue, a batch per transaction,
  through one connection. A batch whose `BEGIN` fails takes nothing off the queue, so writes wait for the connection
  and then go in order: the inserts of calls set up meanwhile, and the deletes of calls that ended. That is unlike a
  statement the database refuses, which loses its batch ([above](#prepare-the-database)).
- **mod_pgsql reconnects by itself and follows the name.** Each reconnect looks the host up again, so FreeSWITCH
  reaches the new writer without a restart, retrying every second until it can.
- **A writer that vanished holds the queue until the kernel gives up on the connection.** Without
  `tcp_user_timeout`, that is Linux's retransmission limit, 15.5 minutes (`tcp_retries2=15`). Meanwhile the
  `recovery` table on the new writer is behind: 70 s in, it lacked the six legs of the three calls set up since the
  failover and still had the two of a call that had ended. A node lost then wouldn't recover the first, and would
  re-invite the far ends of the second. Restarting FreeSWITCH meanwhile would lose every write still queued.
- **A read-only server refuses, and its batches are lost.** With the name on the standby before its promotion,
  FreeSWITCH connected to it and about 90 statements were refused in 10 s, each losing its batch: `channels` and
  `calls` rows. The `recovery` rows happened to come through in both runs, but nothing keeps them from a refused
  batch. With `target_session_attrs=read-write` FreeSWITCH doesn't connect until the promotion, and loses nothing.

**Every node turns unready while the endpoint's name points at a writer that vanished.** FreeSWITCH looks every
command's name up in the core db (its `aliases` table) before running it, and that lookup waits for a connection that
can't be made. `fs_cli -x status` took 5.1 s (`connect_timeout`) meanwhile, and 10 to 30 s when it met a pooled
connection that hung (mod_pgsql's 10 s, then its attempt to cancel the query). The operator's readiness check gives
`fs_cli` 1.2 s, so it failed from 1 to 3 s after the failure until the name moved: for about 10 s with the name moved
10 s later, 28 s with it moved 30 s later, whatever the DSN (libpq takes no `connect_timeout` under 2 s). Every node shares
the database, so every node drops out of Kamailio's dispatcher at once, and new calls find no node until the endpoint
moves. Calls already up are untouched. A writer that stops doesn't do this: connections to it fail at once. Not
fixed yet. Liveness (`spec.liveness`, 10 failures 30 s apart by default) is far from failing over a window this long.

`FreeswitchCoreDbBehind` ([metrics](metrics.md)) fires when the core db disagrees with the calls FreeSWITCH holds
(`freeswitch_channels`, read from the core db, against `freeswitch_sessions_active`) for 10 minutes, or doesn't answer
reads for 5: the hung queue above, or batches lost to refusals.

Still to check on a real RDS Multi-AZ (and Aurora):

- **What the old writer's address does while the endpoint moves**, refuse or say nothing, and for how long (RDS
  quotes 60 to 120 s for a Multi-AZ instance, 35 s for a Multi-AZ cluster, about 30 s for Aurora). Saying nothing
  for that long is that long with no node ready.
- **How long FreeSWITCH keeps resolving the endpoint to the old writer.** The edge resolves through CoreDNS
  (`ClusterFirstWithHostNet`), which caches an answer up to its TTL (5 s on RDS).
- **That the promoted standby has every write the old writer committed** (synchronous on Multi-AZ, shared storage on
  Aurora), which the compose check takes for granted by replicating synchronously.
- **Aurora's old writer coming back as a reader under the same endpoint**, which `target_session_attrs=read-write`
  should refuse.

## Failover: what tracking is for, and what's left

When a node is lost, the plan is:

1. **Fence it.** Its address is unbound before anything else happens, and can never come back to it. The operator
   labels and taints the node fenced, and a pool takes its addresses back only where the pool may fence: its fencing is
   `Authoritative`, or it sets `allowAdvisoryFencing` ([address pools](address-pools.md)).
2. **Move its addresses to a spare.** The operator deletes the pod, which comes back on the spare.
3. **Recover its calls on the spare.** FreeSWITCH rebuilds each tracked leg from its row. It sends each far end a
   re-INVITE built from the leg's saved dialog (Contact, Via, route), from the moved address, and bridges the legs
   again.

**Recovery takes one address's calls.** As FreeSWITCH has it (1.10.10 through 1.11.4), `sofia recover` takes over
every row another FreeSWITCH wrote (`runtime_uuid != own`) under the name of a profile it runs, and deletes them. It
never looks at which node wrote a row. With each profile named for its node's address (step 5 above), that is
exactly the calls of the address the recovering node holds. A node whose FreeSWITCH restarts in place (a crash, an
OOM kill) keeps its address, so `sofia recover` there takes back its own calls and nothing else. With
`spec.recovery`, that happens as FreeSWITCH starts again. sipbench's `crash-recovers-own-calls` checks it on kind: it
crashes FreeSWITCH under a call, and checks that the recovery on start took exactly that node's legs and that every
call on every node is still up with audio both ways. A call recovered in place is re-invited from the same node and
address, so its in-dialog SIP needs nothing new. Recovery skips a row whose profile the recovering node doesn't run:
on failover, the spare must come up holding the lost address.

**In-dialog SIP follows a recovered call to its new node.** The re-INVITEs recovery sends carry the recovering
node's Contact (its own address), so both far ends send their next requests there: the carrier's through Kamailio,
the backend's directly (a far end that keeps sending to the Contact of the dialog's first INVITE loses its BYE:
sipbench's runner had to put the refreshed Contact back before hanging up). Recovery binds each leg's RTP to the
address the leg had, so both legs' RTP must be on an address that moves with the pod: sipbench binds the backend's to
the pool's bind address as well as the carriers', and a leg bound to the node's own address fails on the new node
("Bind Error", then `INCOMPATIBLE_DESTINATION`). The bind address moves with the pod on MetalLB (it is the pool's
address itself) and on an AWS pool with `privateAddress: Secondary` when the new node's interface is in the same
subnet: the pool asks for the same secondary private address again ([address pools](address-pools.md)). Across
subnets (another availability zone), or with `privateAddress: Primary` (no bind address: RTP is on the node's own),
a call recovered on another node loses its media. FreeSWITCH's own requests follow the route it saved, through
Kamailio. Where Kamailio has a bind address, that route names Kamailio's pod rather than its node
([Kamailio](kamailio.md#routing)), so it still reaches Kamailio when Kamailio was replaced elsewhere. A FreeSWITCH
on a node new to the fleet sends from that node's address, which Kamailio's `trustedPeers` check would drop until
its dispatcher list names the node, which it does only once the pod is ready, after recovery. So while a pod starts
with `spec.recovery`, from the moment it is placed on a node, the operator admits its address to every Kamailio
sending to the fleet, over JSON-RPC: the pod's IP once the kubelet reports it, its node's internal address before
that. It publishes the addresses on the fleet's dispatcher list ConfigMap (`sip.instruments.com/starting-addresses`),
where each KamailioCluster dispatching to the fleet reads them. sipbench's
`moved-call-in-dialog` checks a move on kind: it cordons a call's node, deletes the pod, crashes FreeSWITCH under its
drain (a crash alone would only restart it in place, where it recovers its own calls), deletes the pod at once, and
checks the replacement, which comes up on the spare node with the moved pod's address, recovered the
calls on start. Then every
call's backend sends a REFER and every caller hangs up, and each of those requests must reach the node the call is
on now. A pod replaced onto a spare keeps its address only when the spare holds none of its own (the pool's rule);
one that kept an idle address from an earlier pod gives the moved pod that one, and its calls' rows stay put.

**A recovered call keeps its old Via, received and rport included.** For each outbound leg (the backend's, here)
FreeSWITCH saves the Via the far end sent back, with the `received` and `rport` the far end stamped on it
(`sip_recover_via`), and sends that Via again with the re-INVITE recovery sends. A far end that follows RFC 3581
answers to the address the request came from, at the stamped `rport`. That is the right port when nothing moved
FreeSWITCH's source port on the way out (a direct path, or one-to-one NAT such as an Elastic IP): FreeSWITCH
listens there again on the new node. But a NAT that changes ports (a NAT gateway) gives the new node a new mapping,
and the far end answers the re-INVITE at the old node's port. Nothing answers there, so the re-INVITE times out
after 32 s and FreeSWITCH hangs the call up (`RECOVERY_ON_TIMER_EXPIRE`). FreeSWITCH (1.10 to 1.11.4) has no switch
for this. Reach the backend without port translation if its calls are to survive a move. On kind, conntrack
changed FreeSWITCH's port the same way whenever the backend pod had just sent a request to that node, through kind's
masquerading. `hack/kind.sh deploy` turns off masquerading for pod traffic to the nodes, as an EKS VPC CNI pool has
it.

Not built yet:

- **A node dark past FreeSWITCH's media timeout can still hang up its calls when it comes back.** The old
  FreeSWITCH hangs up a call whose RTP has stopped for its media timeout, and sends the BYE again and again (for
  32 s, over UDP) until it gets an answer. A node that comes back within that window delivers the BYE, and the far
  end ends the call recovered on the spare. The drain's fence check can't help: the BYE was sent before the node
  came back. With a media timeout of 60 s, as on kind, that is a node dark for 60 to about 92 s.
- **Rows nobody recovers stay.** When a failed member's replacement doesn't come up with its address (a spare that
  holds an idle address of its own, or no spare at all), its rows stay in `recovery` until a FreeSWITCH holding that
  address starts with `spec.recovery`.

With failover and `spec.recovery`, a lost node's calls move: the operator fences the node and starts the member on
the spare, the pool gives it the member's address, and FreeSWITCH recovers the calls as it starts there, before its
pod turns ready.

**What a caller hears: silence, both ways, from the node's loss until the call is recovered.** Nothing on the lost
node sends RTP, and nothing else plays to the caller meanwhile, then the audio comes back mid-call with no new
ringing and no BYE. Each far end's own RTP timeout must outlast the gap, or it hangs up first. On kind, with the fast
detection settings ([how fast a lost node is failed over](freeswitch-fleet.md#how-fast-a-lost-node-is-failed-over)),
the gap ran 10 to 17 s over five runs of `node-lost-mid-call` and `node-blip-mid-call`:

| Phase | Time |
| --- | --- |
| Detection: the member Failed and the failover started, after the node went dark | 4 to 5 s (11 to 20 s with the default settings) |
| Fence, pod delete, replacement created and scheduled on the spare | under 1 s |
| The moved address bound on the spare | 1 to 3 s |
| FreeSWITCH started and running every SIP profile | 5 to 9 s |
| `sofia recover` re-invites both legs, and the audio is back | 0.1 to 0.2 s |

That is 6 to 12 s from the failover starting. With the default settings the gap was 26 to 31 s, and waiting for
Kubernetes to mark the node NotReady (47 s after it went dark) made it about 70 s. The floor, with the replacement
starting cold, is FreeSWITCH's start: a spare with FreeSWITCH already running, which would take the moved address
and recover at once, isn't built yet. sipbench's `node-lost-mid-call` and `node-blip-mid-call` report each phase
of every run (`phases`) and check the gap (`expect.audioBack`).

New calls go elsewhere meanwhile, within Kamailio's 5 s failover at first, then with no delay once the dispatcher's
probes have taken the node out.
sipbench's `node-lost-mid-call` checks it: it takes a call's node off the network for two minutes (tc drop filters
on the node's own interface), checks the rest of the fleet keeps taking calls, waits for the operator to fail the
member over to the spare, and checks the call is back there with audio both ways. `node-blip-mid-call` brings the
node back after 35 s, after the failover but before FreeSWITCH's media timeout, and checks the old pod stopped
without hanging up the call: it has audio both ways through to the runner's hangup, whose BYE reaches the backend
through the spare.

