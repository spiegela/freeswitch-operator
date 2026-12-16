#!/usr/bin/env bash
# Functional check of a Peer's behaviour at the edge (make check-kamailio-behaviour): Kamailio in the pinned image,
# with the two-sets config make check-kamailio-cfg renders and the tables it writes for checkBehaviour() (in
# internal/controller/kamailio_template_test.go). The client (172.30.0.20) is the Peer teamup; the peer at .41 is both
# Peers' destination (check-kamailio-behaviour-peer.py); the nodes are east (set 1, E.164, .31) and west (set 2,
# E.164 without +, .32), each the same script, sending from its own address when a case needs a node's request.
#   teamup-in   teamup's 10 digits reach west as 1 plus 10 in the Request-URI, From and To, with X-Edge-Peer and
#               X-Edge-Refer: edge; the 180 back to teamup has our Server, and no Organization, Warning or X-Edge-*
#   name-in     a 20-character name reaches west unchanged
#   teamup-out  east's E.164 call to teamup reaches it as 1 plus 10, From host sbc.example.test, our User-Agent, no
#               Organization or X-Edge-* (other X- headers pass), our SDP session name; teamup's 407 is answered at the edge with its credentials, and
#               east sees the 180 (X-Edge-Refer: edge) but never the 407
#   zoomish-out west's call reaches zoomish as +1 plus 10, Request-URI and To host zoom.example.test, with the
#               Peer recorded in Record-Route (ep=zoomish); west gets X-Edge-Refer: pass
#   refer-out   a REFER in that dialog, from west: Refer-To and Referred-By reach zoomish with +1, Refer-To at its
#               hosts.requestURI with its embedded User-to-User kept
#   caller-name teamup gets no display name, in From or Remote-Party-ID; zoomish (callerName Pass) gets it
#   extension   west's 7555 (extensionDigits 4) reaches zoomish as it is, in a REFER with its User-to-User header
#   at-edge     a REFER to a +1900 number (zoomish's referAtEdge) is refused 403 Transfer At Edge, and goes no further
#   pass        passed REFERs' outcomes: zoomish's NOTIFY 486 is busy, its 603 to the REFER rejected, and no final
#               NOTIFY within west's 3 s no_notify
#   replaces    teamup's INVITE with Replaces goes to the node that holds its call (east, where its routes would
#               take it to west); 481 for a call nobody has, or that has ended; 403 for zoomish
#   from-peer   teamup's REFER reaches west as teamup's (X-Edge-Peer) whatever its Route says; the transfer west
#               then places goes by the inbound rules, to east, and 403 No Route to a number none names
#   hack/check-kamailio-behaviour.sh <rendered config dir> <kamailio image>
set -euo pipefail
CFG_DIR="$1"
IMAGE="$2"
PY=python:3.13-alpine
net=fso-behaviour-test
here=$(cd "$(dirname "$0")" && pwd)
cleanup() {
  docker rm -f fso-kam fso-east fso-west fso-peer >/dev/null 2>&1 || true
  docker network rm "$net" >/dev/null 2>&1 || true
  rm -rf "${work:-}"
}
trap "${KEEP:+:} cleanup" EXIT
cleanup
work=$(mktemp -d)
docker network create --subnet 172.30.0.0/24 "$net" >/dev/null
cp -r "$CFG_DIR/tables-behaviour" "$work/t"
# The nodes, unprobed (flags 0); the Peers' set follows.
{ printf '1 sip:172.30.0.31:5060 0 0\n2 sip:172.30.0.32:5060 0 0\n'; cat "$CFG_DIR/tables-behaviour/dispatcher.list"; } >"$work/t/dispatcher.list"
for n in east:31 west:32 peer:41; do
  docker run -d --rm --name "fso-${n%%:*}" --network "$net" --ip "172.30.0.${n##*:}" -v "$here/check-kamailio-behaviour-peer.py:/p.py:ro" \
    "$PY" python3 -u /p.py >/dev/null
done
docker run -d --rm --name fso-kam --network "$net" --ip 172.30.0.10 -e KAMAILIO_RPC_TOKEN=tok \
  -v "$CFG_DIR:/cfg:ro" -v "$work/t:/cfg/tables:ro" -v "$work/t:/etc/freeswitch-operator/dispatcher:ro" \
  "$IMAGE" -m 128 -M 16 -f /cfg/two-sets.cfg -A PUBLIC_ADDR=172.30.0.10 -A PRIVATE_ADDR=172.30.0.10 >/dev/null
sleep 3

# send <from: client|east|west> : the message on stdin, from that address; prints the replies it gets.
send() {
  if [[ $1 == client ]]; then
    docker run --rm -i --network "$net" --ip 172.30.0.20 -v "$here/check-kamailio-behaviour-peer.py:/p.py:ro" "$PY" python3 /p.py send 172.30.0.10
  else
    docker exec -i -e WAIT="${WAIT:-2}" "fso-$1" python3 /p.py send 172.30.0.10
  fi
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
sdp='v=0
o=- 1 1 IN IP4 172.30.0.31
s=FreeSWITCH
c=IN IP4 172.30.0.31
t=0 0
m=audio 4000 RTP/AVP 0'

echo "teamup-in"
replies=$(send client <<EOF
INVITE sip:5555550100@172.30.0.10 SIP/2.0
Via: SIP/2.0/UDP 172.30.0.20:5098;branch=z9hG4bK-b1
From: <sip:5555550123@172.30.0.20>;tag=1
To: <sip:5555550100@172.30.0.10>
Call-ID: beh-teamup-in
CSeq: 1 INVITE
Contact: <sip:t@172.30.0.20:5098>
Max-Forwards: 70

EOF
)
msg=$(got west beh-teamup-in)
has "west's INVITE" "$msg" "INVITE sip:15555550100@172.30.0.10 SIP/2.0" "From: <sip:15555550123@172.30.0.20>;tag=1" \
  "To: <sip:15555550100@172.30.0.10>" "X-Edge-Peer: teamup" "X-Edge-Refer: edge"
ringing=$(awk '/^SIP\/2.0 180/,/^--$/' <<<"$replies")
[[ -n $ringing ]] || fail "teamup got no 180"
has "teamup's 180" "$ringing" "Server: edge" "!Server: FreeSWITCH" "!Organization:.*" "!Warning:.*" "!X-Edge-.*"
has "teamup's 180" "$ringing" "From: <sip:5555550123@172.30.0.20>;tag=1"

echo "name-in"
send client <<EOF >/dev/null
INVITE sip:SUPPORT0123456789ABC@172.30.0.10 SIP/2.0
Via: SIP/2.0/UDP 172.30.0.20:5098;branch=z9hG4bK-b2
From: <sip:5555550123@172.30.0.20>;tag=1
To: <sip:SUPPORT0123456789ABC@172.30.0.10>
Call-ID: beh-name-in
CSeq: 1 INVITE
Contact: <sip:t@172.30.0.20:5098>
Max-Forwards: 70

EOF
has "west's INVITE" "$(got west beh-name-in)" "INVITE sip:SUPPORT0123456789ABC@172.30.0.10 SIP/2.0" "To: <sip:SUPPORT0123456789ABC@172.30.0.10>"

echo "teamup-out"
replies=$(send east <<EOF
INVITE sip:+15555550100@teamup SIP/2.0
Via: SIP/2.0/UDP 172.30.0.31:5098;branch=z9hG4bK-b3
From: <sip:+15555550123@172.30.0.31>;tag=2
To: <sip:+15555550100@teamup>
X-Edge-Route: beh/to-teamup
Call-ID: beh-teamup-out
CSeq: 1 INVITE
Contact: <sip:fs@172.30.0.31:5098>
User-Agent: FreeSWITCH-mod_sofia/1.10
Organization: Us Inc
X-Edge-Peer: bench
X-Sipbench-Call: c1
Max-Forwards: 70
Content-Type: application/sdp

$sdp
EOF
)
msgs=$(got peer beh-teamup-out)
first=$(awk 'BEGIN { RS = "\n--\n" } NR == 1' <<<"$msgs")
second=$(awk 'BEGIN { RS = "\n--\n" } NR == 2' <<<"$msgs")
has "teamup's first INVITE" "$first" "INVITE sip:15555550100@172.30.0.41:5060 SIP/2.0" "From: <sip:15555550123@sbc.example.test>;tag=2" \
  "To: <sip:15555550100@teamup>" "User-Agent: edge" "!User-Agent: FreeSWITCH.*" "!Organization:.*" "s=edge" "!s=FreeSWITCH" \
  "!X-Edge-.*" "X-Sipbench-Call: c1"
has "teamup's second INVITE" "$second" "Proxy-Authorization: Digest username=\"edge\", realm=\"teamup.test\".*" \
  "From: <sip:15555550123@sbc.example.test>;tag=2"
has "east's replies" "$replies" "X-Edge-Refer: edge" "!SIP/2.0 407.*"

echo "zoomish-out"
replies=$(send west <<EOF
INVITE sip:15555550100@zoomish SIP/2.0
Via: SIP/2.0/UDP 172.30.0.32:5098;branch=z9hG4bK-b4
From: <sip:15555550123@172.30.0.32>;tag=3
To: <sip:15555550100@zoomish>
X-Edge-Route: beh/to-zoomish
Call-ID: beh-zoomish-out
CSeq: 1 INVITE
Contact: <sip:fs@172.30.0.32:5098>
Max-Forwards: 70

EOF
)
msg=$(got peer beh-zoomish-out)
has "zoomish's INVITE" "$msg" "INVITE sip:\+15555550100@zoom.example.test SIP/2.0" "To: <sip:\+15555550100@zoom.example.test>" \
  "From: <sip:\+15555550123@172.30.0.32>;tag=3" "Record-Route: <sip:172.30.0.10;.*ep=zoomish.*>"
has "west's replies" "$replies" "X-Edge-Refer: pass" "!X-Edge-Forged:.*"

echo "refer-out"
send west <<EOF >/dev/null
REFER sip:+15555550100@172.30.0.41:5060 SIP/2.0
Via: SIP/2.0/UDP 172.30.0.32:5098;branch=z9hG4bK-b5
Route: <sip:172.30.0.10;lr;ep=zoomish>
From: <sip:15555550123@172.30.0.32>;tag=3
To: <sip:15555550100@zoomish>;tag=peer
Call-ID: beh-refer-out
CSeq: 2 REFER
Contact: <sip:fs@172.30.0.32:5098>
Refer-To: <sip:15555550199@172.30.0.32?User-to-User=0a0b%3Bencoding%3Dhex>
Referred-By: <sip:15555550123@172.30.0.32>
Max-Forwards: 70

EOF
has "zoomish's REFER" "$(got peer beh-refer-out)" "REFER sip:\+15555550100@172.30.0.41:5060 SIP/2.0" \
  "Refer-To: <sip:\+15555550199@zoom\.example\.test\?User-to-User=0a0b%3Bencoding%3Dhex>" "Referred-By: <sip:\+15555550123@172.30.0.32>" "User-Agent: edge"

# request <from> <method> <request-uri> <call-id> <cseq> <from header> <to header> [header...]: prints the replies.
request() {
  local node=$1 method=$2 ruri=$3 id=$4 seq=$5 from=$6 to=$7 ip=20 extra="" h
  shift 7
  case "$node" in east) ip=31 ;; west) ip=32 ;; peer) ip=41 ;; esac
  for h in "$@"; do extra+="$h"$'\n'; done
  send "$node" <<EOF
$method $ruri SIP/2.0
Via: SIP/2.0/UDP 172.30.0.$ip:5098;branch=z9hG4bK-$id-$seq-$RANDOM
From: $from
To: $to
Call-ID: $id
CSeq: $seq $method
${extra}Max-Forwards: 70
EOF
}
K=172.30.0.10
contact() { echo "Contact: <sip:x@172.30.0.$1:5098>"; }
metrics_port=$(sed -n "s/^#!define METRICS_PORT //p" "$CFG_DIR/two-sets.cfg")
metrics() { docker run --rm --network "$net" busybox:1.37 wget -q -O - "http://$K:$metrics_port/metrics"; }

echo "caller-name"
request east INVITE "sip:+15555550100@teamup" beh-name 1 '"Jane Caller" <sip:+15555550123@172.30.0.31>;tag=n' "<sip:+15555550100@teamup>" \
  "X-Edge-Route: beh/to-teamup" 'Remote-Party-ID: "Jane Caller" <sip:+15555550123@172.30.0.31>;party=calling' "$(contact 31)" >/dev/null
has "teamup's INVITE" "$(got peer beh-name)" "From: <sip:15555550123@sbc.example.test>;tag=n" \
  "Remote-Party-ID: *<sip:\+15555550123@172.30.0.31>;party=calling" "!.*Jane.*"
request west INVITE "sip:15555550100@zoomish" beh-name-z 1 '"Jane Caller" <sip:15555550123@172.30.0.32>;tag=n' "<sip:15555550100@zoomish>" \
  "X-Edge-Route: beh/to-zoomish" "$(contact 32)" >/dev/null
has "zoomish's INVITE" "$(got peer beh-name-z)" "From: \"Jane Caller\" <sip:\+15555550123@172.30.0.32>;tag=n"

# refer <call-id> <refer-to user> [header...]: west passes a REFER on in a dialog with zoomish.
refer() {
  local id=$1 user=$2
  shift 2
  request west REFER "sip:+15555550100@172.30.0.41:5060" "$id" 2 "<sip:15555550123@172.30.0.32>;tag=3" "<sip:15555550100@zoomish>;tag=peer" \
    "Route: <sip:$K;lr;ep=zoomish>" "Refer-To: <sip:$user@172.30.0.32>" "$(contact 32)" "$@"
}
echo "extension"
refer beh-ext 7555 "User-to-User: 0a0b;encoding=hex" >/dev/null
has "zoomish's REFER" "$(got peer beh-ext)" "Refer-To: <sip:7555@zoom\.example\.test>" "User-to-User: 0a0b;encoding=hex"
echo "at-edge"
has "west's replies" "$(refer beh-at-edge 19005550100)" "SIP/2.0 403 Transfer At Edge"
[[ -z $(got peer beh-at-edge) ]] || fail "a REFER for the edge to place reached zoomish"

echo "pass"
export WAIT=0.2 # within the 3 s
refer beh-busy 15555550199 >/dev/null
for code in 100 486 200; do # the last is late: the transfer has its outcome already
  request peer NOTIFY "sip:x@172.30.0.32:5060" beh-busy "$code" "<sip:15555550100@zoomish>;tag=peer" "<sip:15555550123@172.30.0.32>;tag=3" \
    "Route: <sip:$K;lr;ep=zoomish>" "Event: refer" "Subscription-State: active" "$(contact 41)" "Content-Type: message/sipfrag" "" "SIP/2.0 $code Whatever" >/dev/null
done
unset WAIT
has "west's replies" "$(refer beh-rejected 15555550603)" "SIP/2.0 603 Decline"

echo "replaces"
request east INVITE "sip:+15555550177@teamup" beh-held 1 "<sip:+15555550123@172.30.0.31>;tag=h" "<sip:+15555550177@teamup>" \
  "X-Edge-Route: beh/to-teamup" "Contact: <sip:x@172.30.0.31:5060>" >/dev/null
R="Replaces: beh-held;to-tag=h;from-tag=peer"
replace() { # <from> <call-id>: an INVITE with Replaces for beh-held
  local ip=20
  [[ $1 == peer ]] && ip=41
  request "$1" INVITE "sip:5555550177@$K" "$2" 1 "<sip:5555550123@172.30.0.$ip>;tag=r" "<sip:5555550177@$K>" "$(contact $ip)" "${3:-$R}"
}
has "teamup's replies" "$(replace client beh-replace)" "SIP/2.0 200 OK"
has "east's INVITE" "$(got east beh-replace)" "INVITE sip:\+15555550177@$K SIP/2.0" "$R" "X-Edge-Peer: teamup" "From: <sip:\+15555550123@172.30.0.20>;tag=r"
has "zoomish's replies" "$(replace peer beh-replace-z)" "SIP/2.0 403 Not This Peer's Call"
has "teamup's replies" "$(replace client beh-replace-none "Replaces: nobody;to-tag=a;from-tag=b")" "SIP/2.0 481 Call/Transaction Does Not Exist"
request east BYE "sip:x@172.30.0.41:5060" beh-held 2 "<sip:+15555550123@172.30.0.31>;tag=h" "<sip:+15555550177@teamup>;tag=peer" \
  "Route: <sip:$K;lr;ep=teamup>" >/dev/null
has "teamup's replies" "$(replace client beh-replace-ended)" "SIP/2.0 481 Call/Transaction Does Not Exist"

echo "from-peer"
request client INVITE "sip:5555550188@$K" beh-fp 1 "<sip:5555550123@172.30.0.20>;tag=f" "<sip:5555550188@$K>" "$(contact 20)" >/dev/null
request client REFER "sip:me@172.30.0.32:5060" beh-fp 2 "<sip:5555550123@172.30.0.20>;tag=f" "<sip:5555550188@$K>;tag=peer" \
  "Route: <sip:$K;lr;ep=zoomish>" "Refer-To: <sip:+15555550177@$K>" "X-Edge-Transfer: edge" "$(contact 20)" >/dev/null
has "west's REFER" "$(got west beh-fp)" "X-Edge-Transfer: peer" "X-Edge-Peer: teamup" "!X-Edge-Peer: zoomish" "!X-Edge-Transfer: edge" \
  "Refer-To: <sip:15555550177@$K>"
transfer() { # <call-id> <number>: the transfer west places for it
  request west INVITE "sip:$2@$K" "$1" 1 "<sip:15555550188@172.30.0.32>;tag=t" "<sip:$2@$K>" "X-Edge-Transfer: peer" "X-Edge-Peer: teamup" \
    "X-Junk: no" "$(contact 32)"
}
has "west's replies" "$(transfer beh-fp-leg 15555550177)" "SIP/2.0 200 OK"
has "east's INVITE" "$(got east beh-fp-leg)" "INVITE sip:\+15555550177@$K SIP/2.0" "X-Edge-Transfer: peer" "X-Edge-Peer: teamup" "X-Edge-Refer: edge" "!X-Junk:.*"
has "west's replies" "$(transfer beh-fp-pstn 15551230000)" "SIP/2.0 403 No Route"

echo "outcomes"
sleep 8 # west's 3 s for beh-refer-out and beh-ext, which zoomish never notified, and the expiry timer's 5
has "the metrics" "$(metrics)" 'kamailio_transfers_total\{peer="zoomish", mode="pass", outcome="busy"\} 1( .*)?' \
  'kamailio_transfers_total\{peer="zoomish", mode="pass", outcome="rejected"\} 1( .*)?' \
  'kamailio_transfers_total\{peer="zoomish", mode="pass", outcome="no_notify"\} 2( .*)?' \
  '!kamailio_transfers_total\{peer="zoomish", mode="pass", outcome="completed"\}.*' \
  'kamailio_transfers_total\{peer="teamup", mode="replaces", outcome="completed"\} 1( .*)?' \
  'kamailio_transfers_total\{peer="teamup", mode="replaces", outcome="unroutable"\} 2( .*)?' \
  'kamailio_transfers_total\{peer="zoomish", mode="replaces", outcome="unroutable"\} 1( .*)?' \
  'kamailio_transfers_total\{peer="teamup", mode="peer", outcome="completed"\} 1( .*)?' \
  'kamailio_transfers_total\{peer="teamup", mode="peer", outcome="unroutable"\} 1( .*)?'

if [[ $rc != 0 ]]; then
  echo "--- kamailio log"
  docker logs fso-kam 2>&1 | grep -v "^ *$" | tail -40
fi
exit "$rc"
