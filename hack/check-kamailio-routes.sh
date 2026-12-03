#!/usr/bin/env bash
# Functional check of SIPRoutes in Kamailio (make check-kamailio-routes): Kamailio in the pinned image, with the
# two-sets config make check-kamailio-cfg renders and the route and dialplan tables it writes for checkRoutes() (in
# internal/controller/kamailio_routes_test.go), the client's network as the Peer bench. Two "nodes" (busybox nc, one
# per dispatcher set: east 1 at .31, west 2 at .32) print what reaches them; the client sends INVITEs.
#   support   +15550101234 (prefix +1555010) reaches west, rewritten to 15550101234, with X-Edge-Assistant and
#             X-Edge-Route: older/support
#   peer      +15559999 from bench (prefix +1555, fromPeer) reaches east
#   by-name   SUPPORT (exact user) reaches east first, then west when east stays silent (failover in order)
#   barred    +19005551234 gets 403
#   ghost     +17775551234 (a backend not dispatched) gets 503
#   default   2000 matches nothing: spec.dispatch's first set (west), with no X-Edge-Route
#   reload    a new key (+1888 to east) in the route file and htable.reload: the next call follows it, with no restart
#   dump      dialplan.dump shows the rule as the operator reads it back (MATCHEXP, REPLEXP)
#   hack/check-kamailio-routes.sh <rendered config dir> <kamailio image>
set -euo pipefail
CFG_DIR="$1"
IMAGE="$2"
work=$(mktemp -d)
net=fso-routes-test
cleanup() {
  docker rm -f fso-kam fso-east fso-west >/dev/null 2>&1 || true
  docker network rm "$net" >/dev/null 2>&1 || true
  rm -rf "$work"
}
trap cleanup EXIT
cleanup
work=$(mktemp -d)
docker network create --subnet 172.30.0.0/24 "$net" >/dev/null
rpc_port=$(sed -n "s/^#!define RPC_PORT //p" "$CFG_DIR/two-sets.cfg")
rpc() {
  docker run --rm --network "$net" busybox:1.37 wget -q -O - --header 'Authorization: Bearer tok' \
    --post-data "{\"jsonrpc\":\"2.0\",\"method\":\"$1\",\"params\":${2:-[]},\"id\":1}" "http://172.30.0.10:$rpc_port/RPC"
}
cp -r "$CFG_DIR/tables-routes" "$work/t"
# The nodes, unprobed (flags 0), so a silent node stays in rotation.
printf '1 sip:172.30.0.31:5060 0 0\n2 sip:172.30.0.32:5060 0 0\n' >"$work/t/dispatcher.list"
for n in east:31 west:32; do
  docker run -d --rm --name "fso-${n%%:*}" --network "$net" --ip "172.30.0.${n##*:}" busybox:1.37 \
    sh -c 'while :; do nc -u -l -p 5060 -w 1; done' >/dev/null
done
docker run -d --rm --name fso-kam --network "$net" --ip 172.30.0.10 -e KAMAILIO_RPC_TOKEN=tok \
  -v "$CFG_DIR:/cfg:ro" -v "$work/t:/cfg/tables:ro" -v "$work/t:/etc/freeswitch-operator/dispatcher:ro" \
  "$IMAGE" -m 128 -M 16 -f /cfg/two-sets.cfg -A PUBLIC_ADDR=172.30.0.10 -A PRIVATE_ADDR=172.30.0.10 >/dev/null
sleep 3

invite() { # case user: prints the first final reply (not 100 Trying), or nothing
  local m
  m=$(printf 'INVITE sip:%s@172.30.0.10 SIP/2.0\r\nVia: SIP/2.0/UDP 172.30.0.20:5099;branch=z9hG4bK-routes-%s\r\nFrom: <sip:t@172.30.0.20>;tag=1\r\nTo: <sip:%s@172.30.0.10>\r\nCall-ID: routes-%s\r\nCSeq: 1 INVITE\r\nContact: <sip:t@172.30.0.20:5099>\r\nMax-Forwards: 70\r\nContent-Length: 0\r\n\r\n' \
    "$2" "$1" "$2" "$1")
  docker run --rm --network "$net" --ip 172.30.0.20 busybox:1.37 \
    sh -c "printf '$m' | nc -u -w 2 -p 5099 172.30.0.10 5060" 2>/dev/null | tr -d '\r' | grep '^SIP/2.0' | grep -v '^SIP/2.0 100' | head -1 || true
}
# The INVITE a node got for a case: its request line and headers (nc prints each datagram with no separator). awk
# reads to the end rather than exit at the match: an early exit breaks the pipe, which pipefail turns into an error.
got() { # node case
  docker logs "fso-$1" 2>&1 | tr -d '\r' | awk -v id="Call-ID: routes-$2" '
    done { next }
    /^INVITE / { if (hit) { print buf; done = 1; next } buf = $0; hit = 0; next }
    /^nc: / || /^$/ { next }
    { buf = buf "\n" $0; if ($0 == id) hit = 1 }
    END { if (hit && !done) print buf }'
}
rc=0
fail() { echo "  FAIL: $*"; rc=1; }
routed() { # case user node want-ruri-user [header...]; FAILOVER=1: the other node may get it next
  local c=$1 u=$2 node=$3 ruri=$4 msg other
  shift 4
  invite "$c" "$u" >/dev/null
  sleep 0.5
  msg=$(got "$node" "$c")
  other=$([[ $node == east ]] && echo west || echo east)
  echo "$c: $(head -1 <<<"$msg") at $node"
  [[ -n $msg ]] || { fail "$node got no INVITE"; return; }
  [[ -n ${FAILOVER:-} || -z $(got "$other" "$c") ]] || fail "$other got it too"
  [[ $(head -1 <<<"$msg") == "INVITE sip:$ruri@"* ]] || fail "Request-URI user isn't $ruri"
  for h in "$@"; do
    if [[ $h == !* ]]; then
      if grep -qi "^${h#!}" <<<"$msg"; then fail "has ${h#!}"; fi
    elif ! grep -qx "$h" <<<"$msg"; then
      fail "lacks '$h'"
    fi
  done
}
refused() { # case user want
  local r
  r=$(invite "$1" "$2")
  echo "$1: ${r:-<none>}"
  [[ $r == "SIP/2.0 $3"* ]] || fail "want $3"
}

routed support +15550101234 west 15550101234 "X-Edge-Assistant: support" "X-Edge-Route: older/support" "X-Edge-Peer: bench"
routed peer +15559999 east +15559999 "X-Edge-Route: newer/peer"
FAILOVER=1 routed by-name SUPPORT east SUPPORT "X-Edge-Route: older/by-name"
# east never answers, so once its timer runs out the same rule's next backend gets the call.
for _ in $(seq 20); do [[ -n $(got west by-name) ]] && break; sleep 1; done
msg=$(got west by-name)
echo "by-name failover: $(head -1 <<<"$msg") at west"
grep -qx "X-Edge-Route: older/by-name" <<<"$msg" || fail "west didn't get by-name after east stayed silent"
refused barred +19005551234 403
refused ghost +17775551234 503
routed default 2000 west 2000 "!X-Edge-Route"

# As the kubelet does: a new file in place of the old, with a new modification time (db_mode 1 re-reads on that).
sleep 1
{ cat "$work/t/route"; printf '99:in\\:\\:*\\:\\:p\\:\\:+1888:0:0:newer/peer:0\n'; } >"$work/route.new"
mv "$work/route.new" "$work/t/route"
r=$(rpc htable.reload '["route"]' | tr -d ' \n\t')
[[ $r != *error* ]] || fail "htable.reload: $r"
routed reload +18885550000 east +18885550000 "X-Edge-Route: newer/peer"

dpid=$(awk -F: 'NR > 1 { print $2; exit }' "$work/t/dialplan")
dump=$(rpc dialplan.dump "[$dpid]" | tr -d '\n')
echo "dump: $dump"
[[ $dump == *'"MATCHEXP"'*'\\+1(\\d{10})$'* && $dump == *'"REPLEXP"'*'1\\1'* ]] || fail "dialplan.dump doesn't show the rule"
[[ $(docker inspect -f '{{.RestartCount}} {{.State.Running}}' fso-kam) == "0 true" ]] || fail "Kamailio restarted"

[[ $rc == 0 ]] && echo "route check: ok" || { docker logs fso-kam 2>&1 | tail -30; echo "route check: FAILED"; }
exit $rc
