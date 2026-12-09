#!/usr/bin/env bash
# The #52 spike, kept as the test of our FreeSWITCH patch (make check-freeswitch-transfers): checks FreeSWITCH's transfer behaviour that docs/transfers.md took from reading its source.
# Two FreeSWITCH containers (freeswitch:dev, sipbench's config with the spike's dialplans) and one container running
# the spike's user agent (the caller, the backend, the target and the peer), on a network of their own.
#   hack/spike-52/run.sh            # all checks; output also in results/run.txt
#   SPIKE_VERBOSE=1 hack/spike-52/run.sh
# The edge checks run against the spike's context and the edge's own transfers context (sipbench's transfers.xml, or
# EDGE_TRANSFERS), with targets ringing 4 s.
set -uo pipefail
EDGE_TRANSFERS=$(realpath "${EDGE_TRANSFERS:-$(dirname "$0")/../../sipbench/freeswitch/conf/dialplan/transfers.xml}")
cd "$(dirname "$0")"
NET=spike52 FS1=172.31.52.10 FS2=172.31.52.11 UA=172.31.52.30
IMAGE=${FREESWITCH_IMAGE:-freeswitch:dev}
mkdir -p results .work
exec > >(tee results/run.txt) 2>&1

cleanup() { docker rm -f spike52-fs1 spike52-fs2 spike52-ua >/dev/null 2>&1; docker network rm $NET >/dev/null 2>&1; }
trap cleanup EXIT
cleanup

rm -rf .work/conf && cp -R ../../sipbench/freeswitch/conf .work/conf && cp dialplan/*.xml .work/conf/dialplan/ &&
  cp "$EDGE_TRANSFERS" .work/conf/dialplan/edge-transfers.xml && echo ring=4 >.work/conf/spike-transfers
(cd ua && CGO_ENABLED=0 GOOS=linux GOARCH=$(go env GOARCH) go build -tags spike -o ../.work/ua .) || exit 1

docker network create --subnet 172.31.52.0/24 $NET >/dev/null
for n in 1 2; do
  ip=$FS1; [[ $n == 2 ]] && ip=$FS2
  docker run -d --name spike52-fs$n --network $NET --ip $ip -v "$PWD/.work/conf:/usr/local/freeswitch/conf:ro" \
    -e BACKEND_HOST=$UA:5070 -e TRANSFER_HOST=$UA:5090 -e RING_TIMEOUT=6 \
    -e FS_TRANSFERS_FILE=/usr/local/freeswitch/conf/spike-transfers -e TRANSFER_RING_SECONDS=4 \
    "$IMAGE" freeswitch -nonat -nf -nc -conf /usr/local/freeswitch/conf -log /tmp -db /tmp >/dev/null
done
for n in 1 2; do
  for _ in $(seq 60); do
    docker exec spike52-fs$n /usr/local/freeswitch/bin/fs_cli -x 'sofia status' 2>/dev/null | grep -q 'backend.*RUNNING' && break
    sleep 1
  done
done
echo "FreeSWITCH: $(docker exec spike52-fs1 /usr/local/freeswitch/bin/fs_cli -x version)"

docker run --rm --name spike52-ua --network $NET --ip $UA -e SPIKE_VERBOSE="${SPIKE_VERBOSE:-}" \
  -v "$PWD/.work/ua:/ua:ro" --entrypoint /ua sipbench:dev $FS1 $FS2 $UA
rc=$?
exit $rc
