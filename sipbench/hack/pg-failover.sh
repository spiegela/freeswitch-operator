#!/usr/bin/env bash
# Fails the edge's core db over under live calls, the way a managed PostgreSQL with a standby (RDS Multi-AZ, Aurora)
# does, and reports what call tracking made of it (docs/call-tracking.md). Runs compose.yaml with
# compose.pg-failover.yaml: a primary (pg1) streaming synchronously to a hot standby (pg2), FreeSWITCH reaching the
# writer through the name pgwriter.
#
#   hack/pg-failover.sh stop        # the old writer shuts down: FreeSWITCH's connections are closed
#   hack/pg-failover.sh blackhole   # the old writer vanishes: no reply, no reset, as when its host is lost
#   CORE_DB_DSN='pgsql://host=pgwriter dbname=freeswitch user=freeswitch connect_timeout=5' \
#     hack/pg-failover.sh blackhole # the DSN docs/call-tracking.md had before: writes hang for 15 minutes
#
# While the calls in hack/pg-failover/hold-calls.yaml are up, it fails pg1 (stop, or drop everything it sends),
# waits GAP seconds, promotes pg2 and moves pgwriter to it (STALE > 0 moves the name STALE seconds before promoting,
# as a stale DNS answer or an Aurora endpoint that flips first would). It then reports when FreeSWITCH's
# connections reached the new writer (counted from the later of the move and the promotion), when the operator's
# readiness check would have failed, compares the recovery table there with the calls up, crashes FreeSWITCH and
# recovers on start (RECOVER=0 skips it), and checks every call's audio (the runner's report). A summary, FreeSWITCH's
# log and its mod_pgsql lines, the readiness checks and the runner's JSON report land in OUT.
#
# Environment: CORE_DB_DSN (default: compose.pg-failover.yaml's), GAP (10), STALE (0), RECOVER (1),
# WAIT_RECONNECT (seconds to keep waiting for FreeSWITCH to reach the new writer after the calls end; 960),
# OUT (a new temporary directory), KEEP=1 to leave the stack up. COMPOSE_PROJECT_NAME (pgfo), FREESWITCH_IMAGE and
# SIPBENCH_IMAGE (sipbench:pgfo) as for compose.yaml; build the images first, or compose builds them.
set -euo pipefail

mode="${1:-}"
case "$mode" in stop|blackhole) ;; *) echo "usage: $0 stop|blackhole" >&2; exit 2 ;; esac
cd "$(dirname "$0")/.."

project="${COMPOSE_PROJECT_NAME:-pgfo}"
export SIPBENCH_IMAGE="${SIPBENCH_IMAGE:-sipbench:pgfo}"
gap="${GAP:-10}" stale="${STALE:-0}" recover="${RECOVER:-1}" wait_reconnect="${WAIT_RECONNECT:-960}"
out="${OUT:-$(mktemp -d)}"
mkdir -p "$out"
: >"$out/summary.txt"
compose=(docker compose -p "$project" -f compose.yaml -f compose.pg-failover.yaml)
fs="$project-freeswitch-1" pg1="$project-pg1-1" pg2="$project-pg2-1" net="${project}_default"
# The failover's timeline, against the moment the calls before it are up (t0).
failover_at=14 snapshot_at=70 crash_at=75

start=$(date +%s)
sleep_until() { local d=$(( $1 - $(date +%s) )); if [ "$d" -gt 0 ]; then sleep "$d"; fi; }
log() { printf '%s +%ss %s\n' "$(date +%T)" "$(( $(date +%s) - ${t0:-$start} ))" "$*" | tee -a "$out/summary.txt"; }
psql_on() { docker exec "$1" psql -U freeswitch -d freeswitch -qAtX -c "$2"; }
fs_cli() { docker exec "$fs" fs_cli -x "$1"; }
sessions() { fs_cli status | sed -n 's/^\([0-9]*\) session(s) - peak.*/\1/p'; }
ip_on() { docker inspect "$1" --format "{{with index .NetworkSettings.Networks \"$2\"}}{{.IPAddress}}{{end}}"; }
# FreeSWITCH's connections to a database server: the core db's handles, idle or busy.
fs_conns() { psql_on "$1" "select count(*) from pg_stat_activity where client_addr = '$fs_ip'" 2>/dev/null || echo 0; }

cleanup() {
  [ -n "${runner:-}" ] && kill "$runner" 2>/dev/null || true
  if [ "${KEEP:-0}" != 1 ]; then "${compose[@]}" --profile bench down -v --remove-orphans >/dev/null 2>&1 || true; fi
}
trap cleanup EXIT

log "mode=$mode gap=${gap}s stale=${stale}s dsn=${CORE_DB_DSN:-default} out=$out"
"${compose[@]}" --profile bench down -v --remove-orphans >/dev/null 2>&1 || true
"${compose[@]}" up -d --wait >/dev/null 2>&1
fs_ip=$(ip_on "$fs" "$net")

"${compose[@]}" run --rm --use-aliases -v "$PWD/hack/pg-failover:/bench/pgfo:ro" sipbench run -json - pgfo \
  >"$out/report.json" 2>"$out/runner.log" &
runner=$!

until [ "$(sessions)" -ge 8 ]; do sleep 0.2; done
t0=$(date +%s)
log "calls a, b, c and x up: $(sessions) sessions; FreeSWITCH has $(fs_conns "$pg1") connections to pg1"
before=$(fs_conns "$pg1")
sleep_until $(( t0 + failover_at ))

# The operator's readiness check, started each second until the snapshot whether or not the last has answered, as
# the kubelet's would be: `fs_cli -x status`, ready only if it answers within 1.2 s. Every fs_cli command looks its
# name up in the core db's aliases table first. Each line: when it started, how long it took (ms, up to 60 s), and
# whether it answered ready.
ms() { perl -MTime::HiRes=time -e 'printf "%d\n", time * 1000'; }
check() {
  local s r
  s=$(ms)
  if docker exec "$fs" fs_cli -T 300 -t 60000 -x status 2>/dev/null | grep -q "is ready"; then r=ready; else r=no; fi
  echo "$((s / 1000)) $(( $(ms) - s )) $r" >>"$out/ready.txt"
}
: >"$out/ready.txt"
( while [ "$(date +%s)" -lt $(( t0 + snapshot_at )) ]; do check & sleep 1; done; wait ) &

# The old writer fails.
old_ip=$(ip_on "$pg1" "$net")
if [ "$mode" = stop ]; then
  docker stop "$pg1" >/dev/null
else
  # Everything pg1 sends is dropped, on every interface: no answer and no reset, to FreeSWITCH or the standby.
  docker run --rm --net "container:$pg1" --cap-add NET_ADMIN --user root --entrypoint sh "$SIPBENCH_IMAGE" -c \
    'for dev in $(ip -o link show | sed "s/^[0-9]*: \([^:@]*\).*/\1/"); do
       [ "$dev" = lo ] || tc qdisc add dev "$dev" root netem loss 100%
     done'
fi
t_fail=$(date +%s)
log "pg1 failed ($mode)"

move_endpoint() {
  # pg1 leaves the network (it no longer answers there anyway); pg2 comes back at its own address with the name.
  local new_ip
  new_ip=$(ip_on "$pg2" "$net")
  docker network disconnect "$net" "$pg1"
  docker network disconnect "$net" "$pg2"
  docker network connect --alias pgwriter --alias pg2 --ip "$new_ip" "$net" "$pg2"
  log "pgwriter moved: $old_ip -> $new_ip (pg2)"
}
promote() { psql_on "$pg2" "select pg_promote()" >/dev/null; log "pg2 promoted"; }

sleep "$gap"
if [ "$stale" -gt 0 ]; then move_endpoint; sleep "$stale"; promote; else promote; move_endpoint; fi
t_moved=$(date +%s)

# FreeSWITCH reaching the new writer.
first="" all=""
while [ "$(date +%s)" -lt $(( t0 + snapshot_at )) ]; do
  n=$(fs_conns "$pg2")
  if [ -z "$first" ] && [ "$n" -gt 0 ]; then first=$(date +%s); log "first FreeSWITCH connection on pg2"; fi
  if [ -z "$all" ] && [ "$n" -ge "$before" ]; then all=$(date +%s); log "all $before FreeSWITCH connections on pg2"; fi
  sleep 1
done

# The recovery table on the new writer against the calls up (a to f: 12 legs). A row whose call is gone is a lost
# delete, a call without a row a lost insert.
snapshot() {
  local live rows stale_rows=0 uuid
  live=$(sessions)
  rows=$(psql_on "$pg2" "select uuid from recovery" || true)
  for uuid in $rows; do
    [ "$(fs_cli "uuid_exists $uuid")" = true ] || stale_rows=$((stale_rows + 1))
  done
  log "$1: $live sessions up, $(printf '%s\n' "$rows" | grep -c . || true) recovery rows on pg2, $stale_rows of them for calls gone;" \
    "missing rows: $(( live - $(printf '%s\n' "$rows" | grep -c . || true) + stale_rows ))"
}
snapshot "before the crash"
wait $! 2>/dev/null || true
log "readiness checks failed (over 1.2 s, or not ready): $(awk -v t="$t_fail" '$2 > 1200 || $3 != "ready" {n++; d = $1 - t; if (n == 1 || d < f) f = d; if (n == 1 || d > l) l = d} $2 > max {max = $2} END {printf "%d, started from %s s to %s s after the failure; slowest fs_cli %d ms", n, f, l, max}' "$out/ready.txt")"

if [ "$recover" = 1 ] && [ -n "$all" ]; then
  sleep_until $(( t0 + crash_at ))
  fs_cli "fsctl crash" >/dev/null 2>&1 || true
  docker wait "$fs" >/dev/null
  docker start "$fs" >/dev/null
  until [ "$(fs_cli 'sofia status' 2>/dev/null | grep -cE '(trunks|backend).*RUNNING')" -ge 2 ]; do sleep 0.2; done
  log "FreeSWITCH crashed and restarted; sofia recover: $(fs_cli 'sofia recover')"
elif [ "$recover" = 1 ]; then
  log "FreeSWITCH hasn't reached pg2 by the crash: recovery not tried"
fi

wait "$runner" || true
runner=""
log "calls ended; runner: $(tail -n 3 "$out/runner.log" | tr '\n' ' ')"
jq -r '.results[] | (.calls[] | "call \(.id): \(.status), setup \(.setupMs) ms, longest gap at the caller \(.audioGapsMs["1000"] // "-") ms," +
  " at the backend \(.backend[0].audioGapsMs["600"] // "-") ms"), (.failures // [] | .[])' "$out/report.json" | tee -a "$out/summary.txt" || true

# Every call has ended: rows left are deletes lost (or never written). Wait for FreeSWITCH to reach pg2 first.
while [ -z "$all" ] && [ "$(date +%s)" -lt $(( t_moved + wait_reconnect )) ]; do
  n=$(fs_conns "$pg2")
  if [ -z "$first" ] && [ "$n" -gt 0 ]; then first=$(date +%s); log "first FreeSWITCH connection on pg2"; fi
  if [ "$n" -ge "$before" ]; then all=$(date +%s); log "all $before FreeSWITCH connections on pg2"; fi
  sleep 5
done
sleep 5
log "after the calls: recovery rows left on pg2: $(psql_on "$pg2" 'select count(*) from recovery'), channels rows: $(psql_on "$pg2" 'select count(*) from channels')"

docker logs -t "$fs" >"$out/freeswitch.log" 2>&1
grep -iE 'pgsql|SQL ERR|database|PQ|reconnect' "$out/freeswitch.log" | grep -v 'Adding\|loading' >"$out/pgsql.log" || true
log "mod_pgsql: $(wc -l <"$out/pgsql.log" | tr -d ' ') log lines (pgsql.log)"
log "result: first connection to the new writer $( [ -n "$first" ] && echo "$((first - t_moved)) s" || echo never) after the move" \
  "($(( t_moved - t_fail )) s after the failure), all $before $( [ -n "$all" ] && echo "after $((all - t_moved)) s" || echo never)"
