#!/usr/bin/env bash
# THROWAWAY (#44 spike): the kind half. One Kamailio pod (the spike config) in its own namespace, its db_text
# directory a projected volume: the non-secret tables from a ConfigMap, the credential tables (cred, uacreg) from a
# Secret, with the version table among the ConfigMap's. The check edits the ConfigMap and the Secret, waits for the
# kubelet to update the files in place, and shows that a reload over JSON-RPC picks the change up with no restart.
# Nothing in the telephony namespace is touched.
#   hack/spike-44/kind.sh           # output also in results/kind.txt; KEEP=1 leaves the namespace
set -uo pipefail
cd "$(dirname "$0")"
K="kubectl --context ${KUBE_CONTEXT:-kind-freeswitch-operator} -n spike-44"
IMAGE=${KAMAILIO_IMAGE:-ghcr.io/kamailio/kamailio-ci:6.0-alpine@sha256:b3f60a1d3f3dd0602cb750859c2ac1458ae4159d0678ab31b22f6c598f8eca9f}
mkdir -p results
exec > >(tee results/kind.txt) 2>&1

pass=0 fail=0
check() {
  if [[ $2 == 0 ]]; then echo "PASS  $1"; pass=$((pass + 1)); else echo "FAIL  $1"; fail=$((fail + 1)); fi
  [[ -n ${3:-} ]] && sed 's/^/      /' <<<"$3"
}
x() { $K exec spike44 -- "$@"; }
rpc() { x wget -q -O - --post-data "{\"jsonrpc\":\"2.0\",\"method\":\"$1\",\"params\":${2:-[]},\"id\":1}" http://127.0.0.1:5071/RPC; }
whoami() { # an OPTIONS from the pod to itself, so its source is 127.0.0.1
  x sh -c "printf 'OPTIONS sip:whoami@127.0.0.1 SIP/2.0\r\nVia: SIP/2.0/UDP 127.0.0.1:5099;branch=z9hG4bK-k\$RANDOM\r\nMax-Forwards: 70\r\nFrom: <sip:k@127.0.0.1>;tag=k\r\nTo: <sip:whoami@127.0.0.1>\r\nCall-ID: k-\$RANDOM\r\nCSeq: 1 OPTIONS\r\nContent-Length: 0\r\n\r\n' | nc -u -w 2 -p 5099 127.0.0.1 5060" |
    tr -d '\r' | grep -E '^(SIP/2.0|X-Edge-Peer)' | paste -sd' ' -
}
wait_file() { # file pattern: seconds until the pod's file shows pattern
  local t0=$SECONDS
  until x grep -q "$2" "/dbtext/$1" 2>/dev/null; do
    (( SECONDS - t0 > 180 )) && { echo "timeout"; return 1; }
    sleep 2
  done
  echo $((SECONDS - t0))
}

echo "== setup"
$K delete pod spike44 --ignore-not-found --wait >/dev/null 2>&1
kubectl --context "${KUBE_CONTEXT:-kind-freeswitch-operator}" create namespace spike-44 --dry-run=client -o yaml |
  kubectl --context "${KUBE_CONTEXT:-kind-freeswitch-operator}" apply -f - >/dev/null
$K create configmap spike44-cfg --from-file=kamailio.cfg --dry-run=client -o yaml | $K apply -f - >/dev/null
$K create configmap spike44-tables --from-file=tables/version --from-file=tables/address --from-file=tables/dialplan \
  --from-file=tables/peer --from-file=tables/dispatcher.list --dry-run=client -o yaml | $K apply -f - >/dev/null
# Every row ends in a newline: db_text silently ignores a last row without one.
w=$(mktemp -d); trap 'rm -r "$w"' EXIT
{ cat tables/cred; printf '1:mockpeer\\:\\:password:0:0:first:0\n'; } >"$w/cred"
$K create secret generic spike44-creds --from-file="$w/cred" --from-file=tables/uacreg --dry-run=client -o yaml |
  $K apply -f - >/dev/null
$K apply -f - >/dev/null <<EOF
apiVersion: v1
kind: Pod
metadata: {name: spike44}
spec:
  nodeSelector: {node-role.example.com/sip-proxy: "true"}
  containers:
  - name: kamailio
    image: $IMAGE
    args: ["-m", "64", "-M", "16", "-f", "/etc/kamailio/kamailio.cfg", "-A", "CONTACT_ADDR=\"\$(POD_IP):5060\""]
    env: [{name: POD_IP, valueFrom: {fieldRef: {fieldPath: status.podIP}}}]
    volumeMounts:
    - {name: cfg, mountPath: /etc/kamailio}
    - {name: dbtext, mountPath: /dbtext}
  volumes:
  - name: cfg
    configMap: {name: spike44-cfg}
  - name: dbtext
    projected:
      sources:
      - configMap: {name: spike44-tables}
      - secret: {name: spike44-creds}
EOF
$K wait --for=condition=Ready pod/spike44 --timeout=120s >/dev/null || { $K describe pod spike44; $K logs spike44; exit 1; }
sleep 3
echo "/dbtext in the pod:"
x ls -la /dbtext | sed 's/^/      /'

echo
echo "== 3a. db_text from a projected volume (ConfigMap + Secret in one directory, with version)"
r=$(whoami)
check "loads: 127.0.0.1 isn't in the address table yet (403)" "$([[ $r == "SIP/2.0 403"* ]]; echo $?)" "$r"
r=$(rpc htable.get '["cred","mockpeer::password"]' | tr -d ' \n\t')
check "the Secret's cred table loaded into htable cred" "$([[ $r == *'"value":"first"'* ]]; echo $?)" "$r"

{ cat tables/address; printf '1:1:127.0.0.1:32:0:kind-peer\n'; } >"$w/address"
$K create configmap spike44-tables --from-file=tables/version --from-file="$w/address" --from-file=tables/dialplan \
  --from-file=tables/peer --from-file=tables/dispatcher.list --dry-run=client -o yaml | $K apply -f - >/dev/null
s=$(wait_file address kind-peer)
check "ConfigMap edit: the kubelet updated the file in place" "$([[ $s != timeout ]]; echo $?)" "after ${s}s"
r=$(whoami)
check "before a reload, Kamailio still answers from the old table (403)" "$([[ $r == "SIP/2.0 403"* ]]; echo $?)" "$r"
rpc permissions.addressReload >/dev/null
r=$(whoami)
check "after permissions.addressReload: 127.0.0.1 is kind-peer" "$([[ $r == "SIP/2.0 200"*"X-Edge-Peer: kind-peer"* ]]; echo $?)" "$r"

{ cat tables/cred; printf '1:mockpeer\\:\\:password:0:0:second:0\n'; } >"$w/cred"
{ cat tables/uacreg; printf '1:reg1:+15550100:192.0.2.1:+15550100:192.0.2.1:r:u:p::sip\\:192.0.2.1\\:5060:60:1:0::\n'; } >"$w/uacreg"
$K create secret generic spike44-creds --from-file="$w/cred" --from-file="$w/uacreg" --dry-run=client -o yaml |
  $K apply -f - >/dev/null
s=$(wait_file cred second)
check "Secret edit: the kubelet updated the files in place" "$([[ $s != timeout ]]; echo $?)" "after ${s}s"
rpc htable.reload '["cred"]' >/dev/null
r=$(rpc htable.get '["cred","mockpeer::password"]' | tr -d ' \n\t')
check "after htable.reload cred: the new password" "$([[ $r == *'"value":"second"'* ]]; echo $?)" "$r"
rpc uac.reg_reload >/dev/null
r=$(rpc uac.reg_info '["l_uuid","reg1"]' | jq -c '.result | {l_uuid, r_domain, flags}')
check "after uac.reg_reload: the Secret's uacreg row (flags 1: disabled)" "$([[ $r == *'"l_uuid":"reg1"'* ]]; echo $?)" "$r"

echo
r=$($K get pod spike44 -o jsonpath='{.status.containerStatuses[0].restartCount}')
check "the pod never restarted" "$([[ $r == 0 ]]; echo $?)" "restartCount $r"
x ls -la /dbtext | sed 's/^/      /'
echo "== $pass passed, $fail failed"
[[ -z ${KEEP:-} ]] && kubectl --context "${KUBE_CONTEXT:-kind-freeswitch-operator}" delete namespace spike-44 --wait=false >/dev/null
[[ $fail == 0 ]]
