package controller

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	sipv1alpha1 "github.com/spiegela/freeswitch-operator/api/v1alpha1"
)

// checkSRTP is check-kamailio-srtp's edge: a Peer for each spec.media.encryption, called at +1551 (required), +1552
// (optional) and +1553 (none), and at +1554 the required one, then the none one.
func checkSRTP() (routes []sipv1alpha1.SIPRoute, peers []sipv1alpha1.Peer, sets []peerSet) {
	for i, enc := range []sipv1alpha1.MediaEncryption{sipv1alpha1.MediaEncryptionRequired, sipv1alpha1.MediaEncryptionOptional, sipv1alpha1.MediaEncryptionNone} {
		addr := "172.30.55.4" + string(rune('1'+i))
		peers = append(peers, sipv1alpha1.Peer{ObjectMeta: metav1.ObjectMeta{Name: strings.ToLower(string(enc))}, Spec: sipv1alpha1.PeerSpec{
			Sources: []string{addr + "/32"}, Media: &sipv1alpha1.PeerMedia{Encryption: enc},
			Destinations: []sipv1alpha1.PeerDestination{{URI: "sip:" + addr + ":5060", HealthCheck: ptr.To(false)}}}})
	}
	for i := range peers {
		sets = append(sets, peerSet{peer: &peers[i], setID: int32(100 + i)})
	}
	rule := func(name, prefix string, to ...string) sipv1alpha1.SIPRouteRule {
		return sipv1alpha1.SIPRouteRule{Name: name, Matches: []sipv1alpha1.SIPRouteMatch{outMatch(prefix, "", "")},
			Filters: []sipv1alpha1.SIPRouteFilter{callerID("+15550100", "+15550100")}, BackendRefs: toPeers(to...)}
	}
	routes = []sipv1alpha1.SIPRoute{testRoute("srtp", 0, rule("required", "+1551", "required"), rule("optional", "+1552", "optional"),
		rule("none", "+1553", "none"), rule("failover", "+1554", "required", "none"))}
	return routes, peers, sets
}

// writeSRTPCall writes check-srtp-call's tables into dir: a fleet at .20, and two TLS Peers in one container, pbx (.30,
// Required, called at +1551) and flexible (.31, Optional, at +1552), their certificate from the root the edge trusts.
func writeSRTPCall(t *testing.T, dir string) {
	t.Helper()
	later := time.Now().Add(24 * time.Hour)
	root, _ := newTestCert(t, "root", nil, true, nil, later)
	edge, edgeKey := newTestCert(t, "sbc", root, false, []string{"sbc.example.test"}, later)
	pbx, pbxKey := newTestCert(t, "pbx", root, false, []string{"pbx.example.test"}, later)
	peer := func(name, addr string, enc sipv1alpha1.MediaEncryption) *sipv1alpha1.Peer {
		p := tlsPeer(name, &sipv1alpha1.PeerTLS{ServerName: "pbx.example.test", CASecretRef: &sipv1alpha1.PeerSecretRef{Name: "ca"}}, "sip:"+addr+":5061")
		p.Spec.Sources, p.Spec.Media = []string{addr + "/32"}, &sipv1alpha1.PeerMedia{Encryption: enc}
		return p
	}
	peers := []*sipv1alpha1.Peer{peer("pbx", "172.30.56.30", sipv1alpha1.MediaEncryptionRequired), peer("flexible", "172.30.56.31", sipv1alpha1.MediaEncryptionOptional)}
	sets := []peerSet{{peer: peers[0], setID: 100}, {peer: peers[1], setID: 101}}
	fleet := []dispatchSet{{cluster: "east", setID: 1}}
	routes, _, _ := checkSRTP()
	routes[0].Spec.Rules = routes[0].Spec.Rules[:2]
	routes[0].Spec.Rules[0].BackendRefs, routes[0].Spec.Rules[1].BackendRefs = toPeers("pbx"), toPeers("flexible")
	claims, _ := peerClaims(nil, []sipv1alpha1.Peer{*peers[0], *peers[1]}, nil)
	b := renderPeerBehaviour(peers, fleet, nil)
	writeTables(t, dir, claims, routes, fleet, b, sets...)

	served := slices.Concat(edge.pem, root.pem)
	tt := renderTLSTables(cfgTablesDir, &servedCertificate{cert: served, key: edgeKey}, peers, map[string][]byte{"pbx": root.pem, "flexible": root.pem})
	list, _ := peerDispatcherList(sets, true)
	table, _ := peerTable(sets, b.entries, true)
	maps.Copy(tt.files, map[string]string{tlsCertKey: string(served), tlsKeyKey: string(edgeKey), peerTableKey: table,
		dispatcherListKey: "1 sip:172.30.56.20:5060 0 0\n" + list,
		"root.pem":        string(root.pem), "pbx.crt": string(pbx.pem), "pbx.key": string(pbxKey)})
	for name, body := range tt.files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPlainMediaPeers(t *testing.T) {
	_, peers, _ := checkSRTP()
	bare := sipv1alpha1.Peer{ObjectMeta: metav1.ObjectMeta{Name: "bare"}}
	excused := sipv1alpha1.Peer{ObjectMeta: metav1.ObjectMeta{Name: "excused"}, Spec: sipv1alpha1.PeerSpec{Media: &sipv1alpha1.PeerMedia{PlainRTPReason: "RA-12"}}}
	peers = append(peers, excused, bare)

	plain, refused := plainMediaPeers(nil, peers)
	got := make([]string, 0, len(plain))
	for _, p := range plain {
		got = append(got, p.Name+"/"+string(p.Encryption)+"/"+p.Reason)
	}
	if want := "bare/None/ excused/None/RA-12 none/None/ optional/Optional/"; strings.Join(got, " ") != want {
		t.Errorf("plain peers %q, want %q", strings.Join(got, " "), want)
	}
	if len(refused) != 0 {
		t.Errorf("with no floor, refused %v", refused)
	}
	_, refused = plainMediaPeers(&sipv1alpha1.KamailioMediaSpec{MinimumEncryption: sipv1alpha1.MinimumEncryptionRequired}, peers)
	if len(refused) != 3 || refused["bare"] == "" || refused["none"] == "" || refused["optional"] == "" {
		t.Errorf("refused %v, want bare, none and optional", refused)
	}
}

func TestSetMediaEncrypted(t *testing.T) {
	for _, tc := range []struct {
		media       *sipv1alpha1.PeerMedia
		ciphers     []string
		reason, say string
		weak        bool
	}{
		{reason: "PlainRTP", ciphers: []string{"AES256-SHA"}},
		{media: &sipv1alpha1.PeerMedia{PlainRTPReason: "RA-12"}, reason: "PlainRTP", say: "RA-12"},
		{media: &sipv1alpha1.PeerMedia{Encryption: sipv1alpha1.MediaEncryptionOptional}, reason: "PlainRTPPossible"},
		{media: &sipv1alpha1.PeerMedia{Encryption: sipv1alpha1.MediaEncryptionRequired}, reason: "SRTPRequired", ciphers: []string{"ECDHE-RSA-AES256-SHA384"}},
		{media: &sipv1alpha1.PeerMedia{Encryption: sipv1alpha1.MediaEncryptionRequired}, reason: "SRTPRequired", ciphers: []string{"AES256-SHA"}, weak: true},
	} {
		p := &sipv1alpha1.Peer{Spec: sipv1alpha1.PeerSpec{Media: tc.media, TLS: &sipv1alpha1.PeerTLS{Ciphers: tc.ciphers}}}
		var st sipv1alpha1.PeerStatus
		setMediaEncrypted(&st, p)
		c := meta.FindStatusCondition(st.Conditions, sipv1alpha1.PeerMediaEncrypted)
		if c == nil || c.Reason != tc.reason || !strings.Contains(c.Message, tc.say) || (c.Status == metav1.ConditionTrue) != (tc.reason == "SRTPRequired") {
			t.Errorf("%+v: %+v", tc, c)
		}
		if got := meta.IsStatusConditionFalse(st.Conditions, sipv1alpha1.PeerTLSForwardSecrecy); got != tc.weak {
			t.Errorf("%+v: TLSForwardSecrecy False is %v", tc, got)
		}
	}
}
