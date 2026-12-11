/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	sipv1alpha1 "github.com/spiegela/freeswitch-operator/api/v1alpha1"
)

func tlsPeer(name string, tls *sipv1alpha1.PeerTLS, uris ...string) *sipv1alpha1.Peer {
	p := &sipv1alpha1.Peer{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: sipv1alpha1.PeerSpec{Transport: ptr.To(sipv1alpha1.PeerTransportTLS), TLS: tls}}
	for _, u := range uris {
		p.Spec.Destinations = append(p.Spec.Destinations, sipv1alpha1.PeerDestination{URI: u})
	}
	return p
}

func TestRenderTLSTables(t *testing.T) {
	later := testNow.Add(24 * time.Hour)
	root, _ := newTestCert(t, "root", nil, true, nil, later)
	other, _ := newTestCert(t, "other", nil, true, nil, later)
	served := &servedCertificate{cert: root.pem}
	plain := &sipv1alpha1.Peer{ObjectMeta: metav1.ObjectMeta{Name: "plain"}}
	peers := []*sipv1alpha1.Peer{
		tlsPeer("pbx", &sipv1alpha1.PeerTLS{CASecretRef: &sipv1alpha1.PeerSecretRef{Name: "ca"}, Verify: sipv1alpha1.PeerTLSVerifyChainOnly, Ciphers: []string{"AES128-SHA"}}),
		tlsPeer("carrier", nil),
		tlsPeer("lost", &sipv1alpha1.PeerTLS{CASecretRef: &sipv1alpha1.PeerSecretRef{Name: "gone"}, Verify: sipv1alpha1.PeerTLSVerifyNone}),
		plain,
	}
	tt := renderTLSTables("/t", served, peers, map[string][]byte{"pbx": root.pem})
	cfg := tt.files[tlsConfigKey]
	for _, want := range []string{
		"[server:default]\nmethod = TLSv1.2+\ncertificate = /t/tls.crt\nprivate_key = /t/tls.key\nverify_certificate = no\n",
		"cipher_list = " + tlsDefaultCiphers + ":AES128-SHA\n\n[client:default]", // the listener takes every Peer's suites
		// A Peer on the public roots, its name checked.
		"server_id = carrier\nserver_name = carrier.peer.invalid\nmethod = TLSv1.2+\nverify_certificate = yes\nrequire_certificate = yes\nverify_server_name = yes\nca_list = " + tlsSystemRoots,
		// Its own CA, the chain alone.
		"server_id = pbx\nserver_name = pbx.peer.invalid\nmethod = TLSv1.2+\nverify_certificate = yes\nrequire_certificate = yes\nverify_server_name = no\nca_list = /t/ca-pbx.pem\ncipher_list = " + tlsDefaultCiphers + ":AES128-SHA\n",
		// An unresolved CA: no ca_list, so nothing is trusted.
		"server_id = lost\nserver_name = lost.peer.invalid\nmethod = TLSv1.2+\nverify_certificate = no\nrequire_certificate = no\nverify_server_name = no\ncipher_list = " + tlsDefaultCiphers + "\n",
	} {
		if !strings.Contains(cfg, want) {
			t.Errorf("tls.cfg lacks %q:\n%s", want, cfg)
		}
	}
	if strings.Contains(cfg, "plain") || tt.files["ca-pbx.pem"] != string(root.pem) || tt.files[tt.reloadKey] != cfg || !strings.HasPrefix(tt.reloadKey, "tls-") {
		t.Errorf("files: %v, reload key %s", slices.Sorted(maps.Keys(tt.files)), tt.reloadKey)
	}
	if !slices.Equal(tt.legacy["AES128-SHA"], []string{"pbx"}) {
		t.Errorf("legacy suites: %v", tt.legacy)
	}

	// Parsed back from the ConfigMap, the profiles are what was rendered: nothing changed.
	if got := changedTLSPeers(tlsProfilesOf(cfg, tt.files), tt.profiles); len(got) != 0 {
		t.Errorf("unchanged profiles reported changed: %v", got)
	}
	// A new CA under the same file name changes pbx's profile and the reload key, and nothing else.
	again := renderTLSTables("/t", served, peers, map[string][]byte{"pbx": other.pem})
	if got := changedTLSPeers(tt.profiles, again.profiles); !slices.Equal(got, []string{"pbx"}) {
		t.Errorf("changed after a new CA: %v", got)
	}
	if again.reloadKey == tt.reloadKey {
		t.Error("a new CA must give the reload copy a new name")
	}
	// A new served certificate changes no profile, but the reload key.
	if renewed := renderTLSTables("/t", &servedCertificate{cert: other.pem}, peers, map[string][]byte{"pbx": root.pem}); renewed.reloadKey == tt.reloadKey ||
		len(changedTLSPeers(tt.profiles, renewed.profiles)) != 0 {
		t.Error("a renewed certificate must reload the listener alone")
	}
	// A Peer that is new, or gone, has no connection to close.
	if got := changedTLSPeers(map[string]string{"gone": "x"}, map[string]string{"new": "y"}); len(got) != 0 {
		t.Errorf("new or gone Peers reported changed: %v", got)
	}
}

func TestTLSDestinations(t *testing.T) {
	sets := []peerSet{
		{peer: tlsPeer("pbx", nil, "sip:10.0.0.1:5061", "sips:pbx.example.test", "sip:user@[2001:db8::1]:5062;transport=tls"), setID: 100},
		{peer: tlsPeer("other", nil, "sip:10.0.0.9:5061"), setID: 101},
	}
	got := tlsDestinations(sets, []string{"pbx"})
	if want := []string{"10.0.0.1:5061", "pbx.example.test:5061", "[2001:db8::1]:5062"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestPeerDispatcherListTLS(t *testing.T) {
	p := tlsPeer("pbx", nil, "sip:10.0.0.1:5061", "sip:10.0.0.2:5061;transport=TLS")
	udp := &sipv1alpha1.Peer{ObjectMeta: metav1.ObjectMeta{Name: "udp"}, Spec: sipv1alpha1.PeerSpec{Destinations: []sipv1alpha1.PeerDestination{{URI: "sip:10.0.0.3"}}}}
	sets := []peerSet{{peer: p, setID: 100}, {peer: udp, setID: 101}}
	on, uris := peerDispatcherList(sets, true)
	for _, want := range []string{
		"100 sip:10.0.0.1:5061;transport=tls 0 2 duid=pbx-0;sockname=public-tls\n", // probed by route[TLS_PROBE], not the dispatcher
		"100 sip:10.0.0.2:5061;transport=TLS 0 1 duid=pbx-1;sockname=public-tls\n",
		"101 sip:10.0.0.3 " + kamailioProbingFlag + " 1 duid=udp-0;sockname=public\n",
	} {
		if !strings.Contains(on, want) {
			t.Errorf("list lacks %q:\n%s", want, on)
		}
	}
	if uris[100][0] != "sip:10.0.0.1:5061;transport=tls" {
		t.Errorf("uris: %v", uris)
	}
	// Before a certificate is served there is no TLS socket: the Peer's destinations are inactive.
	if off, _ := peerDispatcherList(sets, false); !strings.Contains(off, "100 sip:10.0.0.1:5061;transport=tls 1 2 duid=pbx-0;sockname=public\n") {
		t.Errorf("without the listener:\n%s", off)
	}
}

func TestTLSConfigOf(t *testing.T) {
	kc := &sipv1alpha1.KamailioCluster{Spec: sipv1alpha1.KamailioClusterSpec{TLS: &sipv1alpha1.KamailioTLSSpec{ServerName: "sbc.example.test"}}}
	cfg := resolveKamailio(kc)
	if tlsConfigOf(kc, cfg, nil) != nil {
		t.Error("no listener until a certificate is served")
	}
	if got := tlsConfigOf(kc, cfg, &servedCertificate{}); got == nil || got.Port != 5061 || got.ServerName != "sbc.example.test" {
		t.Errorf("got %+v", got)
	}
}

func TestTLSSharedDestinations(t *testing.T) {
	plain := &sipv1alpha1.Peer{ObjectMeta: metav1.ObjectMeta{Name: "plain"}, Spec: sipv1alpha1.PeerSpec{Destinations: []sipv1alpha1.PeerDestination{{URI: "sip:10.0.0.1:5061"}}}}
	got := tlsSharedDestinations([]peerSet{
		{peer: tlsPeer("a", nil, "sip:10.0.0.1:5061", "sip:10.0.0.2")},
		{peer: tlsPeer("b", nil, "sips:10.0.0.1;transport=tls")},
		{peer: tlsPeer("c", nil, "sip:10.0.0.3:5061")},
		{peer: plain},
	})
	if len(got) != 2 || !strings.Contains(got["a"], "10.0.0.1:5061 (Peer b)") || !strings.Contains(got["b"], "10.0.0.1:5061 (Peer a)") {
		t.Errorf("got %v", got)
	}
}
