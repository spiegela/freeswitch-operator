# Call detail records

**The [call tracer](call-tracing.md) writes one record per call** when it closes the call, at the point it finishes
the call's root span. The record comes from what the tracer already follows end to end: every hop, the legs a B2BUA
starts (joined by `X-CID`), failover between nodes, LiveKit's room. One call through the edge is one record, however
many legs and nodes it took, including a call Kamailio refused or failed over before any node answered.

FreeSWITCH's own `mod_json_cdr` / `mod_xml_cdr` would give a record per leg per node (two or more to merge for every
bridged call), nothing for calls Kamailio refused, and nothing for a call on a node that died, the case call recovery
exists for.

```json
{
  "version": 1,
  "trace_id": "cf9ae0b32b8f355521c9e4d6edda341c",
  "call_ids": ["carrier-call-1", "fs-leg-1"],
  "conversation_id": "conv-1",
  "caller": "+15550199",
  "callee": "+15550100",
  "peer": "carrier-a",
  "source": "198.51.100.7:5060",
  "kamailio_cluster": "proxy",
  "freeswitch_cluster": "edge",
  "node": "10.0.1.5:5062",
  "start": "2026-11-24T12:00:00Z",
  "answer": "2026-11-24T12:00:06.008Z",
  "end": "2026-11-24T12:01:00.004Z",
  "setup_ms": 6008,
  "talk_ms": 53996,
  "outcome": "answered",
  "hangup": "caller",
  "sip_status": 200,
  "q850_cause": 16,
  "failovers": 1,
  "legs": [{"call_id": "carrier-call-1", "sip_status": 200}, {"call_id": "fs-leg-1", "sip_status": 200}],
  "livekit_room": "call-room",
  "agent_join_ms": 5500,
  "complete": true,
  "closed": "ended"
}
```

## The record

[`cdr.schema.json`](cdr.schema.json) is the schema, version 1. New optional fields may be added to version 1; a field
removed or changing meaning makes version 2, and `version` says which a record follows.

- **`trace_id`** links the record to the call's trace (the MD5 of the Call-ID the call arrived with); **`call_ids`**
  are all its Call-IDs, the caller's first.
- **`caller`, `callee`:** From's and To's users, in E.164 when they are international numbers (`+` or `00`, visual
  separators dropped), as they came otherwise: a national number needs a country to become E.164, and the tracer
  doesn't guess one.
- **`peer`:** the peer tag Kamailio stamps (`X-Edge-Peer`, [peers](peers.md)), read from the INVITEs Kamailio sends
  on, never from the one the call arrived with, which a peer could forge. **`source`:** the address the call came
  from.
- **`kamailio_cluster`, `freeswitch_cluster`:** named by `-capture-clusters 1=KamailioCluster/proxy,2=FreeswitchCluster/edge`,
  each capture ID's cluster. **`node`:** the address of the node the edge sent the call to last, the one that
  answered if one did; **`failovers`**: the nodes tried before it.
- **`start`, `answer`, `end`:** the call's first message, the answer to the caller, and the hang-up's answer (or the
  caller's final response); **`setup_ms`** runs from the first message to the answer or the final refusal,
  **`talk_ms`** from the answer to the hang-up.
- **`outcome`:** `answered` (2xx), `busy` (486, 600), `no_answer` (408, 480, or no final response seen),
  `cancelled` (487), `failed` (another 5xx), `refused` (another 3xx-6xx). **`hangup`:** who ended an answered call,
  `caller` or `callee`; `caller` for a cancelled one. **`sip_status`:** the final response to the caller's INVITE
  (after a digest challenge, to its retry). **`q850_cause`:** the cause in a `Reason` header (RFC 3326): the
  hang-up's, the caller's final response's, or failing those any other the call carried.
- **`legs`:** each Call-ID and its INVITE's final status. The caller's leg may be a 200 for the edge's fallback
  while the backend's leg says 486 or 480: a backend can tell a decline from a ring-out from a dead trunk by its own
  leg, whatever its platform reported.
- **`transfers`:** the call's [transfers](transfers.md), in order; absent when it had none:

  ```json
  "transfers": [{"mode": "edge", "kind": "blind", "target": "+15550177", "peer": "carrier-b", "outcome": "busy",
    "sip_status": 486, "q850_cause": 17, "fallback": true, "call_id": "transfer-leg-1"}]
  ```

  `mode` is `edge` (a backend's REFER, placed at the edge), `pass` (passed to the Peer), `peer` (a Peer's REFER) or
  `replaces` (a Peer's INVITE with Replaces); `outcome` is one of the [outcomes](transfers.md#outcomes), absent when
  the tracer never saw the end; `fallback` says the caller went back to the one who asked. The call's own `outcome`
  doesn't change. The call goes on while its legs end and others take their place: `end` and `hangup` are those of
  the caller's leg, or of the leg that replaced it. The transfer leg joins the record by its `X-CID`, and by
  `Replaces` for an INVITE that has one. `peer`, and telling the edge's refusal (`unroutable`, `limited`) from a
  Peer's (`refused`), need Kamailio's capture.
- **`conversation_id`:** the backend's own id for the call, from the header `-cdr-conversation-header` names
  (`X-Conversation-ID`, say): the last value any message of the call carried, a request or a response. A backend
  that places calls puts it on its INVITE; one that answers them, on its 200.
- **`livekit_room`, `agent_join_ms`:** with LiveKit's webhooks on.
- **`complete`:** false when the tracer closed the call on a timeout (`-setup-timeout`, `-max-call-age`), an
  eviction (`-max-calls`) or its own shutdown, or never saw the caller's final response. **`closed`** says which.

A record is written once the call's trace closes: `-grace` (a minute by default) after the call ends.

## Sinks

Set any of them; each record goes to all. A sink that fails is retried twice (a second, then four), and the records
it still refuses are counted and logged, not kept.

- **PostgreSQL:** `$CDR_POSTGRES_DSN`, a [pgx connection string](https://pkg.go.dev/github.com/jackc/pgx/v5/pgconn#ParseConfig)
  (`postgres://cdr@postgres:5432/cdr?sslmode=require`; the password from `$PGPASSWORD`, from a Secret). The records
  go to a `cdr` table of their own, keyed by `trace_id`: written again, a record replaces its row, except that an
  incomplete record never replaces a complete one. Before its first write the tracer applies
  [`migrations/`](../internal/calltrace/migrations) and records each in `cdr_migrations`, under a lock;
  `-cdr-postgres-migrate=false` leaves that to you, for a user without DDL rights. Give it a database of its own, not
  FreeSWITCH's core db. The whole record is in `record` (jsonb); the columns beside it are the ones to filter on.

  ```sql
  SELECT record FROM cdr WHERE conversation_id = '2b9e4c71';   -- a backend's call, by its own id (indexed)
  SELECT outcome, count(*) FROM cdr WHERE start_time > now() - interval '1 hour' GROUP BY outcome;
  SELECT record->'legs' FROM cdr WHERE trace_id = md5('<Call-ID>');
  ```

- **Webhook:** `-cdr-webhook-url`, signed with `$CDR_WEBHOOK_SECRET` (required with it). Each record is POSTed alone
  as JSON with `X-CDR-Timestamp` (Unix seconds) and `X-CDR-Signature: v1=<hex HMAC-SHA256 of "<timestamp>.<body>"
  under the secret>`. Check the signature and refuse an old timestamp; any 2xx takes the record. A retry sends a
  record again, so keep one per `trace_id`.

  ```sh
  printf '%s.%s' "$timestamp" "$body" | openssl dgst -sha256 -hmac "$secret"
  ```

- **OTLP logs:** `-cdr-otlp-endpoint` (`http://collector:4318/v1/logs`). One log record per call: event name
  `call.cdr`, the record's JSON as its body, its trace ID, and `call.outcome`, `cdr.complete` and
  `cdr.conversation_id` as attributes, so an existing pipeline takes them without a database.

**Metrics:** `call_tracer_cdr_records_total` (records made), `call_tracer_cdr_incomplete_total`,
`call_tracer_cdr_written_total{sink}` and `call_tracer_cdr_sink_failures_total{sink}` (`sink="queue"`: dropped
because 10,000 were waiting).

```yaml
args:
  - -capture-names=1=kamailio,2=freeswitch
  - -capture-clusters=1=KamailioCluster/proxy,2=FreeswitchCluster/edge
  - -cdr-conversation-header=X-Conversation-ID
env:
  - {name: CDR_POSTGRES_DSN, value: "postgres://cdr@postgres:5432/cdr?sslmode=require"}
  - name: PGPASSWORD
    valueFrom: {secretKeyRef: {name: cdr-db, key: password}}
```

## Limits

**Good for operations and analytics, not for billing.** Capture is UDP and off the call path: a HEP copy lost on the
way, or a tracer restart mid-call, gives an incomplete record or none (a restart flushes the calls in progress as
incomplete; those that start before the tracer is back are never seen). Peer, clusters, node and failovers need
Kamailio's capture (`spec.capture`); with only the caller's hop captured they stay empty.

Billing-grade records would need HEP over TCP, the tracer's calls in progress surviving a restart, and reconciliation
against the carrier's own records. Those are follow-ups, not here.

## Checked

- `go test ./internal/calltrace` builds records of a call through Kamailio (with a failover), FreeSWITCH and LiveKit,
  of each way a call ends, and of a backend leg refused while the caller got the edge's fallback; it checks the
  record against `cdr.schema.json`, each mode of transfer and how it can end, and the webhook's signature, the OTLP log record and the writer's retries.
  With `CALL_TRACER_TEST_POSTGRES` set to a PostgreSQL, it migrates, upserts and looks a record up by conversation
  id there.
- `go test ./cmd/call-tracer` plays a call into a running tracer and takes its record from the signed webhook.
- sipbench looks each call's record up by its conversation id, on kind, in the edge's PostgreSQL:
  - `cdr-records` calls the mock straight, and the runner's call-tracer sidecar makes the records from the runner's
    own SIP: answered and hung up by either side, busy, rung out, cancelled, challenged then answered.
  - `cdr-refused-by-kamailio` and `cdr-failover` go through the edge, and the records come from the edge's own
    capture: kind runs a call tracer (`deploy/kind/call-tracer.yaml`) that Kamailio (`spec.capture`) and the
    FreeSWITCH fleet (`SIP_CAPTURE`) send their copies to, FreeSWITCH's legs to the backend included. A call
    Kamailio refuses has a record with the caller's leg alone; one sent to a dark node and failed over to the
    other after 5 s has one failover, a setup time past those 5 s, and the backend's leg answered.
