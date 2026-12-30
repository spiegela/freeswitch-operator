# Metrics and alerts

**Every component serves Prometheus metrics. An OpenTelemetry Collector scrapes them and sends them on over OTLP,
and alert rules shipped here watch them.** Nothing in the edge depends on them: they are for people and alerts.

## Kamailio

Each pod serves `/metrics` on `spec.metrics.port` (default 5071), on its own address only and without a token:
Kamailio's own statistics (`kamailio_tm_*`, `kamailio_sl_*`, `kamailio_core_*`, ...) and the edge's counters.

- `kamailio_rejected_requests_total{reason}`: refused before any node saw it. `display_name` (a From or To FreeSWITCH
  would discard), `sanity` (the sanity module's own `4xx`), `uri_scheme` (`416`), `method` (`405`: a method
  outside the `Allow` list, such as MESSAGE, SUBSCRIBE or REGISTER), `untrusted_source` (dropped unanswered: a source no
  Peer claims, once the fleet has one), `unmatched_peer` (`403`: from a source Peers share, matching none of their
  `spec.match` rules), `replaces` (an INVITE with `Replaces` for a call we don't have, `481`, or another Peer's,
  `403`), `transport` (`403`: a Peer on [TLS](tls-srtp.md) sent a request over plain SIP), `route` (a
  [SIPRoute](routes.md) rule's `Reject`, or `503` for a rule with no backend that resolves), `suspended` (`403`: the
  rule's kill switch), `srtp_required` (`488`: a Peer with `media.encryption: Required` offered no SRTP, or a call to
  one came from FreeSWITCH without keys), `srtp_suite` (`488`: SRTP keys with no suite the edge has).

  Calls out a node sends for a backend are refused with reasons of their own ([outbound calls](outbound.md)):
  `no_route` (`403`: no outbound rule matches), `caller_id` (`403`), `destination` (`403`: no Peer allows the number),
  `fleet_limit` (`503`: the fleet's `maxOutboundCalls`), `peer_limit` (`503`: every Peer left is at its `maxCalls`),
  `no_destination` (`503`: no Peer has a destination up, or no node is up for an [IVR application](ivr.md)).
- `kamailio_caller_id_total{route,outcome}`: outbound calls' caller IDs, by what the rule did: `kept`, `replaced` (by
  its default), `refused`, `transfer` (a transfer leg's caller, kept with a Diversion).
- `kamailio_outbound_route_calls{route}`, `kamailio_outbound_fleet_calls{fleet}` and
  `kamailio_outbound_peer_calls{peer}`: calls up or being set up now, by the rule, the fleet that placed them and the
  Peer they went to.
- `kamailio_media_calls_total{peer,media}`: calls answered, from a Peer or to one, by what the answer's SDP gave them:
  `srtp` or `rtp`. An `Optional` Peer falling back to plain RTP shows up here. An answer with no SDP in its `200` isn't
  counted.
- `kamailio_node_silent_timeouts_total`: a node didn't answer within 5 s.
- `kamailio_transfers_total{peer,mode,outcome}`: a backend's transfer placed at the edge (`mode="edge"`), counted
  once its [outcome](transfers.md#outcomes) is known. From the answer, with `peer` the Peer, or `application` for a
  transfer to an IVR application: `completed`,
  `busy`, `no_answer` (`480`, `408`, or FreeSWITCH's ring timeout, a CANCEL with Q.850 cause 19), `declined`,
  `failed` (`5xx`), `refused` (any other failure), `cancelled` (the caller hung up). Refused by the edge, with
  `peer="none"`: `unroutable` (no rule, `Reject`, suspended, caller ID), `limited` (the fleet's limit, a Peer's
  destinations or cap), `failed` (no Peer destination up). The other modes, with `peer` the Peer that took or sent
  the request:
  - `pass`, a REFER passed to the Peer: the outcome in its final `NOTIFY`, `rejected` (it refused the REFER) or
    `no_notify` (none came in the fleet's `notifySeconds`).
  - `peer`, the Peer's own REFER, placed as a call from it: as `edge`, with the sender as `peer` for `unroutable` too.
  - `replaces`, the Peer's INVITE with `Replaces`: `completed`, `unroutable` (no such call, or another Peer's) or the
    node's failure.

  Attended transfers by a backend aren't counted: they never pass Kamailio as a transfer. The
  [call record](cdr.md) has them.
- `kamailio_peer_destination_up{peer,uri}`: a [Peer's destination](peers.md#a-peers-destinations) is up (1) or
  down (0) by its probes. A series appears at a destination's first change (none while all is well since the pod
  started; one on TLS has its series from its first good answer) and stays after the destination is
  removed, until the pod restarts: compare with the operator's `_peer_destination`, not with absent series.
- `kamailio_silent_drops_total{cause}`: every node tried stayed silent and the caller got `408`.
  - `cause="request"`: a node answered something else meanwhile, so the nodes are up and discarded this request.
    It's a malformed request we don't refuse yet, or an attack.
  - `cause="nodes"`: no node answered anything; the fleet itself may be down.

Each refusal and silent drop is also logged with its source address and Call-ID; neither goes into a label.

## FreeSWITCH

With `spec.metrics` set on a `FreeswitchCluster`, each pod gets an exporter
([`cmd/freeswitch-exporter`](../cmd/freeswitch-exporter)). It reads FreeSWITCH over the event socket at each scrape
and serves `/metrics` on the pod's own address (default port 9282):

- `freeswitch_up`: the socket answered. Nothing else is reported when it doesn't, so a dead node never shows stale
  numbers.
- `freeswitch_ready`, `freeswitch_calls`, `freeswitch_channels`, `freeswitch_info{version}`,
  `freeswitch_uptime_seconds`.
- Sessions: active, peak, total, the limit and the rate limit.
- `freeswitch_inbound_paused`: 1 while the node drains.
- Per SIP profile: its state, and its calls and failed calls in each direction. The `profile` label is the
  profile's name, or for a profile named `<alias>-<anything>` with that alias, the alias: an edge's profiles run as
  `trunks-<address>` and `backend-<address>` ([call tracking](call-tracking.md)), and report as `trunks` and
  `backend` on every node.
- With [recovery on start](call-tracking.md#configure-the-freeswitchcluster) (`spec.recovery`), what the last start
  of FreeSWITCH recovered: `freeswitch_recovery_skipped` (1 when it recovered nothing because something was wrong),
  `freeswitch_recovery_recovered_legs` (two per call) and `freeswitch_recovery_timestamp_seconds`. Nothing until that
  start's recovery has finished.

The exporter runs as a native sidecar, so it keeps reporting while the node drains and stops only after FreeSWITCH
has. It is its own image, versioned apart from the operator: it is part of the pod template, so changing its image
rolls the fleet, which an operator upgrade alone never does. It reads the event socket's port and password from
`spec.eventSocket`, as the operator's scripts do ([the event socket](freeswitch-fleet.md#the-event-socket)). It also relays
[barge-in](barge-in.md) detections, and counts them (`freeswitch_barge_in_relay_connected`,
`freeswitch_barge_in_detections_total{party,event,result}`).

## The call tracer

[Its own metrics](call-tracing.md) (`call_tracer_*`) are on its own `/metrics`; the [call records](cdr.md)' are there
too. No alert rule or dashboard here uses them.

## The operator

The operator serves controller-runtime's metrics (reconciles, work queues, the Go runtime) on its HTTPS metrics
endpoint (`:8443`, for callers allowed `GET /metrics`: bind the `metrics-reader` ClusterRole), plus its own. Each
names a fleet by `kind`, `namespace` and `name`:

- Fleet: `freeswitch_operator_fleet_members{state}` (Starting, Active, Draining), `_fleet_desired_replicas`,
  `_fleet_outdated_members` (above zero during a roll), `_fleet_condition{condition}`,
  `_fleet_pod_replacements_total`.
- Drains: `_fleet_drain_started_timestamp_seconds{pod}` and `_fleet_max_drain_seconds` (a drain's age against its
  limit), `_fleet_drain_duration_seconds` (how long each drain took).
- Health and failover ([failover](freeswitch-fleet.md#health-and-failover)): `_member_health{pod,state}`,
  `_member_signal{pod,signal,counted}`, `_member_failover_held{pod}` (Failed but not failed over),
  `_failovers_total{trigger,result}`, `_failover_in_progress`, `_sip_probes_total{result}`.
- Dispatcher: `_dispatcher_destinations{set}`, `_dispatcher_list_updates_total`, `_dispatcher_reloads_total{result}`,
  `_dispatcher_set_inactive_total{result}`, `_dispatcher_pending_reload` (a changed list not every Kamailio is
  confirmed to hold).
- Peers: `_peer_destination{peer,uri}`, 1 for each probed or unprobed destination of a Peer the fleet accepted: what
  `kamailio_peer_destination_up` should cover.
- TLS: `_certificate_expiry_timestamp_seconds`, when the certificate a KamailioCluster serves expires; its
  `CertificateReady` condition is in `_fleet_condition`.
- Address pools, named by `pool`: `freeswitch_operator_address_pool_addresses{state}`,
  `_address_pool_nodes_waiting`, `_address_pool_addresses_awaiting_agent` (bound addresses whose node's address agent
  hasn't reported the bind address), `_address_pool_provider_calls_total{call,result}`,
  `_address_pool_last_observed_timestamp_seconds`.

## Alert rules

The rules live in [`config/alerts/edge-alerts.yaml`](../config/alerts/edge-alerts.yaml), in Prometheus's rule-file
format, for Prometheus, Grafana Mimir or Amazon Managed Service for Prometheus. `make check-alerts` checks them and
runs their unit tests with promtool.

- **Critical:** silent drops with the whole fleet silent; every destination of a Peer down on a Kamailio pod;
  FreeSWITCH not answering; a fleet with no member taking calls; a member Failed but held back
  (mode `Detect`, or never ready); a failover whose replacement isn't ready in 5 minutes.
- **Warning:**
  - silent drops of single requests (malformed traffic or an attack), repeated silent node timeouts;
  - calls out refused at a fleet's or a Peer's limit for 5 minutes, over 20% of a Peer's transfers failing;
  - a Kamailio pod or a FreeSWITCH exporter not serving metrics;
  - a SIP profile down, sessions near the limit, a start of FreeSWITCH that skipped recovering its calls;
  - a fleet short of members with nothing draining, a roll stalled with nothing draining, a drain past 80% of its
    limit;
  - a dispatcher reload pending for 5 minutes, a dispatch set conflict;
  - a KamailioCluster with no certificate it can newly serve for 15 minutes, a served certificate within 21 days of
    expiry;
  - the operator gone;
  - a member Suspect for 2 minutes, a failover (find out about the node, then unfence it), a failover that couldn't
    fence or delete, a health signal failing for every member (failover can't use it);
  - a node using an address pool with none of its addresses, a pool address in `Conflict` or `Error`, a pool that
    hasn't read its provider for 15 minutes, a pool address waiting on its node's address agent.
- **Info:** more than one refused request a second for 10 minutes, a pool with no spare address.

## Dashboards

Three Grafana dashboards in [`config/grafana`](../config/grafana), for Kamailio, the FreeSWITCH fleet and the
operator: [dashboards](dashboards.md) has what each shows, with screenshots, and how to load them.

## Scraping

The scrape config in [`deploy/kind/monitoring`](../deploy/kind/monitoring/collector.yaml) is the reference: pods with
a port named `metrics` in each fleet, and the operator's metrics Service. The rules and dashboards expect `job` =
`kamailio`, `freeswitch` or `freeswitch-operator`, and `namespace`, `pod` and `fleet` labels. On kind the Collector sends to a Prometheus with its OTLP
receiver on, which loads the rules. In production, point its OTLP exporter at your backend.
