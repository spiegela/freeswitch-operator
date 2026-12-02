#!/bin/sh
# Prints the nodes of acl.conf.xml's "kamailio" list, which the trunks profile applies to inbound requests.
# On a cluster the operator lists the addresses Kamailio sends from, one per line, in FS_KAMAILIO_SOURCES_FILE
# (its downward-API volume); the list admits those, this node and loopback, and readiness reloads it when it
# changes. Without that file (compose) it admits the bench network.
f="${FS_KAMAILIO_SOURCES_FILE:-}"
node() { printf '<node type="allow" cidr="%s"/>\n' "$1"; }
if [ -z "$f" ]; then
  for c in 10.0.0.0/8 172.16.0.0/12 192.168.0.0/16 127.0.0.0/8; do node "$c"; done
  exit 0
fi
node 127.0.0.0/8
for a in ${HOST_IP:-} $(cat "$f" 2>/dev/null); do
  case "$a" in
    *[!0-9A-Fa-f.:]*) ;;          # not an address ("none")
    *:*) node "$a/128" ;;
    *.*) node "$a/32" ;;
  esac
done
