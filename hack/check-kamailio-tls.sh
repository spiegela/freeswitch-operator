#!/usr/bin/env bash
# What the TLS design (docs/tls-srtp.md, "What the build checks first") relies on, checked in the edge's Kamailio
# image (images/kamailio: the pinned kamailio-ci with verify_server_name) before the operator renders any of it
# (make check-kamailio-tls). Kamailio "edge" (.10) has a UDP listener and a TLS one named public-tls. "pbx-a" (.20)
# and "pbx-b" (.21) are the two destinations of one peer, with TLS listeners; pbx-a also sends to the edge over TLS
# when a request reaches it over UDP with "X-Go: edge". A UDP client (.50) drives them; .40 records what the edge
# relays to a UDP backend, and .30 collects the edge's HEP copies. Certificates come from the host's openssl: CA a
# (the edge, the peer), CA b (nobody's).
#
# Client profiles are [client:any] with a server_id (the Peer) and a placeholder server_name no SNI ever matches
# (<peer>.peer.invalid), so the profile is picked by server_id alone; the real name goes in $xavp(tls=>server_name),
# which is both the SNI sent and, with verify_server_name, the name the certificate must hold.
#   modules      the edge starts: tls.so (with verify_server_name) and nathelper.so load, with tls_threads_mode 2,
#                jsonrpcs, rtimer, uac and tcpops
#   served       the listener serves edge certificate 1
#   reload       as the operator reloads: a copy of tls.cfg named for its content, set as the module's config
#                (cfg.set_now_string), then tls.reload. Before the kubelet writes it, the reload fails and nothing
#                changes; once there, it loads certificate 2 and new client profiles, live, tls.options names it,
#                and pbx-a's connection to the edge is the same connection after it
#   bad-file     tls.reload of a broken certificate fails, and certificate 2 stays served
#   profile      $xavp(tls=>server_id) picks the client profile: the peer's CA reaches pbx-a; CA b's doesn't, even
#                with the same server name in the xavp, and nor does one with no CA list (a CA Secret not found) or
#                one with the image's public roots, looked up in their directory (ca_path)
#   close        a close:: mark in the tlsprobe htable has the probe timer close the edge's connection to pbx-a
#                (tcp_close_connection: tls.kill leaves one a TCP reader holds open), and the next request connects
#                again, its certificate checked with CA a looked up in a directory (ca_path)
#   name         pbx-a with a certificate for another name from CA a: refused by the Full profile
#                (verify_server_name), taken by the ChainOnly one
#   alias        set_contact_alias() on an INVITE that came over TLS, relayed to UDP; a request to that Contact
#                comes back through handle_ruri_alias() over pbx-a's own connection
#   conn         a request to pbx-a's latest connection (address and conid kept in an htable) goes over it;
#                once that connection is gone (tcp_conid_alive), it goes to pbx-a's listener instead
#   probe        the dispatcher doesn't ping the TLS destinations (flags 1: inactive, not probing); an rtimer route
#                sends each an OPTIONS (uac_req_send) with the Peer's profile in the xavp, counted failed when sent;
#                a good answer resets the count and sets the destination active (dispatcher.set_state): both go active
#   failover     pbx-a stopped: two probes with no answer and it goes inactive, and a call to the set reaches pbx-b;
#                pbx-a back: active again; pbx-a with a wrong-name certificate (no reply, no timeout): inactive
#   capture      siptrace's HEP copy of a request that came over TLS is in clear
#   hack/check-kamailio-tls.sh <kamailio image>     (KEEP=1 keeps the containers and files)
set -euo pipefail
IMAGE="$1"
net=fso-tls-test
port=15061 # the edge's TLS listener on the host's loopback, for openssl s_client
cleanup() {
  docker rm -f fso-tls-edge fso-tls-pbx-a fso-tls-pbx-b fso-tls-hep fso-tls-backend >/dev/null 2>&1 || true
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

profile() { # server-id ca verify-server-name
  printf '[client:any]\nserver_id = %s\nserver_name = %s.peer.invalid\nverify_certificate = yes\n' "$1" "$1"
  printf 'require_certificate = yes\nverify_server_name = %s\nca_list = /edge/%s.pem\n\n' "$3" "$2"
}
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
ca_path = /etc/ssl/certs

$(profile pbx-wrongca root-b yes)
$1
EOF
}
# The peer's Full profile comes with the reload; its ChainOnly twin is there from the start.
edge_tls "$(profile pbx-a-chain root-a no)" >"$work/edge/tls.cfg"
cat >"$work/edge/dispatcher.list" <<'EOF'
100 sip:172.29.0.20:5061;transport=tls 1 2 sockname=public-tls
100 sip:172.29.0.21:5061;transport=tls 1 1 sockname=public-tls
EOF

cat >"$work/edge/edge.cfg" <<'EOF'
#!KAMAILIO
debug=2
log_stderror=yes
children=2
tcp_children=2
enable_tls=yes
# OpenSSL 3 with processes that start threads (JSON-RPC over HTTP, timers): a core setting in 6.0.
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
loadmodule "cfg_rpc.so"
loadmodule "corex.so"
loadmodule "xhttp.so"
loadmodule "jsonrpcs.so"
loadmodule "siptrace.so"
loadmodule "rtimer.so"
loadmodule "rr.so"
loadmodule "uac.so"

modparam("tls", "config", "/edge/tls.cfg")
modparam("tls", "xavp_cfg", "tls")
modparam("tls", "connection_timeout", 15000)
modparam("ctl", "binrpc", "unix:/tmp/kamailio_ctl")
modparam("jsonrpcs", "transport", 1)
modparam("htable", "htable", "conn=>size=4;")
modparam("htable", "htable", "peer=>size=4;")
modparam("htable", "htable", "tlsprobe=>size=4;")
modparam("dispatcher", "list_file", "/edge/dispatcher.list")
# UDP destinations would still be pinged (flag 8); the TLS ones have their own probe below.
modparam("dispatcher", "ds_ping_interval", 2)
modparam("dispatcher", "ds_probing_mode", 0)
modparam("siptrace", "duplicate_uri", "sip:172.29.0.30:9060")
modparam("siptrace", "hep_mode_on", 1)
modparam("siptrace", "hep_version", 3)
modparam("siptrace", "trace_to_database", 0)
modparam("siptrace", "trace_on", 1)
modparam("siptrace", "trace_mode", 1)
modparam("tm", "fr_timer", 3000)
modparam("rtimer", "timer", "name=tlsprobe;interval=2;mode=1;")
modparam("rtimer", "exec", "timer=tlsprobe;route=TLS_PROBE")

# What the operator's peer table would hold, keyed by host:port: each TLS destination's set and Peer, and each
# Peer's name. "probing" is the check's switch, so the probes don't open connections the earlier checks rule out.
event_route[htable:mod-init] {
	$sht(peer=>tlsdst::172.29.0.20:5061) = 100;
	$sht(peer=>tlsdst::172.29.0.21:5061) = 100;
	$sht(peer=>tlspeer::172.29.0.20:5061) = "pbx-a";
	$sht(peer=>tlspeer::172.29.0.21:5061) = "pbx-a";
	$sht(peer=>tlsname::pbx-a) = "pbx-a.example";
	$sht(peer=>probing) = 0;
}

request_route {
	xlog("L_ERR", "in $rm $ru from $si:$sp proto $pr conid $conid callid $ci\n");
	if (is_method("ACK")) {
		t_relay();
		exit;
	}
	if ($pr == "tls") {
		if (is_method("OPTIONS")) {
			# The peer's latest connection, for requests back to a peer that only connects.
			$sht(conn=>$si::uri) = "sip:" + $si + ":" + $sp + ";transport=tls";
			$sht(conn=>$si::id) = $conid;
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
		route(TLS_BACK);
		t_relay();
		exit;
	}
	if ($hdr(X-Mode) == "conn") {
		if ($sht(conn=>172.29.0.20::uri) != $null && tcp_conid_alive("$sht(conn=>172.29.0.20::id)")) {
			$du = $sht(conn=>172.29.0.20::uri);
			xlog("L_ERR", "conn: over $du\n");
		} else {
			$du = "sip:172.29.0.20:5061;transport=tls";
			route(PEER_TLS);
			xlog("L_ERR", "conn: gone, to $du\n");
		}
		t_relay();
		exit;
	}
	if ($hdr(X-Mode) == "set") {
		if (!ds_select_dst("100", "8")) {
			sl_send_reply("503", "No Destination");
			exit;
		}
		xlog("L_ERR", "set: to $du\n");
		route(PEER_TLS);
		t_on_failure("NEXT");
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

# A request back to a peer over TLS ($du from handle_ruri_alias): over the connection the alias names while it is
# up, else over the latest connection from that address (conn), else to the Peer's destinations.
route[TLS_BACK] {
	if ($(du{uri.transport}) != "tls") return;
	if (tcp_get_conid("$(du{uri.host}):$(du{uri.port})", "$var(cid)") && tcp_conid_alive("$var(cid)")) {
		xlog("L_ERR", "alias: over $du (conid $var(cid))\n");
		return;
	}
	$var(h) = $(du{uri.host});
	if ($sht(conn=>$var(h)::uri) != $null && tcp_conid_alive("$sht(conn=>$var(h)::id)")) {
		$du = $sht(conn=>$var(h)::uri);
		xlog("L_ERR", "alias: over the latest, $du\n");
		return;
	}
	$du = "sip:172.29.0.20:5061;transport=tls";
	route(PEER_TLS);
	xlog("L_ERR", "alias: to the destination, $du\n");
}

# The Peer's client profile and name for a TLS destination in $du.
route[PEER_TLS] {
	$var(peer) = $sht(peer=>tlspeer::$(du{uri.host}):$(du{uri.port}));
	if ($var(peer) == $null) return;
	$xavp(tls=>server_id) = $var(peer);
	$xavp(tls[0]=>server_name) = $sht(peer=>tlsname::$var(peer));
}

# A probe's answer, as the operator's config takes it: a good one makes the destination active and resets its count;
# any other leaves the count to route[TLS_PROBE], which also sees a failed handshake (no reply, no timeout).
event_route[uac:reply] {
	$var(hp) = $uac_req(evparam);
	xlog("L_ERR", "probe: $var(hp) answered $uac_req(evcode) (type $uac_req(evtype))\n");
	if ($uac_req(evtype) != 1 || !($uac_req(evcode) =~ "^2")) return;
	$sht(tlsprobe=>fail::$var(hp)) = 0;
	jsonrpc_exec('{"jsonrpc":"2.0","method":"dispatcher.set_state","params":["a",$sht(peer=>tlsdst::$var(hp)),"sip:$var(hp);transport=tls"],"id":1}');
}

failure_route[NEXT] {
	if (t_check_status("480")) exit;
	if (ds_next_dst()) {
		xlog("L_ERR", "set: next $du\n");
		route(PEER_TLS);
		t_on_failure("NEXT");
		t_relay();
	}
}

# Every TLS destination the peer table names gets an OPTIONS, sent with its Peer's client profile.
route[TLS_PROBE] {
	# Connections the operator asked to close (a Peer's profile changed): tls.kill can't close one a TCP reader holds.
	sht_iterator_start("c", "tlsprobe");
	while (sht_iterator_next("c")) {
		if ($shtitkey(c) =~ "^close::" && tcp_get_conid("$(shtitkey(c){s.substr,7,0})", "$var(cid)")) {
			xlog("L_ERR", "closing $(shtitkey(c){s.substr,7,0}) (conid $var(cid))\n");
			tcp_close_connection("$var(cid)");
		}
	}
	sht_iterator_end("c");
	sht_rm_name_re("tlsprobe=>^close::");
	if ($sht(peer=>probing) != 1) return;
	sht_iterator_start("it", "peer");
	while (sht_iterator_next("it")) {
		if ($shtitkey(it) =~ "^tlsdst::") {
			$var(hp) = $(shtitkey(it){s.substr,8,0});
			$var(peer) = $sht(peer=>tlspeer::$var(hp));
			# Counted failed when sent; two in a row with no good answer make the destination inactive. $shtinc leaves
			# a missing item missing, so the count is made first.
			if ($sht(tlsprobe=>fail::$var(hp)) == $null) $sht(tlsprobe=>fail::$var(hp)) = 0;
			if ($shtinc(tlsprobe=>fail::$var(hp)) > 2) {
				xlog("L_ERR", "probe: $var(hp) down\n");
				jsonrpc_exec('{"jsonrpc":"2.0","method":"dispatcher.set_state","params":["i",$sht(peer=>tlsdst::$var(hp)),"sip:$var(hp);transport=tls"],"id":1}');
			}
			$xavp(tls=>server_id) = $var(peer);
			$xavp(tls[0]=>server_name) = $sht(peer=>tlsname::$var(peer));
			$uac_req(all) = $null;
			$uac_req(method) = "OPTIONS";
			$uac_req(ruri) = "sip:" + $var(hp) + ";transport=tls";
			$uac_req(furi) = "sip:edge@edge.example";
			$uac_req(turi) = $uac_req(ruri);
			$uac_req(sock) = "tls:172.29.0.10:5061";
			$uac_req(evroute) = 1;
			$uac_req(evparam) = $var(hp);
			uac_req_send();
			$xavp(tls) = $null;
		}
	}
	sht_iterator_end("it");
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
listen=udp:0.0.0.0:5060
listen=tls:0.0.0.0:5061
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
	sl_send_reply("480", "$env(PBX)");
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

pbx() { # a|b good|name
  local ip=20
  [[ $1 == b ]] && ip=21
  docker rm -f "fso-tls-pbx-$1" >/dev/null 2>&1 || true
  docker run -d --name "fso-tls-pbx-$1" --network "$net" --ip "172.29.0.$ip" -e "PBX=pbx-$1" \
    -v "$work/pbx-$2:/pbx:ro" -v "$work/pbx.cfg:/pbx.cfg:ro" -v "$work/pbx-tls.cfg:/pbx-tls.cfg:ro" \
    "$IMAGE" -m 64 -M 8 -f /pbx.cfg >/dev/null
  sleep 2
}
docker run -d --name fso-tls-hep --network "$net" --ip 172.29.0.30 -v "$work/out:/out" busybox:1.37 \
  sh -c 'nc -lu -p 9060 > /out/hep.bin' >/dev/null
docker run -d --name fso-tls-backend --network "$net" --ip 172.29.0.40 -v "$work/out:/out" busybox:1.37 \
  sh -c 'nc -lu -p 5060 > /out/backend.txt' >/dev/null
pbx a good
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
    sh -c "printf '$2' | nc -u -w 8 -p 5060 $1 5060" 2>/dev/null | tr -d '\r' | grep '^SIP/2.0' |
    grep -v '^SIP/2.0 100' | head -1 || true
}
request() { # method call-id extra-headers [request-uri]
  printf '%s %s SIP/2.0\\r\\nVia: SIP/2.0/UDP 172.29.0.50:5060;branch=z9hG4bK-%s\\r\\nFrom: <sip:t@172.29.0.50>;tag=1\\r\\nTo: <sip:pbx@pbx-a.example>\\r\\nCall-ID: %s\\r\\nCSeq: 1 %s\\r\\nContact: <sip:t@172.29.0.50:5060>\\r\\nMax-Forwards: 70\\r\\n%sContent-Length: 0\\r\\n\\r\\n' \
    "$1" "${4:-sip:pbx@pbx-a.example}" "$2" "$2" "$1" "$3"
}
pbx_got() { docker logs "fso-tls-pbx-${2:-a}" 2>&1 | grep "pbx got $1" || true; }
edge_conid() { # call-id: the edge's connection id for that request
  docker logs fso-tls-edge 2>&1 | grep "callid $1\$" | sed -n 's/.* conid \([0-9-]*\) .*/\1/p' | tail -1
}
state() { # host:port: the TLS destination's dispatcher flags (AX active, IX inactive)
  kamcmd dispatcher.list 2>/dev/null | tr -d ' \n\t' | grep -o "URI:sip:$1;transport=tlsFLAGS:[A-Z][A-Z]" |
    sed 's/.*FLAGS://' || true
}
wait_state() { # host:port flags
  for _ in $(seq 20); do
    [[ $(state "$1") == "$2" ]] && return 0
    sleep 1
  done
  return 1
}
a=172.29.0.20:5061
b=172.29.0.21:5061

# modules
if [[ $(docker inspect -f '{{.State.Running}}' fso-tls-edge) != true ]]; then
  docker logs fso-tls-edge 2>&1 | tail -30
  echo "tls check: FAILED (the edge didn't start)"
  exit 1
fi
echo "modules: the edge runs tls (verify_server_name), nathelper, tcpops, rtimer, uac, dispatcher and jsonrpcs"

# served
got=$(served)
echo "served: $got"
[[ $got == "$(fingerprint "$pki/edge1.crt")" ]] || fail "the listener doesn't serve certificate 1"

# reload: pbx-a connects first, so there is a connection to keep.
r=$(send 172.29.0.20 "$(request OPTIONS tls-before 'X-Go: edge\r\n')")
echo "reload: pbx-a's OPTIONS before: ${r:-<none>}"
[[ $r == "SIP/2.0 200 OK" ]] || fail "pbx-a's OPTIONS over TLS wasn't answered"
before=$(edge_conid tls-before)
cp "$pki/edge2.crt" "$work/edge/edge.crt"
cp "$pki/edge2.key" "$work/edge/edge.key"
# As the operator does: tls.cfg's copy named for its content, set as the module's config, then tls.reload. A name
# the kubelet hasn't written yet fails to load, and the pod keeps what it had.
out=$(kamcmd cfg.set_now_string tls config /edge/tls-2.cfg 2>&1) || true
[[ $out != error:* ]] || fail "cfg.set_now_string tls config failed: $out"
out=$(kamcmd tls.reload 2>&1) || true
echo "reload: before the file is there: $out"
[[ $out == error:* ]] || fail "tls.reload of a file not there yet succeeded: $out"
[[ $(served) == "$(fingerprint "$pki/edge1.crt")" ]] || fail "certificate 1 isn't served after the failed reload"
# pbx-noca: a profile with no CA list trusts nothing (a Peer whose caSecretRef didn't resolve).
edge_tls "$(profile pbx-a-chain root-a no)
$(profile pbx-a root-a yes)
$(profile pbx-noca root-a yes | grep -v ca_list)
$(profile pbx-public root-a yes | sed "s#^ca_list.*#ca_path = /etc/ssl/certs#")
$(profile pbx-path root-a yes | sed "s#^ca_list.*#ca_path = /edge/roots#")" >"$work/edge/tls-2.cfg"
# pbx-public trusts the image's public roots, as a Peer without caSecretRef does; pbx-path a directory with CA a.
mkdir -p "$work/edge/roots"
cp "$pki/root-a.pem" "$work/edge/roots/$(openssl x509 -noout -subject_hash -in "$pki/root-a.pem").0"
out=$(kamcmd tls.reload 2>&1) || true
[[ $out != error:* ]] || fail "tls.reload failed: $out"
echo "reload: tls.reload says: $out"
config=$(kamcmd tls.options 2>&1 | tr -d " \t" | sed -n "s/^config://p")
echo "reload: the pod's tls config is $config"
[[ $config == /edge/tls-2.cfg ]] || fail "tls.options doesn't name the file loaded: $config"
got=$(served)
echo "reload: served $got"
[[ $got == "$(fingerprint "$pki/edge2.crt")" ]] || fail "certificate 2 isn't served after tls.reload"
r=$(send 172.29.0.20 "$(request OPTIONS tls-after 'X-Go: edge\r\n')")
after=$(edge_conid tls-after)
echo "reload: pbx-a's connection before ${before:-?}, after ${after:-?} (${r:-<none>})"
[[ -n $before && $before == "$after" ]] || fail "pbx-a's connection didn't survive tls.reload"

# bad-file (kamcmd exits 0 on an RPC error: read the reply)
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

# profile: CA b's first, and no CA list's, while no connection to pbx-a's listener exists to be reused.
r=$(send 172.29.0.10 "$(request INFO tls-profile-b 'X-Profile: pbx-wrongca\r\n')")
echo "profile: CA b, with pbx-a.example in the xavp: ${r:-<none>}"
[[ $r != "SIP/2.0 480 pbx-a" ]] || fail "CA b's profile reached pbx-a"
r=$(send 172.29.0.10 "$(request INFO tls-profile-noca 'X-Profile: pbx-noca\r\n')")
echo "profile: no CA list: ${r:-<none>}"
[[ $r != "SIP/2.0 480 pbx-a" ]] || fail "a profile with no CA list reached pbx-a"
r=$(send 172.29.0.10 "$(request INFO tls-profile-public 'X-Profile: pbx-public\r\n')")
echo "profile: the public roots: ${r:-<none>}"
[[ $r != "SIP/2.0 480 pbx-a" ]] || fail "a profile with the public roots reached pbx-a"
r=$(send 172.29.0.10 "$(request INFO tls-profile-a 'X-Profile: pbx-a\r\n')")
echo "profile: the peer's CA: ${r:-<none>}"
[[ $r == "SIP/2.0 480 pbx-a" ]] || fail "the peer's profile didn't reach pbx-a"

# close: the operator closes the edge's connections to a Peer whose profile changed (a close:: mark the probe timer
# acts on), so the next request connects again with the new one.
id=$(kamcmd tls.list 2>&1 | tr -d ' \t' | awk -F: '/^id:/{id=$2} /^src_ip:172.29.0.20$/{ip=1} /^src_port:5061$/{if(ip)print id; ip=0}' | head -1)
echo "close: the edge's connection to pbx-a:5061 is ${id:-<none>}"
if [[ -z $id ]]; then
  fail "tls.list doesn't show the edge's connection to pbx-a:5061 by its src_ip and src_port"
else
  out=$(kamcmd htable.seti tlsprobe close::172.29.0.20:5061 1 2>&1) || true
  sleep 3 # the timer runs every 2 s
  r=$(send 172.29.0.10 "$(request INFO tls-after-kill 'X-Profile: pbx-path\r\n')")
  again=$(kamcmd tls.list 2>&1 | tr -d ' \t' | awk -F: '/^id:/{id=$2} /^src_ip:172.29.0.20$/{ip=1} /^src_port:5061$/{if(ip)print id; ip=0}' | tail -1)
  echo "close: the mark says ${out:-ok}; then ${r:-<none>} over connection ${again:-<none>}"
  [[ $r == "SIP/2.0 480 pbx-a" && -n $again && $again != "$id" ]] || fail "after the close mark, the next request didn't connect again"
fi

# name: a fresh pbx-a, and Full before ChainOnly, which would leave a connection behind.
pbx a name
r=$(send 172.29.0.10 "$(request INFO tls-name-full 'X-Profile: pbx-a\r\n')")
echo "name: other.example's certificate, Full: ${r:-<none>}"
[[ $r != "SIP/2.0 480 pbx-a" ]] || fail "the Full profile took a certificate for another name"
docker logs fso-tls-edge 2>&1 | sed -n '/callid tls-name-full$/,$p' | grep -q 'certificate verify failed (sni: pbx-a.example)' ||
  fail "the Full profile's refusal wasn't the certificate check"
r=$(send 172.29.0.10 "$(request INFO tls-name-chain 'X-Profile: pbx-a-chain\r\n')")
echo "name: other.example's certificate, ChainOnly: ${r:-<none>}"
[[ $r == "SIP/2.0 480 pbx-a" ]] || fail "the ChainOnly profile refused a certificate from the peer's CA"
pbx a good

# alias: an INVITE from pbx-a over TLS, relayed to the UDP backend with the alias in its Contact.
send 172.29.0.20 "$(request INVITE tls-alias 'X-Go: edge\r\n')" >/dev/null
contact=$(tr -d '\r' <"$work/out/backend.txt" | grep -i '^Contact:' | head -1 | sed 's/^[^<]*<\([^>]*\)>.*/\1/')
echo "alias: the backend got Contact $contact"
[[ $contact == *';alias=172.29.0.20~'*'~3' ]] || fail "set_contact_alias() didn't add a TLS alias"
r=$(send 172.29.0.10 "$(request INFO tls-alias-back 'X-Mode: alias\r\n' "$contact")")
echo "alias: a request to it: ${r:-<none>}"
[[ $r == "SIP/2.0 480 pbx-a" ]] || fail "a request to the aliased Contact didn't reach pbx-a"
[[ -n $(pbx_got "INFO sip:t@172.29.0.50:5060 proto tls") ]] || fail "pbx-a didn't get it over TLS"

# conn: refresh pbx-a's latest connection, then use it.
send 172.29.0.20 "$(request OPTIONS tls-conn-refresh 'X-Go: edge\r\n')" >/dev/null
r=$(send 172.29.0.10 "$(request INFO tls-conn-1 'X-Mode: conn\r\n')")
echo "conn: over pbx-a's connection: ${r:-<none>}"
[[ $r == "SIP/2.0 480 pbx-a" ]] || fail "a request over pbx-a's latest connection didn't reach it"
docker logs fso-tls-edge 2>&1 | grep 'conn: ' | tail -1 | grep -q 'conn: over sip:172.29.0.20:' ||
  fail "the request didn't go over pbx-a's connection"
pbx a good
r=$(send 172.29.0.10 "$(request INFO tls-conn-2 'X-Mode: conn\r\n')")
echo "conn: once it's gone: ${r:-<none>}"
[[ $r == "SIP/2.0 480 pbx-a" ]] || fail "with the connection gone, the request didn't reach pbx-a's listener"
docker logs fso-tls-edge 2>&1 | grep 'conn: ' | tail -1 | grep -q 'conn: gone' ||
  fail "a gone connection was still taken as alive"

# alias after a restart: the alias's connection is gone, so the destination; once pbx-a has connected again, its
# latest connection.
r=$(send 172.29.0.10 "$(request INFO tls-alias-gone 'X-Mode: alias\r\n' "$contact")")
echo "alias: with pbx-a restarted: ${r:-<none>}"
docker logs fso-tls-edge 2>&1 | grep 'alias: ' | tail -1 | grep -q 'alias: to the destination' ||
  fail "a request to a gone alias didn't go to the destination: $(docker logs fso-tls-edge 2>&1 | grep 'alias: ' | tail -1)"
send 172.29.0.20 "$(request OPTIONS tls-alias-refresh 'X-Go: edge\r\n')" >/dev/null
r=$(send 172.29.0.10 "$(request INFO tls-alias-latest 'X-Mode: alias\r\n' "$contact")")
echo "alias: once pbx-a connected again: ${r:-<none>}"
[[ $r == "SIP/2.0 480 pbx-a" ]] || fail "a request to a gone alias didn't reach pbx-a over its latest connection"
docker logs fso-tls-edge 2>&1 | grep 'alias: ' | tail -1 | grep -q 'alias: over the latest' ||
  fail "a request to a gone alias didn't take the latest connection: $(docker logs fso-tls-edge 2>&1 | grep 'alias: ' | tail -1)"
[[ $(docker logs fso-tls-edge 2>&1 | grep -c 'alias: over sip:172.29.0.20:') -ge 1 ]] ||
  fail "the first request to the alias didn't go over its own connection"

# probe: both start inactive, unpinged; the probes make them active.
pbx b good
echo "probe: before the probes: a $(state "$a"), b $(state "$b")"
[[ $(state "$a") == IX && $(state "$b") == IX ]] || fail "the TLS destinations didn't start inactive and unpinged"
kamcmd htable.seti peer probing 1 >/dev/null
if ! { wait_state "$a" AX && wait_state "$b" AX; }; then
  fail "the TLS destinations didn't go active: a $(state "$a"), b $(state "$b")"
fi
probes=$(pbx_got "OPTIONS sip:$b;transport=tls proto tls" b | wc -l | tr -d ' ')
echo "probe: a $(state "$a"), b $(state "$b"); pbx-b got $probes OPTIONS over TLS"
[[ $probes -ge 1 ]] || fail "pbx-b got no probe over TLS"

# failover
r=$(send 172.29.0.10 "$(request INVITE tls-set-1 'X-Mode: set\r\n')")
echo "failover: a call to the set: ${r:-<none>}"
[[ $r == "SIP/2.0 480 pbx-a" ]] || fail "the call didn't reach pbx-a, the first destination"
docker rm -f fso-tls-pbx-a >/dev/null
wait_state "$a" IX || fail "pbx-a didn't go inactive once stopped: $(state "$a")"
r=$(send 172.29.0.10 "$(request INVITE tls-set-2 'X-Mode: set\r\n')")
echo "failover: pbx-a stopped ($(state "$a")): ${r:-<none>}"
[[ $r == "SIP/2.0 480 pbx-b" ]] || fail "with pbx-a down, the call didn't reach pbx-b"
pbx a good
wait_state "$a" AX || fail "pbx-a didn't come back active: $(state "$a")"
echo "failover: pbx-a back: $(state "$a")"
# A destination whose certificate fails the name check: its handshakes fail with no reply or timeout, and the probes
# still take it out, even with no count yet (as for a destination that has never answered).
pbx a name
kamcmd htable.delete tlsprobe "fail::172.29.0.20:5061" >/dev/null
wait_state "$a" IX || fail "pbx-a with a wrong-name certificate didn't go inactive: $(state "$a")"
echo "failover: pbx-a with a wrong-name certificate: $(state "$a")"
pbx a good
wait_state "$a" AX || fail "pbx-a didn't come back active after its certificate was fixed: $(state "$a")"

# capture
docker rm -f fso-tls-hep >/dev/null
copies=$(grep -ac 'OPTIONS sip:pbx@pbx-a.example SIP/2.0' "$work/out/hep.bin" || true)
echo "capture: HEP copies with pbx-a's OPTIONS in clear: $copies"
[[ $copies -ge 1 ]] || fail "siptrace didn't copy a request that came over TLS in clear"

[[ $(docker inspect -f '{{.RestartCount}} {{.State.Running}}' fso-tls-edge) == "0 true" ]] || fail "the edge restarted"
if [[ $rc == 0 ]]; then
  echo "tls check: ok"
else
  docker logs fso-tls-edge 2>&1 | grep -v "tcp_log_action\|quick connect" | tail -40
  echo "tls check: FAILED"
fi
exit $rc
