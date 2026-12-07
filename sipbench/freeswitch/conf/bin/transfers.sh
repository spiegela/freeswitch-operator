#!/bin/sh
# Usage: transfers.sh ring | notify | hosts-re [OWN_ADDRESS]
# The FreeswitchCluster's spec.transfers, from the file the operator writes on each pod (FS_TRANSFERS_FILE, else
# /etc/freeswitch-operator/podinfo/transfers), lines of name=value: ring, notify (seconds) and hosts (space
# separated). Without the file: 30 s, 10 s and no hosts. hosts-re prints the Refer-To hosts that are the edge's own
# as a regular expression's alternatives: OWN_ADDRESS, the pod's external address, the Kamailio it sends to, and
# spec.transfers.hosts. Used by vars.xml.
f="${FS_TRANSFERS_FILE:-/etc/freeswitch-operator/podinfo/transfers}"
dir=$(dirname "$0")
get() { [ -s "$f" ] && sed -n "s/^$1=//p" "$f" | head -n 1; }
case "$1" in
  ring) v=$(get ring); printf '%s' "${v:-30}" ;;
  notify) v=$(get notify); printf '%s' "${v:-10}" ;;
  hosts-re)
    hosts="$2 $(sh "$dir/podinfo.sh" external-address "$2") $(sh "$dir/podinfo.sh" kamailio-address none) $(get hosts)"
    printf '%s\n' $hosts | grep -v -x -e none -e '' | sort -u | sed 's/[.[\*^$()+?{|]/\\&/g' | paste -s -d '|' - | tr -d '\n' ;;
  *) echo "transfers.sh: unknown name $1" >&2; exit 2 ;;
esac
