#!/bin/sh
# Usage: kamailio-acl.sh [backend | nodes]
# Prints the nodes of acl.conf.xml's "kamailio" list, which the trunks profile applies to inbound requests; with
# "backend", of its "backend" list, which the backend profile applies (who may place calls through the fleet); with
# "nodes", of its "fleet-nodes" list, which that profile admits too (the fleet's own nodes, for an attended transfer
# across two of them; the backend context refuses anything else from them), from FS_TRANSFERS_FILE's nodes= line.
# On a cluster the operator lists the addresses, one per line, in FS_KAMAILIO_SOURCES_FILE (Kamailio's) or
# FS_BACKEND_SOURCES_FILE (spec.backends', CIDRs among them), from its downward-API volume; the list admits those,
# loopback, and for Kamailio this node, and readiness reloads it when the file changes. Without the file (compose)
# it admits the bench network.
f="${FS_KAMAILIO_SOURCES_FILE:-}"
self="${HOST_IP:-}"
if [ "$1" = backend ]; then
  f="${FS_BACKEND_SOURCES_FILE:-}"
  self=
fi
if [ "$1" = nodes ]; then
  f=
  list=$(sed -n 's/^nodes=//p' "${FS_TRANSFERS_FILE:-/etc/freeswitch-operator/podinfo/transfers}" 2>/dev/null)
  self=
fi
node() { printf '<node type="allow" cidr="%s"/>\n' "$1"; }
if [ "$1" != nodes ] && [ -z "$f" ]; then
  for c in 10.0.0.0/8 172.16.0.0/12 192.168.0.0/16 127.0.0.0/8; do node "$c"; done
  exit 0
fi
[ "$1" = nodes ] || node 127.0.0.0/8
[ -z "$f" ] || list=$(cat "$f" 2>/dev/null)
for a in $self $list; do
  case "$a" in
    *[!0-9A-Fa-f.:/]*) ;;         # not an address ("none")
    */*) node "$a" ;;
    *:*) node "$a/128" ;;
    *.*) node "$a/32" ;;
  esac
done
