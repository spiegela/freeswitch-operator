#!/bin/sh
# Usage: kamailio-acl.sh [backend]
# Prints the nodes of acl.conf.xml's "kamailio" list, which the trunks profile applies to inbound requests; with
# "backend", of its "backend" list, which the backend profile applies (who may place calls through the fleet).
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
node() { printf '<node type="allow" cidr="%s"/>\n' "$1"; }
if [ -z "$f" ]; then
  for c in 10.0.0.0/8 172.16.0.0/12 192.168.0.0/16 127.0.0.0/8; do node "$c"; done
  exit 0
fi
node 127.0.0.0/8
for a in $self $(cat "$f" 2>/dev/null); do
  case "$a" in
    *[!0-9A-Fa-f.:/]*) ;;         # not an address ("none")
    */*) node "$a" ;;
    *:*) node "$a/128" ;;
    *.*) node "$a/32" ;;
  esac
done
