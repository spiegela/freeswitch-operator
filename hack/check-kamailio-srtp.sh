#!/usr/bin/env bash
# Functional check of SRTP at the edge (make check-kamailio-srtp): Kamailio in the pinned image, with the one-set config
# make check-kamailio-cfg renders and the tables it writes for checkSRTP() (in
# internal/controller/kamailio_srtp_test.go), between a FreeSWITCH node (.31) and three Peers, one for each
# spec.media.encryption: required (.41), optional (.42) and none (.43). check-kamailio-srtp.py plays them all, from one
# container with their addresses, and says what each offer and answer became. The Peers use UDP here: TLS is
# check-kamailio-cfg's and the bench's.
#   hack/check-kamailio-srtp.sh <rendered config dir> <kamailio image>
set -euo pipefail
CFG_DIR="$1"
IMAGE="$2"
net=fso-srtp-kam-test
here=$(cd "$(dirname "$0")" && pwd)
cleanup() {
  docker rm -f fso-srtp-kam >/dev/null 2>&1 || true
  docker network rm "$net" >/dev/null 2>&1 || true
  rm -rf "${work:-}"
}
trap "${KEEP:+:} cleanup" EXIT
cleanup
work=$(mktemp -d)
docker network create --subnet 172.30.55.0/24 "$net" >/dev/null
cp -r "$CFG_DIR/tables-srtp" "$work/t"
{ printf '1 sip:172.30.55.31:5060 0 0\n'; cat "$CFG_DIR/tables-srtp/dispatcher.list"; } >"$work/t/dispatcher.list"
docker run -d --name fso-srtp-kam --network "$net" --ip 172.30.55.10 -e KAMAILIO_RPC_TOKEN=tok \
  -v "$CFG_DIR:/cfg:ro" -v "$work/t:/cfg/tables:ro" -v "$work/t:/etc/freeswitch-operator/dispatcher:ro" \
  "$IMAGE" -m 128 -M 16 -f /cfg/one-set.cfg -A PUBLIC_ADDR=172.30.55.10 -A PRIVATE_ADDR=172.30.55.10 >/dev/null
sip_port=$(sed -n "s/^#!define SIP_PORT //p" "$CFG_DIR/one-set.cfg")
metrics_port=$(sed -n "s/^#!define METRICS_PORT //p" "$CFG_DIR/one-set.cfg")
sleep 2
rc=0
docker run --rm --network "$net" --ip 172.30.55.31 --cap-add NET_ADMIN -v "$here/check-kamailio-srtp.py:/p.py:ro" python:3.13-alpine \
  sh -c "for n in 41 42 43; do ip addr add 172.30.55.\$n/24 dev eth0; done; python3 -u /p.py 172.30.55.10 $sip_port $metrics_port" || rc=1
if ! docker logs fso-srtp-kam 2>&1 | awk '/ERROR|CRITICAL/ { print "  kamailio: " $0; bad = 1 } END { exit bad }'; then
  echo "  FAIL: Kamailio logged errors"
  rc=1
fi
[[ $rc == 0 ]] && echo "check-kamailio-srtp: ok"
exit $rc
