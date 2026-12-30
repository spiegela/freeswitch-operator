#!/usr/bin/env bash
# Functional check of who Kamailio takes requests from (make check-kamailio-trust): Kamailio in the edge's image, with
# a config make check-kamailio-cfg renders and the permissions address tables it writes beside them, and a client on
# a Docker network that sends it an OPTIONS keepalive. Any answer (503: there is no FreeSWITCH node) means the source
# was taken; silence and one log line, that it was dropped.
#   open      no peers: the table holds every address, untagged, and the client is answered
#   refused   every Peer refused (minimumEncryption): the table is empty, live and after a restart, and the client is
#             dropped
#   peers     Peers on documentation ranges only: the client is dropped
#   reload    the same Kamailio, after a row for the client's network and permissions.addressReload: answered, with
#             no restart
#   admitted  Peers elsewhere, but the operator admitted the client over JSON-RPC (a FreeSWITCH node ahead of the
#             dispatcher list): it is taken for a node, whose call to nowhere is refused (403 No Route)
#   shared    two Peers share the client's network, one told by X-Tenant: a and one by called numbers starting
#             +1555: an INVITE that meets neither rule gets 403, and one that meets either goes on (to 503 here)
#   hack/check-kamailio-trust.sh <rendered config dir> <kamailio image>
set -euo pipefail
CFG_DIR="$1"
IMAGE="$2"
work=$(mktemp -d)
net=fso-trust-test
docker network rm "$net" >/dev/null 2>&1 || true
docker network create --subnet 172.30.0.0/24 "$net" >/dev/null
rpc_port=$(sed -n "s/^#!define RPC_PORT //p" "$CFG_DIR/two-sets.cfg")
msg='OPTIONS sip:172.30.0.10 SIP/2.0\r\nVia: SIP/2.0/UDP 172.30.0.20:5099;branch=z9hG4bK-trust-%s\r\nFrom: <sip:t@172.30.0.20>;tag=1\r\nTo: <sip:172.30.0.10>\r\nCall-ID: trust-%s\r\nCSeq: 1 OPTIONS\r\nMax-Forwards: 70\r\nContent-Length: 0\r\n\r\n'
rpc() {
  docker run --rm --network "$net" busybox:1.37 wget -q -O - --header 'Authorization: Bearer tok' \
    --post-data "{\"jsonrpc\":\"2.0\",\"method\":\"$1\",\"params\":${2:-[]},\"id\":1}" "http://172.30.0.10:$rpc_port/RPC"
}
start() { # tables dir
  docker run -d --rm --name fso-kam --network "$net" --ip 172.30.0.10 -e KAMAILIO_RPC_TOKEN=tok \
    -v "$CFG_DIR:/cfg:ro" -v "$1:/cfg/tables:ro" -v "$1:/etc/freeswitch-operator/dispatcher:ro" \
    "$IMAGE" -m 128 -M 16 -f /cfg/two-sets.cfg -A PUBLIC_ADDR=172.30.0.10 -A PRIVATE_ADDR=172.30.0.10 >/dev/null
  sleep 3
}
ask() { # case: prints the first line of the reply, or nothing
  # shellcheck disable=SC2059
  docker run --rm --network "$net" --ip 172.30.0.20 busybox:1.37 \
    sh -c "printf '$(printf "$msg" "$1" "$1")' | nc -u -w 3 -p 5099 172.30.0.10 5060" 2>/dev/null | head -1 | tr -d '\r' || true
}
invite() { # case user [header line]: prints the first line of the reply that isn't 100 Trying, or nothing
  local m
  m=$(printf 'INVITE sip:%s@172.30.0.10 SIP/2.0\r\nVia: SIP/2.0/UDP 172.30.0.20:5099;branch=z9hG4bK-trust-%s\r\nFrom: <sip:t@172.30.0.20>;tag=1\r\nTo: <sip:%s@172.30.0.10>\r\nCall-ID: trust-%s\r\nCSeq: 1 INVITE\r\nContact: <sip:t@172.30.0.20:5099>\r\n%sMax-Forwards: 70\r\nContent-Length: 0\r\n\r\n' \
    "$2" "$1" "$2" "$1" "${3:+$3\r\n}")
  docker run --rm --network "$net" --ip 172.30.0.20 busybox:1.37 \
    sh -c "printf '$m' | nc -u -w 3 -p 5099 172.30.0.10 5060" 2>/dev/null | tr -d '\r' | grep '^SIP/2.0' | grep -v '^SIP/2.0 100' | head -1 || true
}
rc=0
verdict() { # case want(answered|dropped) reply
  local logs
  logs=$(docker logs fso-kam 2>&1 | grep -c "dropped OPTIONS from untrusted 172.30.0.20" || true)
  echo "$1: reply='${3:-<none>}' drop-log-lines=$logs"
  if [[ $2 == dropped ]]; then [[ -z $3 && $logs -ge 1 ]] || rc=1
  else [[ $3 == "SIP/2.0 503"* ]] || rc=1; fi
}

cp -r "$CFG_DIR/tables-open" "$work/open"
start "$work/open"
verdict open answered "$(ask open)"
sleep 1
cp "$CFG_DIR/tables-refused/address" "$work/address.new"
mv "$work/address.new" "$work/open/address"
rpc permissions.addressReload >/dev/null || rc=1
verdict refused-live dropped "$(ask refused-live)"
docker stop fso-kam >/dev/null

cp -r "$CFG_DIR/tables-refused" "$work/refused"
start "$work/refused"
verdict refused dropped "$(ask refused)"
docker stop fso-kam >/dev/null

cp -r "$CFG_DIR/tables" "$work/peers"
start "$work/peers"
verdict peers dropped "$(ask peers)"
# As the kubelet does: a new file in place of the old, with a new modification time (db_mode 1 re-reads on that).
sleep 1
{ cat "$work/peers/address"; printf '9:1:172.30.0.0:24:0:bench\n'; } >"$work/address.new"
mv "$work/address.new" "$work/peers/address"
reload=$(rpc permissions.addressReload | tr -d ' \n\t')
[[ $reload == *'Reload OK'* || $reload == *'ReloadOK'* ]] || { echo "reload: $reload"; rc=1; }
verdict reload answered "$(ask reload)"
docker stop fso-kam >/dev/null

cp "$CFG_DIR/tables/address" "$work/peers/address"
start "$work/peers"
rpc htable.seti '["admitted","172.30.0.20",1]' >/dev/null || echo "admitted: htable.seti failed"
reply=$(ask admitted)
echo "admitted: reply='$reply'"
[[ $reply == "SIP/2.0 403 No Route" ]] || rc=1  # a node's call to nowhere: a peer's would get 503, with no node up
docker stop fso-kam >/dev/null

cp -r "$CFG_DIR/tables-shared" "$work/shared"
start "$work/shared"
for c in "unmatched 2000" "header 2000 X-Tenant: a" "number +15551234"; do
  set -- $c
  reply=$(invite "shared-$1" "$2" "${*:3}")
  echo "shared $1: reply='${reply:-<none>}'"
  if [[ $1 == unmatched ]]; then [[ $reply == "SIP/2.0 403"* ]] || rc=1
  else [[ -n $reply && $reply != "SIP/2.0 403"* ]] || rc=1; fi
done
docker stop fso-kam >/dev/null

docker network rm "$net" >/dev/null
rm -r "$work"
[[ $rc == 0 ]] && echo "source check: ok" || echo "source check: FAILED"
exit $rc
