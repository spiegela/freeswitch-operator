package controller

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	sipv1alpha1 "github.com/spiegela/freeswitch-operator/api/v1alpha1"
)

// kamailioConfigCases are rendered by TestKamailioConfigRenders and, with KAMAILIO_CFG_OUT set, written out (with
// the pod scripts, under scripts/) for make check-kamailio-cfg to run through kamailio -c in the pinned image.
var kamailioConfigCases = map[string]kamailioConfigData{
	"two-sets": {Name: "edge", SIPPort: 5060, RPCPort: 5070, MetricsPort: 5071, DispatcherList: kamailioDispatcher, TablesDir: cfgTablesDir, Sets: []int32{2, 1}},
	"one-set":  {Name: "edge", SIPPort: 5080, RPCPort: 5071, MetricsPort: 5072, DispatcherList: kamailioDispatcher, TablesDir: cfgTablesDir, Sets: []int32{1}},
	"no-sets":  {Name: "edge", SIPPort: 5060, RPCPort: 5070, MetricsPort: 5071, DispatcherList: kamailioDispatcher, TablesDir: cfgTablesDir},
	"capture": {Name: "edge", SIPPort: 5060, RPCPort: 5070, MetricsPort: 5071, DispatcherList: kamailioDispatcher, TablesDir: cfgTablesDir,
		Sets: []int32{1}, Capture: &sipv1alpha1.SIPCaptureSpec{Address: "call-tracer.monitoring.svc.cluster.local:9060", CaptureID: 7}},
	"tls": {Name: "edge", SIPPort: 5060, RPCPort: 5070, MetricsPort: 5071, DispatcherList: kamailioDispatcher, TablesDir: cfgTablesDir,
		Sets: []int32{1}, TLS: &kamailioTLSConfig{Port: 5061, ServerName: "sbc.example.test"}},
}

// cfgTablesDir is where make check-kamailio-cfg mounts the tables TestKamailioConfigRenders writes: Kamailio loads
// the permissions address table as it starts, so the configs are checked against the operator's own rendering.
const cfgTablesDir = "/cfg/tables"

// writeTables writes the tables a fleet with these claims, routes and Peer sets gets into dir: the version table, the
// address table, the peermatch, peer, route and dialplan tables, and a dispatcher list of the Peers' sets alone.
func writeTables(t *testing.T, dir string, claims []sourceClaim, routes []sipv1alpha1.SIPRoute, sets []dispatchSet, b peerBehaviour, peerSets ...peerSet) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	address, _ := addressTable(claims)
	matches, _ := peerMatchTable(claims)
	list, _ := combineDispatcherLists(nil)
	peerList, _ := peerDispatcherList(peerSets, false)
	list += peerList
	peers, _ := peerTable(peerSets, b.entries, false)
	cred, _ := b.credTable()
	tags := make([]string, 0, len(claims))
	for _, c := range claims {
		tags = append(tags, c.tag)
	}
	names := make([]string, 0, len(peerSets))
	for _, s := range peerSets {
		names = append(names, s.peer.Name)
	}
	rt, _ := renderRoutes(routes, sets, tags, names...)
	dialplan, _ := dialplanTable(b, rt)
	for name, body := range map[string]string{addressTableKey: address, peerMatchTableKey: matches, versionTableKey: versionTable(), dispatcherListKey: list,
		routeTableKey: rt.route, dialplanTableKey: dialplan, peerTableKey: peers, credTableKey: cred} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// checkBehaviour is check-kamailio-behaviour's edge: teamup (the client, 172.30.0.20) writes national numbers, takes
// them as 1 plus 10, is reached as sbc.example.test with credentials, and has its transfers placed at the edge;
// zoomish (the check's peer, .41) is reached as zoom.example.test with callers' names, and has its REFERs passed on but
// for +1900 numbers. Fleet east (set 1) takes E.164, west (set 2) E.164 without the +, with extensions of 4 digits, and
// waits 3 s for a passed REFER's outcome.
func checkBehaviour() ([]*sipv1alpha1.Peer, []dispatchSet, map[string]peerCredentials) {
	dest := []sipv1alpha1.PeerDestination{{URI: "sip:172.30.0.41:5060", HealthCheck: ptr.To(false)}}
	teamup := &sipv1alpha1.Peer{ObjectMeta: metav1.ObjectMeta{Name: "teamup"}, Spec: sipv1alpha1.PeerSpec{Sources: []string{"172.30.0.20/32"}, Destinations: dest,
		Numbers:       &sipv1alpha1.PeerNumbers{Inbound: sipv1alpha1.NumberFormatNational, Outbound: sipv1alpha1.NumberFormatE164NoPlus, CountryCode: "1"},
		Hosts:         &sipv1alpha1.PeerHosts{From: "sbc.example.test"},
		AuthSecretRef: &sipv1alpha1.PeerSecretRef{Name: "teamup"}, Refer: sipv1alpha1.PeerReferEdge}}
	zoomish := &sipv1alpha1.Peer{ObjectMeta: metav1.ObjectMeta{Name: "zoomish"}, Spec: sipv1alpha1.PeerSpec{Sources: []string{"203.0.113.0/28", "172.30.0.41/32"}, Destinations: dest,
		Numbers: &sipv1alpha1.PeerNumbers{Inbound: sipv1alpha1.NumberFormatE164, Outbound: sipv1alpha1.NumberFormatE164},
		Hosts:   &sipv1alpha1.PeerHosts{RequestURI: "zoom.example.test"}, Refer: sipv1alpha1.PeerReferPass,
		ReferAtEdge: &sipv1alpha1.PeerReferAtEdge{Prefixes: []string{"+1900"}}, CallerName: sipv1alpha1.PeerCallerNamePass}}
	fleets := []dispatchSet{{cluster: "east", setID: 1}, {cluster: "west", setID: 2, xfer: &sipv1alpha1.FleetTransfers{NotifySeconds: 3},
		numbers: &sipv1alpha1.FleetNumbers{Format: sipv1alpha1.NumberFormatE164NoPlus, ExtensionDigits: 4}}}
	return []*sipv1alpha1.Peer{teamup, zoomish}, fleets, map[string]peerCredentials{"teamup": {username: "edge", password: "s3cret"}}
}

func TestKamailioConfigRenders(t *testing.T) {
	out := os.Getenv("KAMAILIO_CFG_OUT")
	if out != "" {
		scripts := filepath.Join(out, "scripts")
		if err := os.MkdirAll(scripts, 0o755); err != nil {
			t.Fatal(err)
		}
		for name, body := range buildKamailioScriptsConfigMap(testKamailioCluster()).Data {
			if err := os.WriteFile(filepath.Join(scripts, name), []byte(body), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	if out != "" {
		// tables: two peers on documentation ranges (and IPv6); tables-open: no peers, every source taken;
		// tables-refused: every Peer refused, no source taken;
		// tables-shared: two Peers sharing check-kamailio-trust's client network, one told by a header and one by
		// the called number.
		claims, _ := peerClaims([]sipv1alpha1.TrustedPeer{{Name: "carrier", Addresses: []string{"198.51.100.0/30", "203.0.113.8/29"}}},
			[]sipv1alpha1.Peer{{ObjectMeta: metav1.ObjectMeta{Name: "bench"}, Spec: sipv1alpha1.PeerSpec{Sources: []string{"192.0.2.1/32", "2001:db8::/32", "2001:db8:1::1/128"}}}}, nil)
		writeTables(t, filepath.Join(out, "tables"), claims, nil, nil, peerBehaviour{})
		writeTables(t, filepath.Join(out, "tables-open"), everySource, nil, nil, peerBehaviour{})
		writeTables(t, filepath.Join(out, "tables-refused"), nil, nil, nil, peerBehaviour{})
		shared, _ := peerClaims(nil, []sipv1alpha1.Peer{
			{ObjectMeta: metav1.ObjectMeta{Name: "tenant-a"}, Spec: sipv1alpha1.PeerSpec{Sources: []string{"172.30.0.0/24"},
				Match: &sipv1alpha1.PeerMatch{Header: &sipv1alpha1.PeerHeaderMatch{Name: "X-Tenant", Value: "a"}}}},
			{ObjectMeta: metav1.ObjectMeta{Name: "tenant-n"}, Spec: sipv1alpha1.PeerSpec{Sources: []string{"172.30.0.0/24"},
				Match: &sipv1alpha1.PeerMatch{CalledNumbers: []string{"+1555"}}}},
		}, nil)
		writeTables(t, filepath.Join(out, "tables-shared"), shared, nil, nil, peerBehaviour{})
		// tables-routes: check-kamailio-routes' SIPRoutes, the client network as the Peer bench.
		bench, _ := peerClaims(nil, []sipv1alpha1.Peer{{ObjectMeta: metav1.ObjectMeta{Name: "bench"}, Spec: sipv1alpha1.PeerSpec{Sources: []string{"172.30.0.0/24"}}}}, nil)
		writeTables(t, filepath.Join(out, "tables-routes"), bench, checkRoutes(), []dispatchSet{{cluster: "east", setID: 1}, {cluster: "west", setID: 2}}, peerBehaviour{})
		// tables-destinations: check-kamailio-peers' Peer carrier-a, its sources on a documentation range, with four
		// destinations on the check's network: two probed, then two not.
		carrier := sipv1alpha1.Peer{ObjectMeta: metav1.ObjectMeta{Name: "carrier-a"}, Spec: sipv1alpha1.PeerSpec{Sources: []string{"203.0.113.0/28"},
			Destinations: []sipv1alpha1.PeerDestination{{URI: "sip:172.30.0.41:5060"}, {URI: "sip:172.30.0.42:5060"},
				{URI: "sip:172.30.0.43:5060", HealthCheck: ptr.To(false)}, {URI: "sip:172.30.0.44:5060", HealthCheck: ptr.To(false)}}}}
		claims, _ = peerClaims(nil, []sipv1alpha1.Peer{carrier}, nil)
		// The node's calls to carrier-a come from an inbound route to it, as FreeSWITCH bridges them (X-Edge-Route).
		toA := []sipv1alpha1.SIPRoute{testRoute("dests", 0, sipv1alpha1.SIPRouteRule{Name: "to-a", Matches: []sipv1alpha1.SIPRouteMatch{user("+15550100", "")}, BackendRefs: toPeers("carrier-a")})}
		writeTables(t, filepath.Join(out, "tables-destinations"), claims, toA, nil, peerBehaviour{}, peerSet{peer: &carrier, setID: 100})
		// tables-behaviour: check-kamailio-behaviour's two Peers, both reached at the check's peer (172.30.0.41).
		peers, fleets, creds := checkBehaviour()
		claims, _ = peerClaims(nil, []sipv1alpha1.Peer{*peers[0], *peers[1]}, nil)
		// The nodes' calls to each come from an inbound route to it, as FreeSWITCH bridges them (X-Edge-Route).
		toPeer := []sipv1alpha1.SIPRoute{testRoute("beh", 0,
			sipv1alpha1.SIPRouteRule{Name: "to-teamup", Matches: []sipv1alpha1.SIPRouteMatch{user("+15555550100", "")}, BackendRefs: toPeers("teamup")},
			sipv1alpha1.SIPRouteRule{Name: "to-zoomish", Matches: []sipv1alpha1.SIPRouteMatch{user("+15555550101", "")}, BackendRefs: toPeers("zoomish")},
			sipv1alpha1.SIPRouteRule{Name: "to-east", Matches: []sipv1alpha1.SIPRouteMatch{user("+15555550177", "")},
				BackendRefs: []sipv1alpha1.SIPRouteBackendRef{{Kind: sipv1alpha1.SIPRouteBackendFleet, Name: "east"}}})}
		writeTables(t, filepath.Join(out, "tables-behaviour"), claims, toPeer, fleets, renderPeerBehaviour(peers, fleets, creds),
			peerSet{peer: peers[0], setID: 100}, peerSet{peer: peers[1], setID: 101})
		// tables-outbound: check-kamailio-outbound's routes and Peers (checkOutbound).
		routes, opeers, ofleets, osets, ocred := checkOutbound()
		ob := renderPeerBehaviour(opeers, ofleets, nil)
		ob.cred = ocred
		writeTables(t, filepath.Join(out, "tables-outbound"), everySource, routes, ofleets, ob, osets...)
		// tables-srtp: check-kamailio-srtp's Peers, one for each spec.media.encryption (checkSRTP).
		sroutes, speers, ssets := checkSRTP()
		east := []dispatchSet{{cluster: "east", setID: 1}}
		claims, _ = peerClaims(nil, speers, nil)
		srefs := make([]*sipv1alpha1.Peer, 0, len(ssets))
		for _, s := range ssets {
			srefs = append(srefs, s.peer)
		}
		writeTables(t, filepath.Join(out, "tables-srtp"), claims, sroutes, east, renderPeerBehaviour(srefs, east, nil), ssets...)
		writeSRTPCall(t, filepath.Join(out, "tables-srtp-call"))
		// The tls case's listener and profiles, in the two tables every case is checked with: one TLS Peer with its
		// own CA, one on the public roots.
		later := testNow.Add(365 * 24 * time.Hour)
		root, _ := newTestCert(t, "root", nil, true, nil, later)
		leaf, key := newTestCert(t, "sbc", root, false, []string{"sbc.example.test"}, later)
		tlsPeers := []*sipv1alpha1.Peer{
			{ObjectMeta: metav1.ObjectMeta{Name: "pbx"}, Spec: sipv1alpha1.PeerSpec{Transport: ptr.To(sipv1alpha1.PeerTransportTLS),
				TLS: &sipv1alpha1.PeerTLS{CASecretRef: &sipv1alpha1.PeerSecretRef{Name: "pbx-ca"}, Verify: sipv1alpha1.PeerTLSVerifyChainOnly}}},
			{ObjectMeta: metav1.ObjectMeta{Name: "carrier"}, Spec: sipv1alpha1.PeerSpec{Transport: ptr.To(sipv1alpha1.PeerTransportTLS)}},
		}
		tt := renderTLSTables(cfgTablesDir, &servedCertificate{cert: slices.Concat(leaf.pem, root.pem), key: key}, tlsPeers, map[string][]byte{"pbx": root.pem})
		tt.files[tlsCertKey], tt.files[tlsKeyKey] = string(slices.Concat(leaf.pem, root.pem)), string(key)
		for _, dir := range []string{"tables", "tables-open"} {
			for name, body := range tt.files {
				if err := os.WriteFile(filepath.Join(out, dir, name), []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	for name, d := range kamailioConfigCases {
		cfg, err := renderKamailioConfig(d)
		if err != nil {
			t.Fatal(err)
		}
		if out != "" {
			if err := os.WriteFile(filepath.Join(out, name+".cfg"), []byte(cfg), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if strings.Contains(cfg, "<no value>") || strings.Contains(cfg, "{{") {
			t.Fatalf("%s: unfilled template value", name)
		}
	}
}

func TestKamailioConfigRouting(t *testing.T) {
	cfg, err := renderKamailioConfig(kamailioConfigCases["two-sets"])
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`$var(ds) = "2=4;1=4";`, // priority order, as spec.dispatch lists them
		`ds_select_routes("$var(ds)", "0")`,
		"if (route(SIPROUTE))",
		`if (ds_is_active("2"))`,
		`if (ds_is_active("1"))`,
		"listen=tcp:PRIVATE_ADDR:RPC_PORT",
		"listen=tcp:PRIVATE_ADDR:METRICS_PORT",
		"#!define METRICS_PORT 5071",
		"if (!route(DISPLAY_NAMES))",
		`prom_counter_inc("silent_drops_total", "1", "request")`,
		"#!define SIP_PORT 5060",
		`modparam("dispatcher", "ds_probing_mode", 3)`,
		`#!define DISPATCHER_LIST "` + kamailioDispatcher + `"`,
	} {
		if !strings.Contains(cfg, want) {
			t.Errorf("rendered config lacks %q", want)
		}
	}
	// A node's request over TCP comes from an ephemeral port: our nodes are matched on the address alone.
	// Only the FreeSWITCH sets are our nodes: a Peer's destinations are sets too.
	if strings.Contains(cfg, "ds_is_from_list()") || strings.Contains(cfg, `ds_is_from_list("-1"`) ||
		!strings.Contains(cfg, `	if (ds_is_from_list("2", "3")) {`) || !strings.Contains(cfg, `	if (ds_is_from_list("1", "3")) {`) {
		t.Error(`every "from our nodes" check must ignore the port, and look at the FreeSWITCH sets alone`)
	}
	// HTTP on the public SIP port gets no answer at all.
	rpc := cfg[strings.Index(cfg, "if ($Rp != RPC_PORT) {"):]
	if rpc = rpc[:strings.Index(rpc, "}")]; strings.Contains(rpc, "xhttp_reply") {
		t.Errorf("HTTP to a port other than RPC_PORT is answered:\n%s", rpc)
	}
	none, err := renderKamailioConfig(kamailioConfigCases["no-sets"])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(none, "ds_select_routes") || !strings.Contains(none, "spec.dispatch is empty") {
		t.Error("with no sets every new call gets 503")
	}
}

func TestKamailioConfigPeers(t *testing.T) {
	cfg, err := renderKamailioConfig(kamailioConfigCases["one-set"])
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`loadmodule "db_text.so"`,
		`loadmodule "permissions.so"`,
		`modparam("db_text", "db_mode", 1)`, // or a reload reads db_text's cached copy
		`modparam("permissions", "load_backends", 1)`,
		`#!define TABLES_URL "text:///cfg/tables"`,
		`$var(nodeset) = $sht(admitted=>$si);`, // a node recovering its calls is ours before the list has it
		`if (!allow_source_address("1")) {`,
		`prom_counter_inc("rejected_requests_total", "1", "untrusted_source");`,
		`remove_hf_re("^X-Edge-");`,
		`append_hf("X-Edge-Peer: $avp(peer)\r\n");`,
	} {
		if !strings.Contains(cfg, want) {
			t.Errorf("rendered config lacks %q", want)
		}
	}
	// The check comes first: an unknown source gets no answer at all, not even 483 or 416.
	if strings.Index(cfg, "allow_source_address") > strings.Index(cfg, "mf_process_maxfwd_header") {
		t.Error("the source check must come before anything that answers")
	}
	// The tag is stamped after any forged one is removed, and only on the way to FreeSWITCH.
	if strings.Index(cfg, "append_hf(\"X-Edge-Peer") < strings.Index(cfg, "remove_hf_re") ||
		strings.Index(cfg, "append_hf(\"X-Edge-Peer") > strings.Index(cfg, "ds_select_routes") {
		t.Error("X-Edge-Peer must be added after X-Edge-* is removed, and before dispatching")
	}
	if strings.Contains(cfg, "ipops") {
		t.Error("sources come from the address table, not the config")
	}
}

func TestKamailioConfigPeerDestinations(t *testing.T) {
	cfg, err := renderKamailioConfig(kamailioConfigCases["one-set"])
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`modparam("htable", "htable", "peer=>size=8;dbtable=peer;")`,
		`modparam("xhttp_prom", "prom_gauge", "name=peer_destination_up; label=peer:uri")`,
		`listen=udp:BIND_ADDR:SIP_PORT advertise PUBLIC_ADDR:SIP_PORT name "public"`,
		`listen=udp:0.0.0.0:SIP_PORT advertise PUBLIC_ADDR:SIP_PORT name "public"`,
		`prom_gauge_set("peer_destination_up", "0", "$sht(peer=>dst::$ru)", "$ru");`,
		`prom_gauge_set("peer_destination_up", "1", "$sht(peer=>dst::$ru)", "$ru");`,
		`if (!ds_select_domain("$var(set)", "8")) {`,
		`if (ds_next_domain()) {`,
	} {
		if !strings.Contains(cfg, want) {
			t.Errorf("rendered config lacks %q", want)
		}
	}
	// Only a node's request goes to a Peer's set: a peer's requests take the inbound path.
	node := cfg[strings.Index(cfg, "	if (route(FROM_NODE)) {"):]
	if node = node[:strings.Index(node, "\n\t}\n")]; !strings.Contains(node, "route(PEER_SET);") {
		t.Errorf("a node's request isn't offered to the Peers' sets:\n%s", node)
	}
	if strings.Count(cfg, "route(PEER_SET)") != 1 {
		t.Error("route(PEER_SET) belongs on the node's path alone")
	}
}

func TestKamailioConfigCapture(t *testing.T) {
	cfg, err := renderKamailioConfig(kamailioConfigCases["capture"])
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`loadmodule "siptrace.so"`,
		`modparam("siptrace", "duplicate_uri", "sip:call-tracer.monitoring.svc.cluster.local:9060")`,
		`modparam("siptrace", "hep_version", 3)`,
		`modparam("siptrace", "hep_capture_id", 7)`,
		`modparam("siptrace", "trace_mode", 1)`,
	} {
		if !strings.Contains(cfg, want) {
			t.Errorf("rendered config lacks %q", want)
		}
	}
	d := kamailioConfigCases["capture"]
	d.Capture = &sipv1alpha1.SIPCaptureSpec{Address: "10.0.0.5:9060"}
	if cfg, _ = renderKamailioConfig(d); !strings.Contains(cfg, `modparam("siptrace", "hep_capture_id", 1)`) {
		t.Error("an unset capture ID should be 1")
	}
	none, err := renderKamailioConfig(kamailioConfigCases["one-set"])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(none, "siptrace") {
		t.Error("without spec.capture the config loads siptrace")
	}
}
