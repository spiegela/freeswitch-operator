#!/usr/bin/env bash
# Functional check of the name Kamailio gives FreeSWITCH (make check-kamailio-name): Kamailio in the pinned image,
# with a bind address of its own (peers on one Docker network, the FreeSWITCH nodes on another) and the bind
# address's name on the nodes' side, as start.sh runs it. A node stand-in sends it a new request toward a peer, then
# an in-dialog one routed to that name. The peer must get both: the first with the address's name in its
# Record-Route (so the dialog's route back runs through the name, not the node's address), the second with the route
# set consumed (Kamailio took the name as its own). Then another pod takes the bind address over (a standby after a
# takeover) and must take the in-dialog request as its own too. Last, Kamailio restarts without the bind address
# (one listener, which advertises nothing to the nodes), and a request routed to its pod name, as dialogs recorded
# before the address's name were, must still be taken as its own: the pod name stays an alias.
#   hack/check-kamailio-name.sh <rendered config dir> <kamailio image>
# KEEP=1 leaves the containers and networks behind, to look at.
set -euo pipefail
CFG_DIR="$1"
IMAGE="$2"
work=""
peers=fso-name-peers
nodes=fso-name-nodes
# In namespace "default", one of Kamailio's config keywords: the name must reach it as a string.
name=proxy-kamailio-0.proxy-kamailio-route.default.svc.cluster.local
other=proxy-kamailio-1.proxy-kamailio-route.default.svc.cluster.local
bname=172-30-0-10.proxy-kamailio-route.default.svc.cluster.local
public=203.0.113.10
# The port the rendered config listens on.
port=$(sed -n "s/^#!define SIP_PORT //p" "$CFG_DIR/one-set.cfg")
cleanup() {
  docker rm -f fso-kam fso-peer >/dev/null 2>&1 || true
  docker network rm "$peers" "$nodes" >/dev/null 2>&1 || true
  [ -z "$work" ] || rm -rf "$work"
}
[ -n "${KEEP:-}" ] || trap cleanup EXIT
cleanup
work=$(mktemp -d)
docker network create --subnet 172.30.0.0/24 "$peers" >/dev/null
docker network create --subnet 172.31.0.0/24 "$nodes" >/dev/null
# The peer is the Peer "peer" (set 100), which an inbound rule sends calls to: only such a call, or one an outbound
# rule allows, leaves for a peer.
cp -r "$CFG_DIR/tables-destinations" "$work/t"
printf '1 sip:172.31.0.20:5060 8 0 duid=edge-0\n100 sip:172.30.0.30:5060 0 1 duid=peer-0;sockname=public\n' > "$work/t/dispatcher.list"
cat > "$work/t/peer" <<'TABLE'
id(int,auto) key_name(string) key_type(int) value_type(int) key_value(string) expires(int)
1:set\:\:peer:0:0:100:0
TABLE
cat > "$work/t/route" <<'TABLE'
id(int,auto) key_name(string) key_type(int) value_type(int) key_value(string) expires(int)
1:r\:\:name/to-peer\:\:p\:\:0:0:0:peer:0
TABLE

# Kamailio: the bind address on the peers' network, the pod's own address and name (a network alias, which Docker's
# DNS answers) on the nodes'. Its arguments past the image are start.sh's.
kamailio() {
  docker rm -f fso-kam >/dev/null 2>&1 || true
  docker create --name fso-kam --network "$peers" --ip 172.30.0.10 \
    -v "$CFG_DIR:/cfg:ro" -v "$work/t:/cfg/tables:ro" -v "$work/t:/etc/freeswitch-operator/dispatcher:ro" \
    "$IMAGE" -m 128 -M 16 -f /cfg/one-set.cfg -A PUBLIC_ADDR=$public -A PRIVATE_ADDR=172.31.0.10 "$@" >/dev/null
  docker network connect --ip 172.31.0.10 --alias "$name" --alias "$bname" "$nodes" fso-kam
  docker start fso-kam >/dev/null
}
# The peer prints whatever Kamailio sends it (one sender: busybox's nc keeps to the first; its stdin stays open).
# It listens until it is stopped (peer_got), with a minute's bound for a stuck run.
peer() {
  docker rm -f fso-peer >/dev/null 2>&1 || true
  docker run -d --name fso-peer --network "$peers" --ip 172.30.0.30 busybox:1.37 \
    sh -c 'sleep 60 | timeout 60 nc -u -l -p 5060' >/dev/null
}
# Gives Kamailio a moment to relay the last request, stops the peer and prints what it got.
peer_got() {
  sleep 1
  docker kill fso-peer >/dev/null 2>&1 || true
  docker wait fso-peer >/dev/null
  docker logs fso-peer 2>&1 | tr -d '\r'
}
kamailio -A BIND_ADDR=172.30.0.10 -A "PRIVATE_NAME=\"$name\"" -A "BIND_NAME=\"$bname\""
peer
sleep 3

send() {
  docker run --rm --network "$nodes" --ip 172.31.0.20 busybox:1.37 \
    sh -c "printf '$1' | nc -u -w 1 -p 5060 172.31.0.10 $port" >/dev/null 2>&1 || true
}
hdrs='From: <sip:edge@172.31.0.20>;tag=f1\r\nCall-ID: name-1\r\nMax-Forwards: 70\r\nContact: <sip:edge@172.31.0.20:5060>\r\n'
# A new request from a node: Kamailio records its route on both sides.
send "INVITE sip:peer@peer SIP/2.0\r\nVia: SIP/2.0/UDP 172.31.0.20:5060;branch=z9hG4bK-name-1\r\n${hdrs}To: <sip:peer@peer>\r\nX-Edge-Route: name/to-peer\r\nCSeq: 1 INVITE\r\nContent-Length: 0\r\n\r\n"
# In the dialog, the route set that Record-Route left (through $2), as a node that recovered the call sends it.
bye() {
  send "BYE sip:peer@172.30.0.30:5060 SIP/2.0\r\nVia: SIP/2.0/UDP 172.31.0.20:5060;branch=z9hG4bK-name-$1\r\nRoute: <sip:$2:$port;lr;r2=on>,<sip:$public:$port;lr;r2=on>\r\n${hdrs}To: <sip:peer@172.30.0.30>;tag=t1\r\nCSeq: $1 BYE\r\nContent-Length: 0\r\n\r\n"
}
bye 2 "$bname"
got=$(peer_got)
invite=$(printf '%s\n' "$got" | sed -n '/^INVITE /,/^$/p')
bye=$(printf '%s\n' "$got" | sed -n '/^BYE /,/^$/p')
rc=0
if printf '%s\n' "$invite" | grep -q "^Record-Route: <sip:$bname:$port;[^>]*lr" &&
  printf '%s\n' "$invite" | grep -q "^Record-Route: <sip:$public:$port;[^>]*lr"; then
  echo "new request: Record-Route names $bname: ok"
else
  echo "new request: no Record-Route through $bname and $public; the peer got:"; printf '%s\n' "${invite:-<nothing>}"; rc=1
fi
if [[ -n $bye ]] && ! printf '%s\n' "$bye" | grep -q '^Route:'; then
  echo "in-dialog request routed to $bname: relayed, route set consumed: ok"
else
  echo "in-dialog request routed to $bname: not relayed as Kamailio's own; the peer got:"; printf '%s\n' "${bye:-<nothing>}"; rc=1
fi
if [[ $rc != 0 ]]; then echo "Kamailio's log:"; docker logs fso-kam 2>&1 | tail -n 30; fi

# Another pod takes the bind address over, as a standby does after a takeover: the address's name is its own.
kamailio -A BIND_ADDR=172.30.0.10 -A "PRIVATE_NAME=\"$other\"" -A "BIND_NAME=\"$bname\""
peer
sleep 3
bye 4 "$bname"
bye=$(peer_got | sed -n '/^BYE /,/^$/p')
if [[ -n $bye ]] && ! printf '%s\n' "$bye" | grep -q '^Route:'; then
  echo "after a takeover by another pod, in-dialog request routed to $bname: relayed, route set consumed: ok"
else
  echo "after a takeover by another pod, in-dialog request routed to $bname: not taken as Kamailio's own; the peer got:"
  printf '%s\n' "${bye:-<nothing>}"; echo "Kamailio's log:"; docker logs fso-kam 2>&1 | tail -n 30; rc=1
fi

# Restarted without the bind address: one listener, nothing advertised to the nodes, the name still Kamailio's own.
kamailio -A "PRIVATE_NAME=\"$name\""
peer
sleep 3
bye 3 "$name"
bye=$(peer_got | sed -n '/^BYE /,/^$/p')
if [[ -n $bye ]] && ! printf '%s\n' "$bye" | grep -q '^Route:'; then
  echo "after a restart without the bind address, in-dialog request routed to $name: relayed, route set consumed: ok"
else
  echo "after a restart without the bind address, in-dialog request routed to $name: not taken as Kamailio's own; the peer got:"
  printf '%s\n' "${bye:-<nothing>}"; echo "Kamailio's log:"; docker logs fso-kam 2>&1 | tail -n 30; rc=1
fi
[[ $rc == 0 ]] && echo "route name functional check: ok" || echo "route name functional check: FAILED"
exit $rc
