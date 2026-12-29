#!/usr/bin/env bash
# Whole calls with SRTP through the edge (make check-srtp-call): Kamailio with the tls config make check-kamailio-cfg
# renders and the tables it writes for writeSRTPCall() (internal/controller/kamailio_srtp_test.go), FreeSWITCH with the
# edge's own config, and sipbench/cmd/srtpcall as two TLS peers (spec.media.encryption Required and Optional) and the
# backend. Calls from the first peer and to both: tones heard both ways, over SRTP with the first, and the BYE arrives; a
# plain offer from the first gets 488.
#   hack/check-srtp-call.sh <rendered config dir> <kamailio image> <freeswitch image>     (KEEP=1 keeps the containers)
set -euo pipefail
CFG_DIR="$1" KAMAILIO="$2" FREESWITCH="$3"
cd "$(dirname "$0")/.."
net=fso-srtp-call kam=172.30.56.10 fs=172.30.56.20
cleanup() {
  docker rm -f fso-call-kam fso-call-fs fso-call-ends >/dev/null 2>&1 || true
  docker network rm "$net" >/dev/null 2>&1 || true
}
cleanup
work=$(mktemp -d)
trap '[[ -n ${KEEP:-} ]] || cleanup; rm -rf "$work"' EXIT
(cd sipbench && CGO_ENABLED=0 GOOS=linux go build -o "$work/srtpcall" ./cmd/srtpcall)
mkdir "$work/podinfo"
echo "$kam:5060" >"$work/podinfo/kamailio-address"
docker network create --subnet 172.30.56.0/24 "$net" >/dev/null
docker run -d --name fso-call-kam --network "$net" --ip "$kam" -e KAMAILIO_RPC_TOKEN=tok \
  -v "$CFG_DIR:/cfg:ro" -v "$CFG_DIR/tables-srtp-call:/cfg/tables:ro" -v "$CFG_DIR/tables-srtp-call:/etc/freeswitch-operator/dispatcher:ro" \
  "$KAMAILIO" -m 128 -M 16 -f /cfg/tls.cfg -A PUBLIC_ADDR="$kam" -A PRIVATE_ADDR="$kam" >/dev/null
docker run -d --name fso-call-fs --network "$net" --ip "$fs" -v "$work/podinfo:/etc/freeswitch-operator/podinfo:ro" \
  -v "$PWD/sipbench/freeswitch/conf:/usr/local/freeswitch/conf:ro" -e BACKEND_HOST=172.30.56.32:5070 \
  "$FREESWITCH" freeswitch -nonat -nf -nc -conf /usr/local/freeswitch/conf -log /tmp -db /tmp >/dev/null
for _ in $(seq 60); do
  docker exec fso-call-fs /usr/local/freeswitch/bin/fs_cli -x 'sofia status' 2>/dev/null | grep -q 'trunks.*RUNNING' && break
  sleep 0.5
done
docker run --name fso-call-ends --network "$net" --ip 172.30.56.30 --cap-add NET_ADMIN --add-host "sbc.example.test:$kam" -v "$work/srtpcall:/srtpcall:ro" \
  -v "$CFG_DIR/tables-srtp-call:/tables:ro" busybox:1.37 sh -c '
    for n in 31 32; do ip addr add 172.30.56.$n/24 dev eth0; done; exec /srtpcall'
echo "check-srtp-call: ok"
