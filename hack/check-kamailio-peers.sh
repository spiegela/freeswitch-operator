#!/usr/bin/env bash
# Functional check of a Peer's destinations in Kamailio (make check-kamailio-peers): Kamailio in the pinned image,
# with the two-sets config make check-kamailio-cfg renders and the tables it writes for the Peer carrier-a
# (tables-destinations: set 100, four destinations, a and b probed, c and d not). The client at .20 is a FreeSWITCH
# node (set 1). Each destination that exists is a small Kamailio that answers OPTIONS 200, and an INVITE 480 with
# its own name as the reason, so the reply says which one took the call.
#   first      an INVITE to sip:+15550100@carrier-a reaches a, with a's address as its Request-URI host
#   failover   a stopped, the next INVITE waits out a's silence (DS_FR_TIMER) and reaches b
#   down       the probes take a out: peer_destination_up{peer="carrier-a",uri="sip:172.30.0.41:5060"} 0 and
#              dispatcher.list shows it inactive; the next INVITE reaches b at once
#   unprobed   b stopped too: the next INVITE reaches c, which is never probed (no OPTIONS in its log) and so is
#              never taken out
#   up         a back: the gauge returns to 1, and calls to a
#   not-node   a request from d's address (a destination, unprobed and absent) isn't one of our nodes: it is no
#              Peer's source, so it is dropped unanswered
#   hack/check-kamailio-peers.sh <rendered config dir> <kamailio image>
set -euo pipefail
CFG_DIR="$1"
IMAGE="$2"
net=fso-peers-test
cleanup() {
  docker rm -f fso-kam fso-dst-a fso-dst-b fso-dst-c >/dev/null 2>&1 || true
  docker network rm "$net" >/dev/null 2>&1 || true
  rm -rf "${work:-}"
}
trap cleanup EXIT
cleanup
work=$(mktemp -d)
docker network create --subnet 172.30.0.0/24 "$net" >/dev/null
rpc_port=$(sed -n "s/^#!define RPC_PORT //p" "$CFG_DIR/two-sets.cfg")
metrics_port=$(sed -n "s/^#!define METRICS_PORT //p" "$CFG_DIR/two-sets.cfg")
rpc() {
  docker run --rm --network "$net" busybox:1.37 wget -q -O - --header 'Authorization: Bearer tok' \
    --post-data "{\"jsonrpc\":\"2.0\",\"method\":\"$1\",\"params\":${2:-[]},\"id\":1}" "http://172.30.0.10:$rpc_port/RPC"
}
metric() { # uri: the gauge's line for that destination, or nothing
  docker run --rm --network "$net" busybox:1.37 wget -q -O - "http://172.30.0.10:$metrics_port/metrics" |
    grep "^kamailio_peer_destination_up{peer=\"carrier-a\", *uri=\"$1\"}" || true
}

cp -r "$CFG_DIR/tables-destinations" "$work/t"
# The FreeSWITCH node (set 1, unprobed) ahead of the operator's lines for the Peer.
{ printf '1 sip:172.30.0.20:5060 0 0\n'; cat "$work/t/dispatcher.list"; } >"$work/list" && mv "$work/list" "$work/t/dispatcher.list"
mkdir "$work/dst"
cat >"$work/dst/dst.cfg" <<'EOF'
#!KAMAILIO
debug=1
log_stderror=yes
children=1
listen=udp:0.0.0.0:5060
loadmodule "sl.so"
loadmodule "pv.so"
loadmodule "xlog.so"
request_route {
	xlog("L_ERR", "got $rm $ru\n");
	if ($rm == "INVITE") {
		sl_send_reply("480", "$env(DST)");
		exit;
	}
	sl_send_reply("200", "OK");
}
EOF
dst() { # name last-octet
  docker run -d --rm --name "fso-dst-$1" --network "$net" --ip "172.30.0.$2" -e "DST=$1" -v "$work/dst:/dst:ro" \
    "$IMAGE" -m 32 -M 8 -f /dst/dst.cfg >/dev/null
}
dst a 41
dst b 42
dst c 43
docker run -d --rm --name fso-kam --network "$net" --ip 172.30.0.10 -e KAMAILIO_RPC_TOKEN=tok \
  -v "$CFG_DIR:/cfg:ro" -v "$work/t:/cfg/tables:ro" -v "$work/t:/etc/freeswitch-operator/dispatcher:ro" \
  "$IMAGE" -m 128 -M 16 -f /cfg/two-sets.cfg -A PUBLIC_ADDR=172.30.0.10 -A PRIVATE_ADDR=172.30.0.10 >/dev/null
sleep 3

invite() { # case [from-octet]: prints the first final reply (not 100 Trying), or nothing
  local m
  m=$(printf 'INVITE sip:+15550100@carrier-a SIP/2.0\r\nVia: SIP/2.0/UDP 172.30.0.%s:5060;branch=z9hG4bK-peers-%s\r\nFrom: <sip:t@172.30.0.20>;tag=1\r\nTo: <sip:+15550100@carrier-a>\r\nX-Edge-Route: dests/to-a\r\nCall-ID: peers-%s\r\nCSeq: 1 INVITE\r\nContact: <sip:t@172.30.0.20:5060>\r\nMax-Forwards: 70\r\nContent-Length: 0\r\n\r\n' \
    "${2:-20}" "$1" "$1")
  docker run --rm --network "$net" --ip "172.30.0.${2:-20}" busybox:1.37 \
    sh -c "printf '$m' | nc -u -w 8 -p 5060 172.30.0.10 5060" 2>/dev/null | tr -d '\r' | grep '^SIP/2.0' | grep -v '^SIP/2.0 100' | head -1 || true
}
rc=0
fail() { echo "  FAIL: $*"; rc=1; }
reached() { # case want-destination
  local r
  r=$(invite "$1")
  echo "$1: ${r:-<none>}"
  [[ $r == "SIP/2.0 480 $2" ]] || fail "want 480 $2"
}
wait_metric() { # uri value
  for _ in $(seq 45); do
    # xhttp_prom writes the value as a float with a timestamp after it: "} 0.000000 1796322855131"
    [[ $(metric "$1" | sed 's/.*} //' | awk '{print $1 + 0}') == "$2" ]] && return 0
    sleep 1
  done
  fail "peer_destination_up for $1 never reached $2: '$(metric "$1")'"
}
options() { # destination: OPTIONS it has received
  docker logs "fso-dst-$1" 2>&1 | grep -c "got OPTIONS" || true
}

reached first a
docker logs fso-dst-a 2>&1 | grep -q "got INVITE sip:+15550100@172.30.0.41:5060" || fail "a's Request-URI isn't its own address"
docker rm -f fso-dst-a >/dev/null
reached failover b
wait_metric sip:172.30.0.41:5060 0
list=$(rpc dispatcher.list | tr -d ' \n\t')
echo "down: $(metric sip:172.30.0.41:5060)"
[[ $list == *'"URI":"sip:172.30.0.41:5060","FLAGS":"IP"'* ]] || fail "dispatcher.list doesn't show a inactive: $list"
reached down b
docker rm -f fso-dst-b >/dev/null
wait_metric sip:172.30.0.42:5060 0
reached unprobed c
echo "OPTIONS received: c $(options c)"
[[ $(options c) == 0 ]] || fail "c (healthCheck: false) was probed"
[[ -z $(metric sip:172.30.0.43:5060) ]] || fail "c has a gauge, though it is never probed"
dst a 41
wait_metric sip:172.30.0.41:5060 1
echo "up: $(metric sip:172.30.0.41:5060)"
reached up a
r=$(invite not-node 44)
echo "not-node: ${r:-<none>}"
[[ -z $r ]] || fail "a request from a Peer's destination was answered as if from a node"
[[ $(docker inspect -f '{{.RestartCount}} {{.State.Running}}' fso-kam) == "0 true" ]] || fail "Kamailio restarted"

[[ $rc == 0 ]] && echo "peer destinations check: ok" || { docker logs fso-kam 2>&1 | tail -30; echo "peer destinations check: FAILED"; }
exit $rc
