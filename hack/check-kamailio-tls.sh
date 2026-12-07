#!/usr/bin/env bash
# What the TLS design (docs/tls-srtp.md, "What the build checks first") relies on, checked in the pinned Kamailio
# image before the operator renders any of it (make check-kamailio-tls). Kamailio "edge" (.10) has a UDP listener
# and a TLS one named public-tls; "pbx" (.20) is a peer with a TLS listener, that also sends to the edge over TLS
# when a request reaches it over UDP with "X-Go: edge". A UDP client (.50) drives both; .40 records what the edge
# relays to a UDP backend, and .30 collects the edge's HEP copies. Certificates come from the host's openssl: CA a
# (edge, pbx), CA b (nobody's).
#   modules      tls.so and nathelper.so load, with tls_threads_mode 2, jsonrpcs, dispatcher probing and tcpops
#   served       the listener serves edge certificate 1
#   reload       tls.reload loads certificate 2 and a tls.cfg with a new client profile, live; the pbx's
#                connection to the edge is the same connection after it
#   bad-file     tls.reload of a broken certificate fails, and certificate 2 stays served
#   profile      $xavp(tls=>server_id) picks the client profile: pbx-a's CA reaches the pbx, CA b's doesn't
#   name         with a certificate for another name from CA a, says whether verify_certificate checks the name
#   probe        the dispatcher probes the pbx over TLS from public-tls (sockname), and the probe uses pbx-a's
#                profile (set in event_route[tm:local-request]), so the destination is active
#   alias        set_contact_alias() on an INVITE that came over TLS, relayed to UDP; a request to that Contact
#                comes back through handle_ruri_alias() over the pbx's own connection
#   conn         a request to the pbx's latest connection (address and conid kept in an htable) goes over it;
#                once that connection is gone (tcp_conid_alive), it goes to the pbx's listener instead
#   capture      siptrace's HEP copy of a request that came over TLS is in clear
#   hack/check-kamailio-tls.sh <kamailio image>
set -euo pipefail
IMAGE="$1"
net=fso-tls-test
port=15061 # the edge's TLS listener on the host's loopback, for openssl s_client
cleanup() {
  docker rm -f fso-tls-edge fso-tls-pbx fso-tls-hep fso-tls-backend >/dev/null 2>&1 || true
  docker network rm "$net" >/dev/null 2>&1 || true
  rm -rf "${work:-}"
}
trap '[[ -n ${KEEP:-} ]] && echo "kept: $work" || cleanup' EXIT
cleanup
work=$(mktemp -d)
mkdir -p "$work/edge" "$work/pbx-good" "$work/pbx-name" "$work/out"
docker network create --subnet 172.29.0.0/24 "$net" >/dev/null

# Certificates.
pki="$work/pki"
mkdir "$pki"
ca() {
  openssl req -x509 -newkey rsa:2048 -nodes -keyout "$pki/$1.key" -out "$pki/$1.pem" -days 30 -subj "/CN=check $1" \
    -addext basicConstraints=critical,CA:TRUE -addext keyUsage=critical,keyCertSign,cRLSign 2>/dev/null
}
leaf() { # file ca name
  openssl req -newkey rsa:2048 -nodes -keyout "$pki/$1.key" -out "$pki/$1.csr" -subj "/CN=$3" 2>/dev/null
  printf 'subjectAltName=DNS:%s\nextendedKeyUsage=serverAuth,clientAuth\n' "$3" >"$pki/$1.ext"
  openssl x509 -req -in "$pki/$1.csr" -CA "$pki/$2.pem" -CAkey "$pki/$2.key" -CAcreateserial -out "$pki/$1.crt" \
    -days 30 -extfile "$pki/$1.ext" 2>/dev/null
}
fingerprint() { openssl x509 -noout -fingerprint -sha256 -in "$1" | cut -d= -f2; }
ca root-a
ca root-b
leaf edge1 root-a edge.example
leaf edge2 root-a edge.example
leaf pbx root-a pbx-a.example
leaf pbx-other root-a other.example
cp "$pki/edge1.crt" "$work/edge/edge.crt"
cp "$pki/edge1.key" "$work/edge/edge.key"
cp "$pki/root-a.pem" "$pki/root-b.pem" "$work/edge/"
for d in good name; do cp "$pki/root-a.pem" "$work/pbx-$d/"; done
cp "$pki/pbx.crt" "$work/pbx-good/pbx.crt"
cp "$pki/pbx.key" "$work/pbx-good/pbx.key"
cp "$pki/pbx-other.crt" "$work/pbx-name/pbx.crt"
cp "$pki/pbx-other.key" "$work/pbx-name/pbx.key"

# The edge's client profiles: CA b's from the start, pbx-a's only after the reload.
profile_b='[client:any]
server_id = pbx-wrongca
server_name = pbx-a.example
verify_certificate = yes
require_certificate = yes
ca_list = /edge/root-b.pem
'
profile_a='[client:any]
server_id = pbx-a
server_name = pbx-a.example
verify_certificate = yes
require_certificate = yes
ca_list = /edge/root-a.pem
'
edge_tls() { # extra client profiles
  cat <<EOF
[server:default]
method = TLSv1.2+
certificate = /edge/edge.crt
private_key = /edge/edge.key

[client:default]
method = TLSv1.2+
verify_certificate = yes
require_certificate = yes
ca_list = /etc/ssl/certs/ca-certificates.crt

$profile_b
$1
EOF
}
edge_tls "" >"$work/edge/tls.cfg"
printf '100 sip:172.29.0.20:5061;transport=tls 0 0 sockname=public-tls\n' >"$work/edge/dispatcher.list"

cat >"$work/edge/edge.cfg" <<'EOF'
#!KAMAILIO
debug=2
log_stderror=yes
children=2
tcp_children=2
enable_tls=yes
# OpenSSL 3 with processes that start threads (JSON-RPC over HTTP, the dispatcher's timer): a core setting in 6.0.
tls_threads_mode=2
tcp_accept_no_cl=yes
# Longer than the longest call the design expects (4 h 10 min), so a quiet peer's connection outlives its calls.
tcp_connection_lifetime=15000
tcp_keepalive=yes
listen=udp:172.29.0.10:5060 name "public"
listen=tls:172.29.0.10:5061 name "public-tls"
listen=tcp:172.29.0.10:8080

loadmodule "tls.so"
loadmodule "sl.so"
loadmodule "tm.so"
loadmodule "pv.so"
loadmodule "xlog.so"
loadmodule "textops.so"
loadmodule "siputils.so"
loadmodule "maxfwd.so"
loadmodule "nathelper.so"
loadmodule "htable.so"
loadmodule "tcpops.so"
loadmodule "dispatcher.so"
loadmodule "ctl.so"
loadmodule "kex.so"
loadmodule "corex.so"
loadmodule "xhttp.so"
loadmodule "jsonrpcs.so"
loadmodule "siptrace.so"

modparam("tls", "config", "/edge/tls.cfg")
modparam("tls", "xavp_cfg", "tls")
modparam("tls", "connection_timeout", 15000)
modparam("ctl", "binrpc", "unix:/tmp/kamailio_ctl")
modparam("jsonrpcs", "transport", 1)
modparam("htable", "htable", "conn=>size=4;")
modparam("dispatcher", "list_file", "/edge/dispatcher.list")
modparam("dispatcher", "ds_ping_interval", 2)
modparam("dispatcher", "ds_probing_mode", 1)
modparam("dispatcher", "ds_probing_threshold", 1)
modparam("dispatcher", "ds_inactive_threshold", 1)
modparam("dispatcher", "ds_ping_from", "sip:edge@172.29.0.10")
modparam("siptrace", "duplicate_uri", "sip:172.29.0.30:9060")
modparam("siptrace", "hep_mode_on", 1)
modparam("siptrace", "hep_version", 3)
modparam("siptrace", "trace_to_database", 0)
modparam("siptrace", "trace_on", 1)
modparam("siptrace", "trace_mode", 1)

request_route {
	xlog("L_ERR", "in $rm $ru from $si:$sp proto $pr conid $conid callid $ci\n");
	if (is_method("ACK")) {
		t_relay();
		exit;
	}
	if ($pr == "tls") {
		if (is_method("OPTIONS")) {
			# The peer's latest connection, for requests back to a peer that only connects.
			$sht(conn=>pbx-a::uri) = "sip:" + $si + ":" + $sp + ";transport=tls";
			$sht(conn=>pbx-a::id) = $conid;
			sl_send_reply("200", "OK");
			exit;
		}
		set_contact_alias();
		$du = "sip:172.29.0.40:5060";
		force_send_socket(udp:172.29.0.10:5060);
		t_relay();
		exit;
	}
	if ($hdr(X-Mode) == "alias") {
		handle_ruri_alias();
		xlog("L_ERR", "alias: du $du\n");
		t_relay();
		exit;
	}
	if ($hdr(X-Mode) == "conn") {
		if ($sht(conn=>pbx-a::uri) != $null && tcp_conid_alive("$sht(conn=>pbx-a::id)")) {
			$du = $sht(conn=>pbx-a::uri);
			xlog("L_ERR", "conn: over $du\n");
		} else {
			$du = "sip:172.29.0.20:5061;transport=tls";
			$xavp(tls=>server_id) = "pbx-a";
			$xavp(tls[0]=>server_name) = "pbx-a.example";
			xlog("L_ERR", "conn: gone, to $du\n");
		}
		t_relay();
		exit;
	}
	if ($hdr(X-Profile) != $null) {
		$xavp(tls=>server_id) = $hdr(X-Profile);
		$xavp(tls[0]=>server_name) = "pbx-a.example";
		$du = "sip:172.29.0.20:5061;transport=tls";
		t_relay();
		exit;
	}
	sl_send_reply("404", "No Mode");
}

# The dispatcher's probes are local requests: pick the peer's client profile here.
event_route[tm:local-request] {
	xlog("L_ERR", "local-request $rm $ru\n");
	if ($ru =~ "172\.29\.0\.20:5061") {
		$xavp(tls=>server_id) = "pbx-a";
		$xavp(tls[0]=>server_name) = "pbx-a.example";
	}
}

event_route[xhttp:request] {
	jsonrpc_dispatch();
}
EOF

cat >"$work/pbx.cfg" <<'EOF'
#!KAMAILIO
debug=2
log_stderror=yes
children=1
tcp_children=1
enable_tls=yes
tls_threads_mode=2
listen=udp:172.29.0.20:5060
listen=tls:172.29.0.20:5061
loadmodule "tls.so"
loadmodule "sl.so"
loadmodule "tm.so"
loadmodule "pv.so"
loadmodule "xlog.so"
loadmodule "textops.so"
modparam("tls", "config", "/pbx-tls.cfg")
request_route {
	if ($pr == "udp" && $hdr(X-Go) == "edge") {
		$du = "sip:172.29.0.10:5061;transport=tls";
		t_relay();
		exit;
	}
	xlog("L_ERR", "pbx got $rm $ru proto $pr from $si:$sp\n");
	if (is_method("ACK")) exit;
	if (is_method("OPTIONS")) {
		sl_send_reply("200", "OK");
		exit;
	}
	sl_send_reply("480", "pbx-a");
}
EOF
cat >"$work/pbx-tls.cfg" <<'EOF'
[server:default]
method = TLSv1.2+
certificate = /pbx/pbx.crt
private_key = /pbx/pbx.key

[client:default]
method = TLSv1.2+
verify_certificate = yes
require_certificate = yes
ca_list = /pbx/root-a.pem
EOF

pbx() { # good|name
  docker rm -f fso-tls-pbx >/dev/null 2>&1 || true
  docker run -d --name fso-tls-pbx --network "$net" --ip 172.29.0.20 -v "$work/pbx-$1:/pbx:ro" \
    -v "$work/pbx.cfg:/pbx.cfg:ro" -v "$work/pbx-tls.cfg:/pbx-tls.cfg:ro" "$IMAGE" -m 64 -M 8 -f /pbx.cfg >/dev/null
  sleep 2
}
docker run -d --name fso-tls-hep --network "$net" --ip 172.29.0.30 -v "$work/out:/out" busybox:1.37 \
  sh -c 'nc -lu -p 9060 > /out/hep.bin' >/dev/null
docker run -d --name fso-tls-backend --network "$net" --ip 172.29.0.40 -v "$work/out:/out" busybox:1.37 \
  sh -c 'nc -lu -p 5060 > /out/backend.txt' >/dev/null
pbx good
docker run -d --name fso-tls-edge --network "$net" --ip 172.29.0.10 -p "127.0.0.1:$port:5061" \
  -v "$work/edge:/edge" "$IMAGE" -m 128 -M 16 -f /edge/edge.cfg >/dev/null
sleep 3

rc=0
fail() { echo "  FAIL: $*"; rc=1; }
kamcmd() { docker exec fso-tls-edge kamcmd -s unix:/tmp/kamailio_ctl "$@"; }
served() { # the SHA-256 fingerprint of the certificate the edge's listener serves
  openssl s_client -connect "127.0.0.1:$port" -servername edge.example </dev/null 2>/dev/null |
    openssl x509 -noout -fingerprint -sha256 2>/dev/null | cut -d= -f2
}
send() { # to-ip message: the first final reply (not 100), or nothing
  docker run --rm --network "$net" --ip 172.29.0.50 busybox:1.37 \
    sh -c "printf '$2' | nc -u -w 6 -p 5060 $1 5060" 2>/dev/null | tr -d '\r' | grep '^SIP/2.0' |
    grep -v '^SIP/2.0 100' | head -1 || true
}
request() { # method call-id extra-headers [request-uri]
  printf '%s %s SIP/2.0\\r\\nVia: SIP/2.0/UDP 172.29.0.50:5060;branch=z9hG4bK-%s\\r\\nFrom: <sip:t@172.29.0.50>;tag=1\\r\\nTo: <sip:pbx@pbx-a.example>\\r\\nCall-ID: %s\\r\\nCSeq: 1 %s\\r\\nContact: <sip:t@172.29.0.50:5060>\\r\\nMax-Forwards: 70\\r\\n%sContent-Length: 0\\r\\n\\r\\n' \
    "$1" "${4:-sip:pbx@pbx-a.example}" "$2" "$2" "$1" "$3"
}
pbx_got() { docker logs fso-tls-pbx 2>&1 | grep "pbx got $1" || true; }
edge_conid() { # call-id: the edge's connection id for that request
  docker logs fso-tls-edge 2>&1 | grep "callid $1\$" | sed -n 's/.* conid \([0-9-]*\) .*/\1/p' | tail -1
}

# modules
if [[ $(docker inspect -f '{{.State.Running}}' fso-tls-edge) != true ]]; then
  docker logs fso-tls-edge 2>&1 | tail -30
  echo "tls check: FAILED (the edge didn't start)"
  exit 1
fi
# Probing waits for its own check, so no probe opens a connection to the pbx before the profile checks.
kamcmd dispatcher.ping_active 0 >/dev/null
echo "modules: the edge runs tls, nathelper, tcpops, dispatcher probing and jsonrpcs with tls_threads_mode 2"

# served
got=$(served)
echo "served: $got"
[[ $got == "$(fingerprint "$pki/edge1.crt")" ]] || fail "the listener doesn't serve certificate 1"

# reload: the pbx connects first, so there is a connection to keep.
r=$(send 172.29.0.20 "$(request OPTIONS tls-before 'X-Go: edge\r\n')")
echo "reload: the pbx's OPTIONS before: ${r:-<none>}"
[[ $r == "SIP/2.0 200 OK" ]] || fail "the pbx's OPTIONS over TLS wasn't answered"
before=$(edge_conid tls-before)
cp "$pki/edge2.crt" "$work/edge/edge.crt"
cp "$pki/edge2.key" "$work/edge/edge.key"
edge_tls "$profile_a" >"$work/edge/tls.cfg"
out=$(kamcmd tls.reload 2>&1) || true
[[ $out != error:* ]] || fail "tls.reload failed: $out"
echo "reload: tls.reload says: $out"
got=$(served)
echo "reload: served $got"
[[ $got == "$(fingerprint "$pki/edge2.crt")" ]] || fail "certificate 2 isn't served after tls.reload"
r=$(send 172.29.0.20 "$(request OPTIONS tls-after 'X-Go: edge\r\n')")
after=$(edge_conid tls-after)
echo "reload: the pbx's connection before ${before:-?}, after ${after:-?} (${r:-<none>})"
[[ -n $before && $before == "$after" ]] || fail "the pbx's connection didn't survive tls.reload"

# bad-file
printf 'not a certificate\n' >"$work/edge/edge.crt"
out=$(kamcmd tls.reload 2>&1) || true
if [[ $out != error:* ]]; then
  fail "tls.reload of a broken certificate succeeded: $out"
else
  echo "bad-file: tls.reload refuses it: $out"
fi
got=$(served)
[[ $got == "$(fingerprint "$pki/edge2.crt")" ]] || fail "certificate 2 isn't served after a failed reload: $got"
cp "$pki/edge2.crt" "$work/edge/edge.crt"

# profile
r=$(send 172.29.0.10 "$(request INFO tls-profile-b 'X-Profile: pbx-wrongca\r\n')")
echo "profile: CA b: ${r:-<none>}"
[[ $r != "SIP/2.0 480 pbx-a" ]] || fail "CA b's profile reached the pbx"
r=$(send 172.29.0.10 "$(request INFO tls-profile-a 'X-Profile: pbx-a\r\n')")
echo "profile: pbx-a's CA: ${r:-<none>}"
[[ $r == "SIP/2.0 480 pbx-a" ]] || fail "pbx-a's profile didn't reach the pbx"

# name
pbx name
r=$(send 172.29.0.10 "$(request INFO tls-name 'X-Profile: pbx-a\r\n')")
if [[ $r == "SIP/2.0 480 pbx-a" ]]; then
  name_checked=no
else
  name_checked=yes
fi
echo "name: a certificate for other.example, from pbx-a's CA, with server_name pbx-a.example: ${r:-<none>}" \
  "(verify_certificate checks the name: $name_checked)"
pbx good

# probe
kamcmd dispatcher.ping_active 1 >/dev/null
active=""
for _ in $(seq 20); do
  list=$(kamcmd dispatcher.list 2>/dev/null | tr -d ' \n\t')
  [[ $list == *'URI:sip:172.29.0.20:5061;transport=tls'*'FLAGS:AP'* ]] && { active=yes; break; }
  sleep 1
done
probes=$(pbx_got "OPTIONS .* proto tls" | grep -c . || true)
echo "probe: the pbx got $probes OPTIONS over TLS; active: ${active:-no}"
[[ $active == yes && $probes -ge 1 ]] || fail "the dispatcher's TLS probes didn't make the destination active: $list"

# alias: an INVITE from the pbx over TLS, relayed to the UDP backend with the alias in its Contact.
send 172.29.0.20 "$(request INVITE tls-alias 'X-Go: edge\r\n')" >/dev/null
contact=$(tr -d '\r' <"$work/out/backend.txt" | grep -i '^Contact:' | head -1 | sed 's/^[^<]*<\([^>]*\)>.*/\1/')
echo "alias: the backend got Contact $contact"
[[ $contact == *';alias=172.29.0.20~'*'~3' ]] || fail "set_contact_alias() didn't add a TLS alias"
r=$(send 172.29.0.10 "$(request INFO tls-alias-back 'X-Mode: alias\r\n' "$contact")")
echo "alias: a request to it: ${r:-<none>}"
[[ $r == "SIP/2.0 480 pbx-a" ]] || fail "a request to the aliased Contact didn't reach the pbx"
[[ -n $(pbx_got "INFO sip:t@172.29.0.50:5060 proto tls") ]] || fail "the pbx didn't get it over TLS"

# conn: refresh the pbx's latest connection, then use it.
send 172.29.0.20 "$(request OPTIONS tls-conn-refresh 'X-Go: edge\r\n')" >/dev/null
r=$(send 172.29.0.10 "$(request INFO tls-conn-1 'X-Mode: conn\r\n')")
echo "conn: over the pbx's connection: ${r:-<none>} ($(docker logs fso-tls-edge 2>&1 | grep 'conn: ' | tail -1))"
[[ $r == "SIP/2.0 480 pbx-a" ]] || fail "a request over the pbx's latest connection didn't reach it"
docker logs fso-tls-edge 2>&1 | grep 'conn: ' | tail -1 | grep -q 'conn: over sip:172.29.0.20:' ||
  fail "the request didn't go over the pbx's connection"
pbx good
r=$(send 172.29.0.10 "$(request INFO tls-conn-2 'X-Mode: conn\r\n')")
echo "conn: once it's gone: ${r:-<none>} ($(docker logs fso-tls-edge 2>&1 | grep 'conn: ' | tail -1))"
[[ $r == "SIP/2.0 480 pbx-a" ]] || fail "with the connection gone, the request didn't reach the pbx's listener"
docker logs fso-tls-edge 2>&1 | grep 'conn: ' | tail -1 | grep -q 'conn: gone' ||
  fail "a gone connection was still taken as alive"

# capture
docker rm -f fso-tls-hep >/dev/null
copies=$(grep -ac 'OPTIONS sip:pbx@pbx-a.example SIP/2.0' "$work/out/hep.bin" || true)
echo "capture: HEP copies with the pbx's OPTIONS in clear: $copies"
[[ $copies -ge 1 ]] || fail "siptrace didn't copy a request that came over TLS in clear"

[[ $(docker inspect -f '{{.RestartCount}} {{.State.Running}}' fso-tls-edge) == "0 true" ]] || fail "the edge restarted"
if [[ $rc == 0 ]]; then
  echo "tls check: ok (verify_certificate checks the name: $name_checked)"
else
  docker logs fso-tls-edge 2>&1 | tail -40
  echo "tls check: FAILED"
fi
exit $rc
