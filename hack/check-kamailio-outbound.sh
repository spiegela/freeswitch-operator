#!/usr/bin/env bash
# Functional check of outbound calls at the edge (make check-kamailio-outbound): Kamailio in the edge's image, with
# the two-sets config make check-kamailio-cfg renders and the tables it writes for checkOutbound() (in
# internal/controller/kamailio_outbound_test.go). The nodes are east (set 1, E.164, .31, at most one outbound call)
# and west (set 2, E.164 without +, .32); the peers are scripted (check-kamailio-outbound-peer.py) at .41 (carrier-a,
# the pbx and voice-ai) and .42 (carrier-b). Each case is a node's INVITE, as FreeSWITCH bridges a backend's call:
#   kept        +1 from a listed caller ID reaches carrier-a as 1 plus 10, From the caller ID at sbc.example.test with
#               no display name, no P-Asserted-Identity or Diversion, the Peer in Record-Route; its 486 and Reason
#               come back unchanged
#   replaced    an unlisted caller ID goes out as the rule's default
#   refused     with no default (+44), 403 Caller ID Not Allowed, with a Reason
#   no-route    +81 and a request to an arbitrary host: 403 No Route; an OPTIONS to a host that is no Peer: 403
#   premium     +1900: the rule's Reject, 403
#   failover    carrier-a's 503 goes on to carrier-b, in its format (E.164)
#   outcomes    a Peer's 404 comes back as 404 with its Reason
#   dial-code   west's 7001 then 1 plus 10 reaches the pbx as E.164 with the tenant's caller ID; 7001 then a +44
#               number: 403 (never tried as a number without a code); 7001 then +1900: 403 Destination Not Allowed
#   sip-user    support-agent reaches voice-ai as ai.example.test, its 407 answered with the route's credentials
#   bridge      an inbound route's call (X-Edge-Route: in/to-ai) reaches voice-ai with the caller's number, without the name
#   suspended   out/stopped: 403 Route Suspended; lifted over JSON-RPC (htable.sets suspended), it goes through;
#               out/us suspended the same way, the next +1 call is refused at once
#   transfer    a transfer leg (X-Edge-Transfer: edge) from an unlisted caller reaches carrier-a with the caller's
#               number, a Diversion from the rule's default, X-Conversation-Id and X-CID but no other X- header;
#               under out/tenant (transfers: Rule) the caller ID check applies, with no Diversion; a ring-out
#               (CANCEL with cause 19) and an unroutable target are counted
#   application a transfer to +1555017 (out/app) from east reaches a node of west, in its format, with the caller's
#               number, X-Edge-App: ivr and X-Edge-Route from the rule alone (the X-Edge-* the node sent are gone),
#               X-Conversation-Id and no other X- header; its 486 comes back. One west answers counts as a completed
#               transfer, peer "application", and shows in the rule's gauge
#   limits      the pbx's one call ringing, a second gets 503 Peer Limit; east's one call ringing, a second gets
#               503 Outbound Limit; the gauges show them, and the caller ID counter its outcomes
#   hack/check-kamailio-outbound.sh <rendered config dir> <kamailio image>
set -euo pipefail
CFG_DIR="$1"
IMAGE="$2"
PY=python:3.13-alpine
net=fso-outbound-test
here=$(cd "$(dirname "$0")" && pwd)
cleanup() {
  docker rm -f fso-kam fso-east fso-west fso-peer-a fso-peer-b >/dev/null 2>&1 || true
  docker network rm "$net" >/dev/null 2>&1 || true
  rm -rf "${work:-}"
}
trap "${KEEP:+:} cleanup" EXIT
cleanup
work=$(mktemp -d)
docker network create --subnet 172.30.0.0/24 "$net" >/dev/null
cp -r "$CFG_DIR/tables-outbound" "$work/t"
{ printf '1 sip:172.30.0.31:5060 0 0\n2 sip:172.30.0.32:5060 0 0\n'; cat "$CFG_DIR/tables-outbound/dispatcher.list"; } >"$work/t/dispatcher.list"
for n in east:31 west:32 peer-a:41 peer-b:42; do
  docker run -d --rm --name "fso-${n%%:*}" --network "$net" --ip "172.30.0.${n##*:}" -v "$here/check-kamailio-outbound-peer.py:/p.py:ro" \
    "$PY" python3 -u /p.py >/dev/null
done
docker run -d --rm --name fso-kam --network "$net" --ip 172.30.0.10 -e KAMAILIO_RPC_TOKEN=tok \
  -v "$CFG_DIR:/cfg:ro" -v "$work/t:/cfg/tables:ro" -v "$work/t:/etc/freeswitch-operator/dispatcher:ro" \
  "$IMAGE" -m 128 -M 16 -f /cfg/two-sets.cfg -A PUBLIC_ADDR=172.30.0.10 -A PRIVATE_ADDR=172.30.0.10 >/dev/null
sleep 3
rpc_port=$(sed -n "s/^#!define RPC_PORT //p" "$CFG_DIR/two-sets.cfg")
metrics_port=$(sed -n "s/^#!define METRICS_PORT //p" "$CFG_DIR/two-sets.cfg")
rpc() {
  docker run --rm --network "$net" busybox:1.37 wget -q -O - --header 'Authorization: Bearer tok' \
    --post-data "{\"jsonrpc\":\"2.0\",\"method\":\"$1\",\"params\":${2:-[]},\"id\":1}" "http://172.30.0.10:$rpc_port/RPC"
}
metrics() { docker run --rm --network "$net" busybox:1.37 wget -q -O - "http://172.30.0.10:$metrics_port/metrics"; }

# invite <node> <call-id> <request-uri> <from> [header...]: a node's INVITE to Kamailio; prints the replies it gets.
invite() {
  local node=$1 id=$2 ruri=$3 from=$4 ip=31
  shift 4
  [[ $node == west ]] && ip=32
  local extra=""
  for h in "$@"; do extra+="$h"$'\n'; done
  docker exec -i "fso-$node" python3 /p.py send 172.30.0.10 <<EOF
INVITE $ruri SIP/2.0
Via: SIP/2.0/UDP 172.30.0.$ip:5098;branch=z9hG4bK-$id
From: $from;tag=$id
To: <$ruri>
Call-ID: $id
CSeq: 1 INVITE
Contact: <sip:fs@172.30.0.$ip:5098>
${extra}Max-Forwards: 70
EOF
}
# got <container> <call-id>: every request that container received in the call, one after another.
got() {
  docker logs "fso-$1" 2>&1 | awk -v id="Call-ID: $2" '
    /^--$/ { if (hit) printf "%s\n--\n", buf; buf = ""; hit = 0; next }
    { buf = buf (buf == "" ? "" : "\n") $0; if ($0 == id) hit = 1 }'
}
rc=0
fail() { echo "  FAIL: $*"; rc=1; }
has() { # what text line...: each line (a regex, whole line) is in text; !line: none is
  local what=$1 text=$2
  shift 2
  for l in "$@"; do
    if [[ $l == !* ]]; then
      if grep -qiE "^${l#!}$" <<<"$text"; then fail "$what has ${l#!}"; fi
    elif ! grep -qE "^$l$" <<<"$text"; then
      fail "$what lacks $l"
    fi
  done
}
final() { awk '/^SIP\/2.0 [2-6][0-9][0-9]/ { s = $0 } END { print s }' <<<"$1"; }
K=172.30.0.10

echo "kept"
r=$(invite east ob-kept "sip:+15551230000@$K" '"Agent Smith" <sip:+15550101@172.30.0.31>' \
  "P-Asserted-Identity: <sip:+15559999999@172.30.0.31>" "Diversion: <sip:+15558888888@x>" "X-Edge-Route: in/to-ai")
has "carrier-a's INVITE" "$(got peer-a ob-kept)" "INVITE sip:15551230000@172.30.0.41:5060 SIP/2.0" \
  "From: <sip:15550101@sbc.example.test>;tag=ob-kept" "!P-Asserted-Identity:.*" "!Diversion:.*" "!X-Edge-.*" \
  "User-Agent: edge" "!<.*" "Record-Route: <sip:$K;.*ep=carrier-a.*>"
has "east's replies" "$r" "SIP/2.0 486 Busy Here" "Reason: Q.850;cause=17"

echo "replaced"
invite east ob-replaced "sip:+15551230001@$K" "<sip:+15557777777@172.30.0.31>" >/dev/null
has "carrier-a's INVITE" "$(got peer-a ob-replaced)" "From: <sip:15550100@sbc.example.test>;tag=ob-replaced"

echo "refused"
r=$(invite east ob-refused "sip:+447700900123@$K" "<sip:+15557777777@172.30.0.31>")
has "east's replies" "$r" "SIP/2.0 403 Caller ID Not Allowed" 'Reason: SIP;cause=403;text="Caller ID Not Allowed"'
[[ -z $(got peer-a ob-refused) ]] || fail "a refused call reached carrier-a"

echo "no-route"
r=$(invite east ob-noroute "sip:+815551230000@$K" "<sip:+15550100@172.30.0.31>")
has "east's replies" "$r" "SIP/2.0 403 No Route" 'Reason: SIP;cause=403;text="No Route"'
r=$(invite east ob-anyhost "sip:2000@198.51.100.77" "<sip:+15550100@172.30.0.31>")
has "east's replies to an arbitrary host" "$r" "SIP/2.0 403 No Route"
r=$(docker exec -i fso-east python3 /p.py send $K <<EOF
OPTIONS sip:198.51.100.77 SIP/2.0
Via: SIP/2.0/UDP 172.30.0.31:5098;branch=z9hG4bK-ob-opt
From: <sip:fs@172.30.0.31>;tag=o
To: <sip:198.51.100.77>
Call-ID: ob-opt
CSeq: 1 OPTIONS
Max-Forwards: 70
EOF
)
has "east's OPTIONS to an arbitrary host" "$r" "SIP/2.0 403 No Route"

echo "premium"
has "east's replies" "$(invite east ob-premium "sip:+19005550100@$K" "<sip:+15550100@172.30.0.31>")" "SIP/2.0 403 Rejected"

echo "failover"
r=$(invite east ob-failover "sip:+15551230503@$K" "<sip:+15550100@172.30.0.31>")
has "carrier-a's INVITE" "$(got peer-a ob-failover)" "INVITE sip:15551230503@172.30.0.41:5060 SIP/2.0"
has "carrier-b's INVITE" "$(got peer-b ob-failover)" "INVITE sip:\+15551230503@172.30.0.42:5060 SIP/2.0" \
  "From: <sip:\+15550100@172.30.0.31>;tag=ob-failover"
[[ $(final "$r") == "SIP/2.0 503 Service Unavailable" ]] || fail "east got $(final "$r"), want carrier-b's 503"

echo "outcomes"
r=$(invite east ob-404 "sip:+15551230404@$K" "<sip:+15550100@172.30.0.31>")
has "east's replies" "$r" "SIP/2.0 404 Not Found" 'Reason: Q.850;cause=1;text="Unallocated"'

echo "dial-code"
invite west ob-code "sip:700115551230000@$K" "<sip:15557777777@172.30.0.32>" >/dev/null
has "the pbx's INVITE" "$(got peer-a ob-code)" "INVITE sip:\+15551230000@172.30.0.41:5060 SIP/2.0" \
  "From: <sip:\+15550170@172.30.0.32>;tag=ob-code" "Record-Route: <sip:$K;.*ep=pbx.*>"
has "west's replies" "$(invite west ob-code44 "sip:7001447700900123@$K" "<sip:15550170@172.30.0.32>")" "SIP/2.0 403 No Route"
has "west's replies" "$(invite west ob-code900 "sip:700119005550100@$K" "<sip:15550170@172.30.0.32>")" "SIP/2.0 403 Destination Not Allowed"

echo "sip-user"
r=$(invite east ob-agent "sip:support-agent@$K" "<sip:+15550100@172.30.0.31>")
msgs=$(got peer-a ob-agent)
has "voice-ai's INVITEs" "$msgs" "INVITE sip:support-agent@ai.example.test SIP/2.0" \
  "Proxy-Authorization: Digest username=\"route-user\", realm=\"ai.test\".*"
has "east's replies" "$r" "!SIP/2.0 407.*"

echo "bridge"
invite east ob-bridge "sip:+15550191@voice-ai" '"Jane Caller" <sip:+15557770000@172.30.0.31>' "X-Edge-Route: in/to-ai" >/dev/null
has "voice-ai's INVITE" "$(got peer-a ob-bridge)" "INVITE sip:\+15550191@ai.example.test SIP/2.0" \
  "From: <sip:\+15557770000@172.30.0.31>;tag=ob-bridge" "!X-Edge-.*"

echo "suspended"
has "east's replies" "$(invite east ob-stopped "sip:+33155512300@$K" "<sip:+15550100@172.30.0.31>")" "SIP/2.0 403 Route Suspended"
rpc htable.sets '["suspended","out/stopped","0"]' >/dev/null
invite east ob-lifted "sip:+33155512300@$K" "<sip:+15550100@172.30.0.31>" >/dev/null
has "carrier-a's INVITE" "$(got peer-a ob-lifted)" "INVITE sip:33155512300@172.30.0.41:5060 SIP/2.0"
rpc htable.sets '["suspended","out/us","1"]' >/dev/null
has "east's replies" "$(invite east ob-us-stopped "sip:+15551230000@$K" "<sip:+15550100@172.30.0.31>")" "SIP/2.0 403 Route Suspended"
rpc htable.sets '["suspended","out/us","0"]' >/dev/null

echo "transfer"
r=$(invite east xf-busy "sip:+15551230000@$K" '"Jane Caller" <sip:+15557770000@172.30.0.31>' "X-Edge-Transfer: edge" \
  "X-Conversation-Id: conv-1" "X-Junk: no" "X-CID: trace-1")
has "carrier-a's transfer leg" "$(got peer-a xf-busy)" "INVITE sip:15551230000@172.30.0.41:5060 SIP/2.0" \
  "From: <sip:15557770000@sbc.example.test>;tag=xf-busy" "Diversion: <sip:15550100@sbc.example.test>;reason=deflection" \
  "X-Conversation-Id: conv-1" "X-CID: trace-1" "!X-Junk:.*" "!X-Edge-.*"
has "east's replies" "$r" "SIP/2.0 486 Busy Here"
invite west xf-rule "sip:700115551230000@$K" "<sip:15557777777@172.30.0.32>" "X-Edge-Transfer: edge" >/dev/null
has "the pbx's transfer leg" "$(got peer-a xf-rule)" "From: <sip:\+15550170@172.30.0.32>;tag=xf-rule" "!Diversion:.*"
has "east's replies" "$(invite east xf-none "sip:+815551230000@$K" "<sip:+15557770000@172.30.0.31>" "X-Edge-Transfer: edge")" \
  "SIP/2.0 403 No Route"
invite east xf-ring "sip:+15551230180@$K" "<sip:+15557770000@172.30.0.31>" "X-Edge-Transfer: edge" >/dev/null
docker exec -i fso-east python3 /p.py send $K >/dev/null <<EOF
CANCEL sip:+15551230180@$K SIP/2.0
Via: SIP/2.0/UDP 172.30.0.31:5098;branch=z9hG4bK-xf-ring
From: <sip:+15557770000@172.30.0.31>;tag=xf-ring
To: <sip:+15551230180@$K>
Call-ID: xf-ring
CSeq: 1 CANCEL
Reason: Q.850;cause=19;text="NO_ANSWER"
Max-Forwards: 70
EOF
m=$(metrics)
has "the metrics" "$m" 'kamailio_transfers_total\{peer="carrier-a", mode="edge", outcome="busy"\} 1( .*)?' \
  'kamailio_transfers_total\{peer="pbx", mode="edge", outcome="busy"\} 1( .*)?' \
  'kamailio_transfers_total\{peer="none", mode="edge", outcome="unroutable"\} 1( .*)?' \
  'kamailio_transfers_total\{peer="carrier-a", mode="edge", outcome="no_answer"\} 1( .*)?' \
  'kamailio_caller_id_total\{route="out/us", outcome="transfer"\} 2( .*)?'

echo "application"
r=$(invite east xf-app "sip:+15550177@$K" '"Jane Caller" <sip:+15557770000@172.30.0.31>' "X-Edge-Transfer: edge" \
  "X-Edge-App: forged" "X-Edge-To-Peer: voice-ai" "X-Conversation-Id: conv-2" "X-Junk: no")
has "west's INVITE" "$(got west xf-app)" "INVITE sip:15550177@$K SIP/2.0" "From: .*<sip:15557770000@172.30.0.31>;tag=xf-app" \
  "X-Edge-App: ivr" "X-Edge-Route: out/app" "X-Conversation-Id: conv-2" "!X-Edge-App: forged" "!X-Edge-To-Peer:.*" \
  "!X-Edge-Transfer:.*" "!X-Junk:.*"
has "east's replies" "$r" "SIP/2.0 486 Busy Here"
has "west's replies" "$(invite west xf-app-up "sip:15550170200@$K" "<sip:15557770000@172.30.0.32>" "X-Edge-Transfer: edge")" \
  "SIP/2.0 200 OK"
has "the metrics" "$(metrics)" 'kamailio_transfers_total\{peer="application", mode="edge", outcome="busy"\} 1( .*)?' \
  'kamailio_transfers_total\{peer="application", mode="edge", outcome="completed"\} 1( .*)?' \
  'kamailio_outbound_route_calls\{route="out/app"\} 1(\.0+)?( .*)?'

echo "limits"
invite west ob-pbx1 "sip:700115551230180@$K" "<sip:15550170@172.30.0.32>" >/dev/null
has "west's second pbx call" "$(invite west ob-pbx2 "sip:700115551230000@$K" "<sip:15550170@172.30.0.32>")" "SIP/2.0 503 Peer Limit"
invite east ob-east1 "sip:+15551230180@$K" "<sip:+15550100@172.30.0.31>" >/dev/null
has "east's second call" "$(invite east ob-east2 "sip:+15551230000@$K" "<sip:+15550100@172.30.0.31>")" "SIP/2.0 503 Outbound Limit"
m=$(metrics)
# Kamailio writes labels with ", " between them, and gauges as 1.000000.
has "the metrics" "$m" 'kamailio_outbound_fleet_calls\{fleet="east"\} 1(\.0+)?( .*)?' \
  'kamailio_outbound_peer_calls\{peer="pbx"\} 1(\.0+)?( .*)?' 'kamailio_outbound_peer_calls\{peer="carrier-b"\} 0(\.0+)?( .*)?' \
  'kamailio_outbound_route_calls\{route="out/agent"\} 0(\.0+)?( .*)?' \
  'kamailio_caller_id_total\{route="out/us", outcome="replaced"\} 1( .*)?' \
  'kamailio_caller_id_total\{route="out/strict", outcome="refused"\} 1( .*)?' \
  'kamailio_rejected_requests_total\{reason="fleet_limit"\} 1( .*)?' 'kamailio_rejected_requests_total\{reason="caller_id"\} 1( .*)?' \
  '!kamailio_outbound_[a-z]*_calls\{.*\} -.*'

if [[ $rc != 0 ]]; then
  echo "--- kamailio log"
  docker logs fso-kam 2>&1 | grep -v "^ *$" | tail -60
fi
exit "$rc"
