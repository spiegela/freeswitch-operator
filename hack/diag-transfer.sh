#!/usr/bin/env bash
# Throwaway: loops scenarios with SIP captured on the wire and each node's conntrack events, to see where a call goes.
set -uo pipefail
filter=$1 runs=$2
out=diag; mkdir -p "$out"
k() { kubectl --context kind-freeswitch-operator "$@"; }
nodes=$(kind get nodes --name freeswitch-operator)
k get nodes,pods -A -o wide >"$out/start.txt"
sudo tcpdump -i any -n -s 0 -U -w "$out/sip.pcap" 'udp port 5060 or udp port 5080 or udp port 5090 or arp' 2>"$out/tcpdump.err" &
for n in $nodes; do
  docker exec "$n" conntrack -E -p udp -o timestamp,extended 2>&1 | grep --line-buffered -E 'port=(5060|5080|5090) ' >"$out/ct-$n.log" &
done
(while sleep 1; do
  for n in $nodes; do
    { echo "== $(date -u +%T.%N)"; docker exec "$n" sh -c 'conntrack -L -p udp 2>/dev/null | grep -E "port=(5060|5080|5090) "; ip neigh | grep 172.18.255; ip -4 -o addr show eth0'; } >>"$out/state-$n.log" 2>&1
  done
done) &
for ns in telephony metallb-system kube-system freeswitch-operator-system; do
  (while sleep 2; do k -n $ns get pods -o wide --no-headers | sed "s/^/$(date -u +%T) /"; done >>"$out/pods-$ns.txt" 2>&1) &
done
failed=0
for i in $(seq "$runs"); do
  echo "=== run $i of $runs $(date -u +%T)"
  SIPBENCH_REPORT="$out/report-$i.json" hack/kind.sh bench "$filter" 2>&1 | tee "$out/bench-$i.log"
  if [ "${PIPESTATUS[0]}" != 0 ]; then failed=$((failed + 1)); echo "=== run $i FAILED"; fi
  for p in $(k -n telephony get pods -o name | grep -E 'edge-|proxy-|tracer|backend'); do
    k -n telephony logs "$p" --all-containers --timestamps --since=5m >"$out/log-$i-${p#pod/}.txt" 2>&1
  done
  for n in $nodes; do docker exec "$n" iptables-save -t nat >"$out/nat-$i-$n.txt"; done
done
for l in component=speaker k8s-app=kube-proxy; do
  k -n "$([ $l = component=speaker ] && echo metallb-system || echo kube-system)" logs -l "$l" --prefix --timestamps --tail=-1 >"$out/${l#*=}.log" 2>&1
done
sudo pkill tcpdump; sleep 1; sudo chmod a+r "$out"/*.pcap
echo "=== $failed of $runs runs failed"
[ "$failed" = 0 ]
