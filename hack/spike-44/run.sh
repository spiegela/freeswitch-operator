#!/usr/bin/env bash
# THROWAWAY (#44 spike): the compose half of the spike. Two Kamailio pods share one db_text directory (a copy of
# tables/), the sipbench mock plays the peer "mockpeer", and a busybox client at 172.31.44.30 sends SIP and
# JSON-RPC. Each check edits a table, reloads it over JSON-RPC, and shows the next request behaving differently,
# with no restart (the Kamailio containers' start time is checked at the end).
#   hack/spike-44/run.sh            # all checks; output also in results/compose.txt
set -uo pipefail
cd "$(dirname "$0")"
export SPIKE_TABLES="$PWD/.work/tables"
rm -rf .work && mkdir -p .work results && cp -R tables "$SPIKE_TABLES"
T=$SPIKE_TABLES
exec > >(tee results/compose.txt) 2>&1

pass=0 fail=0
check() { # name, condition result (0 = pass), evidence
  if [[ $2 == 0 ]]; then echo "PASS  $1"; pass=$((pass + 1)); else echo "FAIL  $1"; fail=$((fail + 1)); fi
  [[ -n ${3:-} ]] && sed 's/^/      /' <<<"$3"
}
c() { docker exec spike44-client "$@"; }
rpc() { # ip method [params json]
  c wget -q -O - --post-data "{\"jsonrpc\":\"2.0\",\"method\":\"$2\",\"params\":${3:-[]},\"id\":1}" "http://$1:5071/RPC"
}
# One request from the client (172.31.44.30:5099) to kam1; prints the last final response's status line and the
# X-Edge-* headers of it.
sip() { # method user
  local body='' ct=''
  if [[ $1 == INVITE ]]; then
    body='v=0\r\no=spike 1 1 IN IP4 172.31.44.30\r\ns=-\r\nc=IN IP4 172.31.44.30\r\nt=0 0\r\nm=audio 40000 RTP/AVP 0\r\na=rtpmap:0 PCMU/8000\r\n'
    ct='Content-Type: application/sdp\r\n'
  fi
  local len; len=$(printf "$body" | wc -c | tr -d ' ')
  local id="spike-$RANDOM$RANDOM"
  local msg="$1 sip:$2@172.31.44.10 SIP/2.0\r\nVia: SIP/2.0/UDP 172.31.44.30:5099;branch=z9hG4bK-$id;rport\r\nMax-Forwards: 70\r\nFrom: <sip:spike@172.31.44.30>;tag=$id\r\nTo: <sip:$2@172.31.44.10>\r\nCall-ID: $id\r\nCSeq: 1 $1\r\nContact: <sip:spike@172.31.44.30:5099>\r\n$ct""Content-Length: $len\r\n\r\n$body"
  c sh -c "printf '$msg' | nc -u -w 2 -p 5099 172.31.44.10 5060" | tr -d '\r' |
    awk '/^SIP\/2.0 [2-6]/ {final=$0; hdrs=""; inf=1; next} /^SIP\/2.0 1/ {inf=0} inf && /^X-Edge-/ {hdrs=hdrs"\n"$0} END {print final hdrs}'
}
calls() { c wget -q -O - "http://172.31.44.20:8080/calls"; }
bindings() { c wget -q -O - "http://172.31.44.20:8080/bindings" | jq -c .; }
started() { docker inspect -f '{{.State.StartedAt}}' spike44-kam1-1 spike44-kam2-1 | tr '\n' ' '; }

echo "== up"
docker compose up -d --build --wait >/dev/null 2>&1 || { docker compose up -d --build; exit 1; }
docker rm -f spike44-client >/dev/null 2>&1
docker run -d --name spike44-client --network spike44_spike --ip 172.31.44.30 busybox:1.37 sleep 3600 >/dev/null
sleep 3
start0=$(started)
echo "kamailio started: $start0"

echo
echo "== 1a. permissions: address table from db_text, permissions.addressReload"
r=$(sip OPTIONS whoami)
check "unknown source refused" "$([[ $r == "SIP/2.0 403"* ]]; echo $?)" "before: $r"
printf '1:1:172.31.44.30:32:0:carrier-a\n' >>"$T/address"
rpc 172.31.44.10 permissions.addressReload >/dev/null
r=$(sip OPTIONS whoami)
check "after a row and a reload, the source is carrier-a" "$([[ $r == "SIP/2.0 200"* && $r == *"X-Edge-Peer: carrier-a"* ]]; echo $?)" "after: $r"
echo "      permissions.addressDump: $(rpc 172.31.44.10 permissions.addressDump | jq -c .result | head -c 300)"

echo
echo "== 1b. htable peer from db_text, htable.reload"
r=$(sip OPTIONS whoami)
check "carrier-a::refer is edge" "$([[ $r == *"X-Edge-Refer: edge"* ]]; echo $?)" "before: $r"
sed -i.bak 's/^1:carrier-a\\:\\:refer:0:0:edge:0$/1:carrier-a\\:\\:refer:0:0:pass:0/' "$T/peer" && rm "$T/peer.bak"
rpc 172.31.44.10 htable.reload '["peer"]' >/dev/null
r=$(sip OPTIONS whoami)
check "after an edit and a reload, carrier-a::refer is pass" "$([[ $r == *"X-Edge-Refer: pass"* ]]; echo $?)" "after: $r"

echo
echo "== 1c. dialplan from db_text, dialplan.reload"
r=$(sip INVITE 2125550199)
check "2125550199 reaches the peer unchanged (the mock has no such user: 404)" "$([[ $r == "SIP/2.0 404"* ]]; echo $?)" "before: $r"
printf '1:1:1:1:^[2-9][0-9]{9}$:0:^([2-9][0-9]{9})$:+1\\\\1:carrier-a\n' >>"$T/dialplan"
rpc 172.31.44.10 dialplan.reload >/dev/null
r=$(sip INVITE 2125550199)
got=$(calls | jq -c '[.[] | select(.requestUri | test("12125550199")) | {requestUri, peer: .headers["X-Edge-Peer"], rejected}] | last')
check "after a rule and a reload, it reaches the peer as +12125550199" "$([[ $r == "SIP/2.0 486"* && $got == *'sip:+12125550199@'* && $got == *carrier-a* ]]; echo $?)" "after: $r
mock saw: $got
dialplan.dump: $(rpc 172.31.44.10 dialplan.dump '[1]' | jq -c '.result' | head -c 300)"

echo
echo "== 2. uac_auth() from htable cred, no credential parameter"
r=$(sip INVITE +15550177)
check "no credentials in cred: the peer's 407 goes back to the caller" "$([[ $r == "SIP/2.0 407"* ]]; echo $?)" "before: $r"
printf '1:mockpeer\\:\\:user:0:0:edgeuser:0\n2:mockpeer\\:\\:password:0:0:wrong:0\n3:mockpeer\\:\\:realm:0:0:mock:0\n' >>"$T/cred"
rpc 172.31.44.10 htable.reload '["cred"]' >/dev/null
r=$(sip INVITE +15550177)
check "a wrong password from cred: answered, refused again (407)" "$([[ $r == "SIP/2.0 407"* ]]; echo $?)" "$r"
sed -i.bak 's/:wrong:/:s3cret:/' "$T/cred" && rm "$T/cred.bak"
rpc 172.31.44.10 htable.reload '["cred"]' >/dev/null
r=$(sip INVITE +15550177)
got=$(calls | jq -c '[.[] | select(.requestUri | test("15550177")) | {requestUri, challenged, rejected}] | last')
check "the right password from cred: 407 answered, the call reaches the peer (486)" "$([[ $r == "SIP/2.0 486"* && $got == *'"challenged":1'* ]]; echo $?)" "$r
mock saw: $got"
r=$(sip INVITE +15550178)
got=$(calls | jq -c '[.[] | select(.requestUri | test("15550178")) | {requestUri, challenged, rejected}] | last')
check "a 401 (WWW-Authenticate) answered the same way" "$([[ $r == "SIP/2.0 486"* && $got == *'"challenged":1'* ]]; echo $?)" "$r
mock saw: $got"
sed -i.bak 's/:0:0:mock:0$/:0:0:other:0/' "$T/cred" && rm "$T/cred.bak"
rpc 172.31.44.10 htable.reload '["cred"]' >/dev/null
r=$(sip INVITE +15550177)
check "realm AVP 'other' against the challenge's 'mock': not answered (407)" "$([[ $r == "SIP/2.0 407"* ]]; echo $?)" "$r"
sed -i.bak '/realm/d' "$T/cred" && rm "$T/cred.bak"
rpc 172.31.44.10 htable.reload '["cred"]' >/dev/null
r=$(sip INVITE +15550177)
check "no realm in cred (\$avp(auth_realm) null): answered with the challenge's realm" "$([[ $r == "SIP/2.0 486"* ]]; echo $?)" "$r"
echo "      kam1 log: $(docker logs spike44-kam1-1 2>&1 | grep -iE 'uac|auth|answered|realm' | tail -3 | tr '\n' ' ' | head -c 600)"

echo
echo "== 1d / 3b. uac registrations from db_text (uacreg), reloaded over JSON-RPC, enabled per pod"
flags() { rpc "$1" uac.reg_info '["l_uuid","reg1"]' | jq -c '.result.flags'; }
check "no registrations yet" "$([[ $(bindings) == '{}' ]]; echo $?)" "bindings: $(bindings)"
printf '1:reg1:+15550100:172.31.44.20:+15550100:172.31.44.20:mock:reguser:regpass::sip\\:172.31.44.20\\:5060:30:0:0::\n' >>"$T/uacreg"
rpc 172.31.44.10 uac.reg_reload >/dev/null; rpc 172.31.44.11 uac.reg_reload >/dev/null
sleep 8
b=$(bindings)
check "after a row and uac.reg_reload on both pods, both registered (through the registrar's 401)" "$([[ $b == *172.31.44.10* && $b == *172.31.44.11* ]]; echo $?)" "bindings: $b
kam1 uac.reg_info: $(rpc 172.31.44.10 uac.reg_info '["l_uuid","reg1"]' | jq -c '.result | {l_uuid, auth_username, flags, contact_addr}')"
r=$(rpc 172.31.44.10 uac.reg_reload 2>&1)
check "a second uac.reg_reload within reload_delta (30s) is refused" "$([[ $r == *"Failed to shift records"* ]]; echo $?)" "$r"

rpc 172.31.44.11 uac.reg_disable '["l_uuid","reg1"]' >/dev/null
sleep 2
b=$(bindings)
check "uac.reg_disable on kam2 sends nothing: its contact is still bound" "$([[ $b == *172.31.44.11* ]]; echo $?)" "bindings: $b; kam2 flags $(flags 172.31.44.11) (bit 1 = disabled)"
rpc 172.31.44.11 uac.reg_unregister '["l_uuid","reg1"]' >/dev/null
sleep 2
b=$(bindings)
check "uac.reg_unregister on kam2 removes its contact at once; kam1's stays" "$([[ $b == *172.31.44.10* && $b != *172.31.44.11* ]]; echo $?)" "bindings: $b"
echo "      (waiting 35s: kam1 has to refresh its 30s registration, kam2 must not)"
sleep 35
b=$(bindings)
check "35s on: kam1 refreshed, kam2 stayed off" "$([[ $b == *172.31.44.10* && $b != *172.31.44.11* ]]; echo $?)" "bindings: $b"

rpc 172.31.44.11 uac.reg_enable '["l_uuid","reg1"]' >/dev/null
sleep 8
b=$(bindings)
check "uac.reg_enable after reg_unregister, with no refresh: kam2 does not come back (its record keeps expires 0)" "$([[ $b != *172.31.44.11* ]]; echo $?)" "bindings: $b"
rpc 172.31.44.11 uac.reg_refresh '["reg1"]' >/dev/null
sleep 8
b=$(bindings)
check "uac.reg_refresh reg1 on kam2 (the row from the table, no rate limit): kam2 registers again" "$([[ $b == *172.31.44.11* ]]; echo $?)" "bindings: $b; kam2 flags $(flags 172.31.44.11)"

echo
echo "   -- single mode: the row disabled in the table (flags=1), one pod enabled"
sed -i.bak 's/:30:0:0::$/:30:1:0::/' "$T/uacreg" && rm "$T/uacreg.bak"
for k in 172.31.44.10 172.31.44.11; do
  rpc $k uac.reg_refresh '["reg1"]' >/dev/null; rpc $k uac.reg_unregister '["l_uuid","reg1"]' >/dev/null
done
sleep 3
b=$(bindings)
check "flags=1, reg_refresh and reg_unregister on both: nobody registered" "$([[ $b == '{}' ]]; echo $?)" "bindings: $b; flags kam1 $(flags 172.31.44.10) kam2 $(flags 172.31.44.11)"
for k in 172.31.44.10 172.31.44.11; do rpc $k uac.reg_refresh '["reg1"]' >/dev/null; done   # back to expires 30
rpc 172.31.44.10 uac.reg_enable '["l_uuid","reg1"]' >/dev/null
sleep 8
b=$(bindings)
check "uac.reg_enable on kam1 alone: kam1 alone registers" "$([[ $b == *172.31.44.10* && $b != *172.31.44.11* ]]; echo $?)" "bindings: $b"
echo "      (waiting 35s: kam1 refreshes, kam2 stays disabled)"
sleep 35
b=$(bindings)
check "35s on: still kam1 alone" "$([[ $b == *172.31.44.10* && $b != *172.31.44.11* ]]; echo $?)" "bindings: $b"
rpc 172.31.44.10 uac.reg_refresh '["reg1"]' >/dev/null
f=$(flags 172.31.44.10)
check "a table change reaching kam1 (reg_refresh) disables it again: flags come from the row" "$([[ $((f & 1)) == 1 ]]; echo $?)" "kam1 flags after reg_refresh: $f"
rpc 172.31.44.10 uac.reg_enable '["l_uuid","reg1"]' >/dev/null

echo "   -- move kam1 -> kam2, register-first order"
rpc 172.31.44.11 uac.reg_enable '["l_uuid","reg1"]' >/dev/null
sleep 8
b1=$(bindings)
rpc 172.31.44.10 uac.reg_disable '["l_uuid","reg1"]' >/dev/null; rpc 172.31.44.10 uac.reg_unregister '["l_uuid","reg1"]' >/dev/null
sleep 2
b2=$(bindings)
check "reg_enable kam2, then reg_disable + reg_unregister kam1: kam2 alone" "$([[ $b1 == *172.31.44.10* && $b1 == *172.31.44.11* && $b2 == *172.31.44.11* && $b2 != *172.31.44.10* ]]; echo $?)" "both up: $b1
after:   $b2"

echo "   -- a row added and removed one at a time, with no reg_reload (no 30s limit)"
printf '2:reg2:+15550101:172.31.44.20:+15550101:172.31.44.20:mock:reguser:regpass::sip\\:172.31.44.20\\:5060:30:1:0::\n' >>"$T/uacreg"
rpc 172.31.44.10 uac.reg_refresh '["reg2"]' >/dev/null
r=$(rpc 172.31.44.10 uac.reg_info '["l_uuid","reg2"]' 2>&1 | jq -c '.result | {l_uuid, r_username, flags}' 2>&1)
check "uac.reg_refresh of an l_uuid not in memory loads the new row" "$([[ $r == *'"l_uuid":"reg2"'* ]]; echo $?)" "$r"
sed -i.bak '/:reg2:/d' "$T/uacreg" && rm "$T/uacreg.bak"
rpc 172.31.44.10 uac.reg_remove '["reg2"]' >/dev/null
r=$(rpc 172.31.44.10 uac.reg_info '["l_uuid","reg2"]' 2>&1)
check "uac.reg_remove drops a deleted row" "$([[ $r == *"404 Record not found"* ]]; echo $?)" "$r"

echo
echo "== 3c. event_route[dispatcher:dst-down] / dst-up set a gauge"
m=$(c wget -q -O - http://172.31.44.10:5071/metrics | grep peer_destination_up || true)
echo "INFO  before any transition: '${m:-<no peer_destination_up series>}'"
docker pause spike44-mock-1 >/dev/null
sleep 10
m=$(c wget -q -O - http://172.31.44.10:5071/metrics | grep '^kamailio_peer_destination_up' || true)
check "peer paused: dst-down sets the gauge to 0" "$([[ $m == *'peer="mockpeer"'*' 0'* ]]; echo $?)" "$m
log: $(docker logs spike44-kam1-1 2>&1 | grep dst-down | tail -1)"
docker unpause spike44-mock-1 >/dev/null
sleep 8
m=$(c wget -q -O - http://172.31.44.10:5071/metrics | grep '^kamailio_peer_destination_up' || true)
check "peer back: dst-up sets it to 1" "$([[ $m == *'peer="mockpeer"'*' 1'* ]]; echo $?)" "$m
log: $(docker logs spike44-kam1-1 2>&1 | grep dst-up | tail -1)"

echo
start1=$(started)
check "no Kamailio restarted during the run" "$([[ $start0 == "$start1" ]]; echo $?)" "$start1"

echo
echo "== $pass passed, $fail failed"
if [[ -z ${KEEP:-} ]]; then
  docker rm -f spike44-client >/dev/null
  docker compose down >/dev/null 2>&1
fi
[[ $fail == 0 ]]
