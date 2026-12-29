#!/usr/bin/env bash
# What SRTP toward peers (docs/tls-srtp.md, "What the build checks first") relies on in FreeSWITCH, with the edge's
# own config (make check-freeswitch-srtp): what it answers to each kind of offer, what it offers and takes back on a
# leg toward Kamailio, and what `sofia recover` does with an SRTP leg's key and SSRC.
#   hack/check-freeswitch-srtp.sh <freeswitch image>     (KEEP=1 keeps the containers)
set -euo pipefail
IMAGE="$1"
cd "$(dirname "$0")/.."
net=fso-srtp-test fs=172.30.54.10 ua=172.30.54.30
cleanup() {
  docker rm -f fso-srtp-fs fso-srtp-ua >/dev/null 2>&1 || true
  docker network rm "$net" >/dev/null 2>&1 || true
}
cleanup
work=$(mktemp -d)
trap '[[ -n ${KEEP:-} ]] || cleanup; rm -rf "$work"' EXIT
docker network create --subnet 172.30.54.0/24 "$net" >/dev/null
cli() { docker exec fso-srtp-fs /usr/local/freeswitch/bin/fs_cli -x "$1" 2>/dev/null; }
up() {
  for _ in $(seq 60); do
    cli 'sofia status' | grep -q 'trunks.*RUNNING' && return
    sleep 0.5
  done
  echo "FreeSWITCH did not come up" >&2
  return 1
}
docker run -d --name fso-srtp-fs --network "$net" --ip "$fs" \
  -v "$PWD/sipbench/freeswitch/conf:/usr/local/freeswitch/conf:ro" -e BACKEND_HOST="$ua:5070" -e TRACK_CALLS=true \
  "$IMAGE" freeswitch -nonat -nf -nc -conf /usr/local/freeswitch/conf -log /tmp -db /tmp >/dev/null
up
docker run -d --name fso-srtp-ua --network "$net" --ip "$ua" -v "$PWD/hack:/hack:ro" -v "$work:/work" \
  python:3.13-alpine python /hack/check-freeswitch-srtp.py "$fs" "$ua" /work >/dev/null
while [[ ! -e $work/recover ]]; do
  [[ $(docker inspect -f '{{.State.Running}}' fso-srtp-ua) == true ]] || break
  sleep 0.2
done
if [[ -e $work/recover ]]; then
  docker kill fso-srtp-fs >/dev/null
  docker start fso-srtp-fs >/dev/null
  up
  cli 'sofia recover' >/dev/null
fi
rc=$(docker wait fso-srtp-ua)
docker logs fso-srtp-ua 2>&1
exit "$rc"
