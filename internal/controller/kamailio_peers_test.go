package controller

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	sipv1alpha1 "github.com/spiegela/freeswitch-operator/api/v1alpha1"
)

func TestDBTextTable(t *testing.T) {
	got := dbtextTable("id(int,auto) key(string) tag(string,null)", [][]string{
		{"1", "carrier-a::refer", "edge"},
		{"2", `sip:[2001:db8::1]:5060;a\b`, ""},
	})
	want := "id(int,auto) key(string) tag(string,null)\n" +
		"1:carrier-a\\:\\:refer:edge\n" +
		"2:sip\\:[2001\\:db8\\:\\:1]\\:5060;a\\\\b:\n" // NULL, and a newline after the last row too
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

func TestAddressTable(t *testing.T) {
	if content, want := addressTable(nil); strings.Count(content, "\n") != 1 || len(want) != 0 {
		t.Errorf("with no claims no source is taken: want %v\n%s", want, content)
	}
	content, want := addressTable(everySource)
	if !strings.Contains(content, "1:1:0.0.0.0:1:0:\n") || !strings.Contains(content, "4:1:8000\\:\\::1:0:\n") {
		t.Errorf("open to all, every source is taken, untagged:\n%s", content)
	}
	if len(want) != 4 {
		t.Errorf("want %v", want)
	}
	content, want = addressTable([]sourceClaim{{tag: "carrier", sources: parseSources([]string{"198.51.100.7/32", "2001:db8::/32"}, nil)}})
	for _, row := range []string{"1:1:198.51.100.7:32:0:carrier\n", "2:1:2001\\:db8\\:\\::32:0:carrier\n"} {
		if !strings.Contains(content, row) {
			t.Errorf("lacks %q:\n%s", row, content)
		}
	}
	if strings.Join(want, ",") != "198.51.100.7/32 carrier,2001:db8::/32 carrier" {
		t.Errorf("want %v", want)
	}
}

func TestPeerClaims(t *testing.T) {
	at := func(s int) metav1.Time { return metav1.NewTime(time.Unix(int64(s), 0)) }
	peer := func(name string, created int, sources ...string) sipv1alpha1.Peer {
		return sipv1alpha1.Peer{ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: at(created)}, Spec: sipv1alpha1.PeerSpec{Sources: sources}}
	}
	claims, conflicts := peerClaims(
		[]sipv1alpha1.TrustedPeer{{Name: "old", Addresses: []string{"10.0.0.0/8"}}, {Name: "older", Addresses: []string{"10.1.0.0/16"}}},
		[]sipv1alpha1.Peer{
			peer("newer", 20, "192.0.2.0/24"),                     // overlaps first, which is older: left out
			peer("first", 10, "192.0.2.128/25"),                   // kept
			peer("inside", 5, "10.2.0.0/16"),                      // inside a trustedPeers entry: left out
			peer("apart", 30, "198.51.100.0/24"),                  // kept
			peer("twice", 40, "203.0.113.0/24", "203.0.113.1/32"), // overlapping itself is fine
		}, nil)
	tags := make([]string, 0, len(claims))
	for _, c := range claims {
		tags = append(tags, c.tag)
	}
	if got := strings.Join(tags, ","); got != "old,older,first,apart,twice" {
		t.Errorf("claims %s", got)
	}
	if len(conflicts) != 2 || !strings.Contains(conflicts["newer"], "first claimed first") || !strings.Contains(conflicts["inside"], "old claimed first") {
		t.Errorf("conflicts %v", conflicts)
	}
}

func TestPeerClaimsShared(t *testing.T) {
	at := func(s int) metav1.Time { return metav1.NewTime(time.Unix(int64(s), 0)) }
	hdr := func(v string) *sipv1alpha1.PeerMatch {
		return &sipv1alpha1.PeerMatch{Header: &sipv1alpha1.PeerHeaderMatch{Name: "X-Twilio-AccountSid", Value: v}}
	}
	num := func(n ...string) *sipv1alpha1.PeerMatch { return &sipv1alpha1.PeerMatch{CalledNumbers: n} }
	peer := func(name string, created int, m *sipv1alpha1.PeerMatch, sources ...string) sipv1alpha1.Peer {
		return sipv1alpha1.Peer{ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: at(created)}, Spec: sipv1alpha1.PeerSpec{Sources: sources, Match: m}}
	}
	claims, conflicts := peerClaims(nil, []sipv1alpha1.Peer{
		peer("twilio-a", 1, hdr("AC1"), "54.172.60.0/30"),
		peer("twilio-b", 2, hdr("AC2"), "54.172.60.0/30"),        // another value: shared
		peer("twilio-dup", 3, hdr("AC1"), "54.172.60.0/30"),      // twilio-a's rule: conflicted
		peer("zoom", 4, num("+1555", "+1666"), "54.172.60.0/30"), // numbers, apart from headers: shared
		peer("zoom-dup", 5, num("+1666"), "54.172.60.0/30"),      // zoom's prefix: conflicted
		peer("zoom-longer", 6, num("+15550"), "54.172.60.0/30"),  // a longer prefix: shared, the longest wins
		peer("plain", 7, nil, "54.172.60.1/32"),                  // no rule: conflicted
		peer("wider", 8, hdr("AC9"), "54.172.60.0/24"),           // another CIDR over the shared one: conflicted
		peer("named", 9, hdr("AC8"), "voice.example.com"),        // resolves into the shared CIDR: conflicted
	}, map[string][]netip.Addr{"voice.example.com": {netip.MustParseAddr("54.172.60.2")}})
	tags := make([]string, 0, len(claims))
	for _, c := range claims {
		tags = append(tags, c.tag)
	}
	if got := strings.Join(tags, ","); got != "twilio-a,twilio-b,zoom,zoom-longer" {
		t.Errorf("claims %s", got)
	}
	for name, want := range map[string]string{
		"twilio-dup": "picks out the same requests", "zoom-dup": "picks out the same requests",
		"plain": "each need spec.match", "wider": "must name the same CIDRs", "named": "must name the same CIDRs",
	} {
		if !strings.Contains(conflicts[name], want) {
			t.Errorf("%s: conflict %q, want it to say %q", name, conflicts[name], want)
		}
	}
	if len(conflicts) != 5 {
		t.Errorf("conflicts %v", conflicts)
	}

	_, rows := addressTable(claims)
	if want := []string{"54.172.60.0/30 ~54.172.60.0/30"}; !slices.Equal(rows, want) {
		t.Errorf("address rows %v, want %v", rows, want)
	}
	content, entries := peerMatchTable(claims)
	wantEntries := []string{
		"~54.172.60.0/30::h::0=X-Twilio-AccountSid",
		"~54.172.60.0/30::hv::X-Twilio-AccountSid::AC1=twilio-a",
		"~54.172.60.0/30::hv::X-Twilio-AccountSid::AC2=twilio-b",
		"~54.172.60.0/30::n::+1555=zoom",
		"~54.172.60.0/30::n::+15550=zoom-longer",
		"~54.172.60.0/30::n::+1666=zoom",
	}
	if !slices.Equal(entries, wantEntries) {
		t.Errorf("peermatch entries\n%v\nwant\n%v", entries, wantEntries)
	}
	if !strings.Contains(content, "\n1:~54.172.60.0/30\\:\\:h\\:\\:0:0:0:X-Twilio-AccountSid:0\n") {
		t.Errorf("peermatch table\n%s", content)
	}
	if content, entries := peerMatchTable(nil); len(entries) != 0 || strings.Count(content, "\n") != 1 {
		t.Errorf("no shared sources: %q %v", content, entries)
	}
}

func TestParseSourcesNames(t *testing.T) {
	got := parseSources([]string{"10.0.0.0/8", "sip.example.com", "missing.example.com"}, map[string][]netip.Addr{
		"sip.example.com": {netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("2001:db8::1"), netip.MustParseAddr("192.0.2.1")},
	})
	want := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("192.0.2.1/32"), netip.MustParsePrefix("2001:db8::1/128")}
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

var _ = Describe("KamailioCluster peers", func() {
	ctx := context.Background()
	reconcile1 := func(r *KamailioClusterReconciler, ns string) {
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: "proxy"}})
		Expect(err).NotTo(HaveOccurred())
	}
	tables := func(ns string) map[string]string {
		var cm corev1.ConfigMap
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "proxy-kamailio-dispatcher"}, &cm)).To(Succeed())
		return cm.Data
	}
	template := func(ns string) string {
		var sts appsv1.StatefulSet
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "proxy-kamailio"}, &sts)).To(Succeed())
		return sts.Annotations[templateHashAnnotation]
	}
	proxy := func(ns string) *sipv1alpha1.KamailioCluster {
		var kc sipv1alpha1.KamailioCluster
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "proxy"}, &kc)).To(Succeed())
		return &kc
	}
	accepted := func(ns, name string) *metav1.Condition {
		var p sipv1alpha1.Peer
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, &p)).To(Succeed())
		for _, s := range p.Status.Parents {
			if s.ParentRef.Name == "proxy" {
				return meta.FindStatusCondition(s.Conditions, sipv1alpha1.PeerAccepted)
			}
		}
		return nil
	}
	newPeer := func(ns, name string, sources ...string) *sipv1alpha1.Peer {
		return &sipv1alpha1.Peer{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: sipv1alpha1.PeerSpec{ParentRefs: []sipv1alpha1.PeerParentRef{{Name: "proxy"}}, Sources: sources}}
	}

	It("upgrades a cluster with trustedPeers with no change in who it takes, and marks the field Deprecated", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, newProxy(ns, func(kc *sipv1alpha1.KamailioCluster) {
			kc.Spec.TrustedPeers = []sipv1alpha1.TrustedPeer{
				{Name: "twilio", Addresses: []string{"54.172.60.0/30", "54.244.51.0/30"}},
				{Name: "bench", Addresses: []string{"10.244.0.0/16", "2001:db8::/32"}},
			}
		}))).To(Succeed())
		r := &KamailioClusterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		reconcile1(r, ns)

		By("each entry's CIDRs, and nothing else, are the address table's, tagged with the entry's name")
		_, want := addressTable([]sourceClaim{
			{tag: "twilio", sources: parseSources([]string{"54.172.60.0/30", "54.244.51.0/30"}, nil)},
			{tag: "bench", sources: parseSources([]string{"10.244.0.0/16", "2001:db8::/32"}, nil)},
		})
		Expect(want).To(ConsistOf("54.172.60.0/30 twilio", "54.244.51.0/30 twilio", "10.244.0.0/16 bench", "2001:db8::/32 bench"))
		data := tables(ns)
		Expect(data[addressTableKey]).To(Equal("id(int,auto) grp(int) ip_addr(string) mask(int) port(int) tag(string,null)\n" +
			"1:1:54.172.60.0:30:0:twilio\n2:1:54.244.51.0:30:0:twilio\n3:1:10.244.0.0:16:0:bench\n4:1:2001\\:db8\\:\\::32:0:bench\n"))
		Expect(data[versionTableKey]).To(ContainSubstring("1:address:6\n"))
		Expect(data).To(HaveKey(dispatcherListKey))

		kc := proxy(ns)
		dep := meta.FindStatusCondition(kc.Status.Conditions, conditionDeprecated)
		Expect(dep).NotTo(BeNil())
		Expect(dep.Status).To(Equal(metav1.ConditionTrue))
		Expect(dep.Message).To(ContainSubstring("write a Peer for each entry"))
		Expect(kamailioTableOf(kc, "permissions").Hash).To(Equal(contentHash(data[addressTableKey])))

		By("moving an entry to a Peer keeps the source and its tag, reaches the pods live, and clears the condition")
		before := template(ns)
		Expect(k8sClient.Create(ctx, newPeer(ns, "bench", "10.244.0.0/16", "2001:db8::/32"))).To(Succeed())
		kc.Spec.TrustedPeers = kc.Spec.TrustedPeers[:1]
		Expect(k8sClient.Update(ctx, kc)).To(Succeed())
		reconcile1(r, ns)
		Expect(tables(ns)[addressTableKey]).To(ContainSubstring("4:1:2001\\:db8\\:\\::32:0:bench\n"))
		Expect(template(ns)).To(Equal(before), "sources are data: no roll")
		Expect(accepted(ns, "bench").Status).To(Equal(metav1.ConditionTrue))
		kc = proxy(ns)
		kc.Spec.TrustedPeers = nil
		Expect(k8sClient.Update(ctx, kc)).To(Succeed())
		reconcile1(r, ns)
		Expect(meta.FindStatusCondition(proxy(ns).Status.Conditions, conditionDeprecated)).To(BeNil())
		Expect(tables(ns)[addressTableKey]).NotTo(ContainSubstring("twilio"))
	})

	It("takes every source with no peers, and only the Peers' once there is one, with no roll", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, newProxy(ns, nil))).To(Succeed())
		notifier := &fakeNotifier{}
		now := time.Now()
		r := &KamailioClusterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Now: func() time.Time { return now },
			NewNotifier: func(string, string) DispatcherNotifier { return notifier }}
		pod := kamailioPod(ns, "proxy-kamailio-0", "10.0.9.1", "r1")
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		pod.Status.PodIP = "10.0.9.1"
		setKamailioPodReady(ctx, pod)
		reconcile1(r, ns)
		Expect(tables(ns)[addressTableKey]).To(ContainSubstring("1:1:0.0.0.0:1:0:\n"))
		Expect(meta.FindStatusCondition(proxy(ns).Status.Conditions, conditionDeprecated)).To(BeNil())
		before := template(ns)
		now = now.Add(2 * time.Minute)
		reconcile1(r, ns)
		Expect(notifier.sources).To(HaveLen(4), "the open table, loaded")

		By("the first Peer: its sources only, tagged, and reloaded live")
		Expect(k8sClient.Create(ctx, newPeer(ns, "carrier-a", "203.0.113.0/28"))).To(Succeed())
		reconcile1(r, ns)
		Expect(tables(ns)[addressTableKey]).To(HaveSuffix("\n1:1:203.0.113.0:28:0:carrier-a\n"))
		Expect(template(ns)).To(Equal(before), "the first Peer never rolls the fleet")
		kc := proxy(ns)
		Expect(kamailioTableOf(kc, "permissions").ReloadedHash).NotTo(Equal(kamailioTableOf(kc, "permissions").Hash))
		Expect(kamailioTableOf(kc, "dispatcher").ReloadedHash).To(Equal(kamailioTableOf(kc, "dispatcher").Hash), "only the table that changed")
		now = now.Add(2 * time.Minute)
		dispatcherReloads := notifier.reloads
		reconcile1(r, ns)
		Expect(notifier.sources).To(Equal([]string{"203.0.113.0/28 carrier-a"}))
		Expect(notifier.reloads).To(Equal(dispatcherReloads), "the dispatcher list didn't change: not reloaded")
		kc = proxy(ns)
		Expect(kamailioTableOf(kc, "permissions").ReloadedHash).To(Equal(kamailioTableOf(kc, "permissions").Hash))
		Expect(accepted(ns, "carrier-a").Status).To(Equal(metav1.ConditionTrue))

		By("a newer Peer overlapping it is left out, Conflicted; the older keeps working")
		Expect(k8sClient.Create(ctx, newPeer(ns, "carrier-b", "203.0.113.8/29", "192.0.2.1/32"))).To(Succeed())
		reconcile1(r, ns)
		c := accepted(ns, "carrier-b")
		Expect(c.Status).To(Equal(metav1.ConditionFalse))
		Expect(c.Reason).To(Equal(sipv1alpha1.PeerReasonConflicted))
		Expect(c.Message).To(ContainSubstring("carrier-a claimed first"))
		Expect(tables(ns)[addressTableKey]).NotTo(ContainSubstring("carrier-b"))
		Expect(accepted(ns, "carrier-a").Status).To(Equal(metav1.ConditionTrue))

		By("a Peer that stops naming the fleet loses its entry; removing the last Peer opens the fleet again")
		var b sipv1alpha1.Peer
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "carrier-b"}, &b)).To(Succeed())
		b.Spec.ParentRefs = []sipv1alpha1.PeerParentRef{{Name: "elsewhere"}}
		Expect(k8sClient.Update(ctx, &b)).To(Succeed())
		reconcile1(r, ns)
		Expect(accepted(ns, "carrier-b")).To(BeNil())
		Expect(k8sClient.Delete(ctx, newPeer(ns, "carrier-a"))).To(Succeed())
		reconcile1(r, ns)
		Expect(tables(ns)[addressTableKey]).To(ContainSubstring("1:1:0.0.0.0:1:0:\n"))
		Expect(template(ns)).To(Equal(before))
	})

	It("refuses SRTP without TLS, and Peers below the cluster's minimumEncryption that don't say why", func() {
		ns := newNamespace(ctx)
		media := func(name, source string, m *sipv1alpha1.PeerMedia, tls bool) *sipv1alpha1.Peer {
			p := newPeer(ns, name, source)
			p.Spec.Media = m
			if tls {
				p.Spec.Transport = ptr.To(sipv1alpha1.PeerTransportTLS)
			}
			return p
		}
		for _, enc := range []sipv1alpha1.MediaEncryption{sipv1alpha1.MediaEncryptionOptional, sipv1alpha1.MediaEncryptionRequired} {
			err := k8sClient.Create(ctx, media("bad", "192.0.2.1/32", &sipv1alpha1.PeerMedia{Encryption: enc}, false))
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "%s without TLS: %v", enc, err)
		}
		err := k8sClient.Create(ctx, media("bad", "192.0.2.1/32", &sipv1alpha1.PeerMedia{Encryption: sipv1alpha1.MediaEncryptionRequired, PlainRTPReason: "x"}, true))
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "a reason on a Required Peer: %v", err)

		Expect(k8sClient.Create(ctx, newProxy(ns, nil))).To(Succeed())
		// plain is the oldest, and claims a source secure has too: refused, it must not keep secure out.
		Expect(k8sClient.Create(ctx, media("plain", "192.0.2.0/24", nil, false))).To(Succeed())
		Expect(k8sClient.Create(ctx, media("excused", "198.51.100.1/32", &sipv1alpha1.PeerMedia{PlainRTPReason: "RA-12"}, false))).To(Succeed())
		r := &KamailioClusterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		reconcile1(r, ns)
		Expect(accepted(ns, "plain").Status).To(Equal(metav1.ConditionTrue), "no floor")
		before := template(ns)

		By("setting the floor")
		kc := proxy(ns)
		Expect(kc.Status.PlainMediaPeers).To(Equal([]sipv1alpha1.PlainMediaPeer{
			{Name: "excused", Encryption: sipv1alpha1.MediaEncryptionNone, Reason: "RA-12"}, {Name: "plain", Encryption: sipv1alpha1.MediaEncryptionNone}}))
		kc.Spec.Media = &sipv1alpha1.KamailioMediaSpec{MinimumEncryption: sipv1alpha1.MinimumEncryptionRequired}
		Expect(k8sClient.Update(ctx, kc)).To(Succeed())
		Expect(k8sClient.Create(ctx, media("secure", "192.0.2.7/32", &sipv1alpha1.PeerMedia{Encryption: sipv1alpha1.MediaEncryptionRequired}, true))).To(Succeed())
		reconcile1(r, ns)
		c := accepted(ns, "plain")
		Expect(c.Status).To(Equal(metav1.ConditionFalse))
		Expect(c.Reason).To(Equal(sipv1alpha1.PeerReasonEncryptionBelowMinimum))
		Expect(accepted(ns, "excused").Status).To(Equal(metav1.ConditionTrue))
		Expect(accepted(ns, "secure").Status).To(Equal(metav1.ConditionTrue))
		data := tables(ns)
		Expect(data[addressTableKey]).NotTo(ContainSubstring(":plain\n"))
		Expect(data[addressTableKey]).To(ContainSubstring(":secure\n"))
		Expect(data[peerTableKey]).To(ContainSubstring(`p\:\:secure\:\:media:0:0:required:0`))
		Expect(data[peerTableKey]).NotTo(ContainSubstring("plain"))
		Expect(template(ns)).To(Equal(before), "media policy is data: no roll")

		By("every Peer refused: no source is taken, not every one")
		for _, name := range []string{"excused", "secure"} {
			Expect(k8sClient.Delete(ctx, newPeer(ns, name))).To(Succeed())
		}
		reconcile1(r, ns)
		Expect(accepted(ns, "plain").Status).To(Equal(metav1.ConditionFalse))
		Expect(strings.Split(strings.TrimSpace(tables(ns)[addressTableKey]), "\n")).To(HaveLen(1), "the header row alone")
	})

	It("lets Peers share a source when spec.match tells them apart, and refuses one that doesn't", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, newProxy(ns, nil))).To(Succeed())
		notifier := &fakeNotifier{}
		now := time.Now()
		r := &KamailioClusterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Now: func() time.Time { return now },
			NewNotifier: func(string, string) DispatcherNotifier { return notifier }}
		pod := kamailioPod(ns, "proxy-kamailio-0", "10.0.9.1", "r1")
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		pod.Status.PodIP = "10.0.9.1"
		setKamailioPodReady(ctx, pod)
		reconcile1(r, ns)
		before := template(ns)
		shared := func(name string, m sipv1alpha1.PeerMatch) *sipv1alpha1.Peer {
			p := newPeer(ns, name, "54.172.60.0/30")
			p.Spec.Match = &m
			return p
		}
		Expect(k8sClient.Create(ctx, shared("twilio-a", sipv1alpha1.PeerMatch{Header: &sipv1alpha1.PeerHeaderMatch{Name: "X-Twilio-AccountSid", Value: "AC1"}}))).To(Succeed())
		Expect(k8sClient.Create(ctx, shared("zoom", sipv1alpha1.PeerMatch{CalledNumbers: []string{"+1555"}}))).To(Succeed())
		reconcile1(r, ns)
		Expect(tables(ns)[addressTableKey]).To(HaveSuffix("\n1:1:54.172.60.0:30:0:~54.172.60.0/30\n"), "one row for the shared source")
		Expect(accepted(ns, "twilio-a").Status).To(Equal(metav1.ConditionTrue))
		Expect(accepted(ns, "zoom").Status).To(Equal(metav1.ConditionTrue))
		now = now.Add(2 * time.Minute)
		reconcile1(r, ns)
		Expect(notifier.matches).To(ConsistOf("~54.172.60.0/30::h::0=X-Twilio-AccountSid",
			"~54.172.60.0/30::hv::X-Twilio-AccountSid::AC1=twilio-a", "~54.172.60.0/30::n::+1555=zoom"))
		Expect(notifier.sources).To(Equal([]string{"54.172.60.0/30 ~54.172.60.0/30"}))
		kc := proxy(ns)
		Expect(kamailioTableOf(kc, "peermatch").ReloadedHash).To(Equal(kamailioTableOf(kc, "peermatch").Hash))
		Expect(template(ns)).To(Equal(before), "shared sources are data too")

		By("a Peer with the same rule on the source is Conflicted")
		Expect(k8sClient.Create(ctx, shared("twilio-dup", sipv1alpha1.PeerMatch{Header: &sipv1alpha1.PeerHeaderMatch{Name: "x-twilio-accountsid", Value: "AC1"}}))).To(Succeed())
		reconcile1(r, ns)
		c := accepted(ns, "twilio-dup")
		Expect(c.Reason).To(Equal(sipv1alpha1.PeerReasonConflicted))
		Expect(c.Message).To(ContainSubstring("picks out the same requests"))
		Expect(tables(ns)[peerMatchTableKey]).NotTo(ContainSubstring("twilio-dup"))
	})

	It("recognises a Peer by DNS name, follows the name to a new address at its TTL, and keeps it when DNS fails", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, newProxy(ns, nil))).To(Succeed())
		notifier := &fakeNotifier{}
		now := time.Now()
		res := &stubResolver{addrs: map[string][]netip.Addr{"sip.teamup.example": {netip.MustParseAddr("198.51.100.20")}}, ttl: 4 * time.Minute}
		r := &KamailioClusterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Now: func() time.Time { return now },
			NewNotifier: func(string, string) DispatcherNotifier { return notifier }, Resolver: res}
		pod := kamailioPod(ns, "proxy-kamailio-0", "10.0.9.1", "r1")
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		pod.Status.PodIP = "10.0.9.1"
		setKamailioPodReady(ctx, pod)
		Expect(k8sClient.Create(ctx, newPeer(ns, "teamup", "sip.teamup.example", "203.0.113.0/30"))).To(Succeed())
		reconcile1(r, ns)
		before := template(ns)
		Expect(tables(ns)[addressTableKey]).To(ContainSubstring(":198.51.100.20:32:0:teamup\n"))
		peerStatus := func() sipv1alpha1.PeerStatus {
			var p sipv1alpha1.Peer
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "teamup"}, &p)).To(Succeed())
			return p.Status
		}
		Expect(peerStatus().Resolved).To(Equal([]sipv1alpha1.PeerResolvedName{{Name: "sip.teamup.example", Addresses: []string{"198.51.100.20"}}}))
		Expect(meta.IsStatusConditionTrue(peerStatus().Conditions, sipv1alpha1.PeerResolved)).To(BeTrue())
		now = now.Add(2 * time.Minute)
		res2, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: "proxy"}})
		Expect(err).NotTo(HaveOccurred())
		Expect(res2.RequeueAfter).To(Equal(2*time.Minute), "back when the TTL runs out")
		Expect(res.calls).To(Equal(1), "within the TTL, the cached answer")
		Expect(notifier.sources).To(ConsistOf("198.51.100.20/32 teamup", "203.0.113.0/30 teamup"))

		By("the name moves: the next look after the TTL renders and reloads the new address, and only that table")
		res.addrs["sip.teamup.example"] = []netip.Addr{netip.MustParseAddr("198.51.100.21")}
		now = now.Add(2 * time.Minute)
		dispatcherReloads := notifier.reloads
		reconcile1(r, ns)
		Expect(tables(ns)[addressTableKey]).To(ContainSubstring(":198.51.100.21:32:0:teamup\n"))
		Expect(tables(ns)[addressTableKey]).NotTo(ContainSubstring("198.51.100.20"))
		now = now.Add(2 * time.Minute)
		reconcile1(r, ns)
		Expect(notifier.sources).To(ConsistOf("198.51.100.21/32 teamup", "203.0.113.0/30 teamup"))
		Expect(notifier.reloads).To(Equal(dispatcherReloads))
		Expect(peerStatus().Resolved[0].Addresses).To(Equal([]string{"198.51.100.21"}))
		Expect(template(ns)).To(Equal(before), "an address change never rolls the fleet")

		By("DNS fails: the last address stays, and Resolved says why")
		res.err = errors.New("server misbehaving")
		now = now.Add(5 * time.Minute)
		reconcile1(r, ns)
		Expect(tables(ns)[addressTableKey]).To(ContainSubstring(":198.51.100.21:32:0:teamup\n"))
		c := meta.FindStatusCondition(peerStatus().Conditions, sipv1alpha1.PeerResolved)
		Expect(c.Status).To(Equal(metav1.ConditionFalse))
		Expect(c.Reason).To(Equal(sipv1alpha1.PeerReasonResolveFailed))
		Expect(c.Message).To(ContainSubstring("server misbehaving"))
	})

	It("takes CIDRs and DNS names as sources, and refuses anything else or a match that can't work", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, newPeer(ns, "named", "sip.carrier.example", "2001:db8::/32"))).To(Succeed())
		matched := func(name string, m sipv1alpha1.PeerMatch) *sipv1alpha1.Peer {
			p := newPeer(ns, name, "54.172.60.0/30")
			p.Spec.Match = &m
			return p
		}
		for _, p := range []*sipv1alpha1.Peer{
			newPeer(ns, "a", "198.51.100.7"),
			newPeer(ns, "b", "Not A Name"),
			newPeer(ns, "c"),
			{ObjectMeta: metav1.ObjectMeta{Name: "d", Namespace: ns}, Spec: sipv1alpha1.PeerSpec{Sources: []string{"198.51.100.0/30"}}},
			matched("e", sipv1alpha1.PeerMatch{}),
			matched("f", sipv1alpha1.PeerMatch{Header: &sipv1alpha1.PeerHeaderMatch{Name: "X", Value: "1"}, CalledNumbers: []string{"+1"}}),
			matched("g", sipv1alpha1.PeerMatch{Header: &sipv1alpha1.PeerHeaderMatch{Name: "X-Edge-Peer", Value: "x"}}),
			matched("h", sipv1alpha1.PeerMatch{CalledNumbers: []string{"+1 555"}}),
		} {
			err := k8sClient.Create(ctx, p)
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "%s: %v", p.Name, err)
		}
	})

	It("gives a Peer's destinations a dispatcher set from 100 up, live, and reports what the probes see", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, newProxy(ns, nil))).To(Succeed())
		notifier := &fakeNotifier{}
		now := time.Now()
		r := &KamailioClusterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Now: func() time.Time { return now },
			NewNotifier: func(string, string) DispatcherNotifier { return notifier }}
		pod := kamailioPod(ns, "proxy-kamailio-0", "10.0.9.1", "r1")
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		pod.Status.PodIP = "10.0.9.1"
		setKamailioPodReady(ctx, pod)
		reconcile1(r, ns)
		before := template(ns)
		parent := func(name string) sipv1alpha1.PeerParentStatus {
			var p sipv1alpha1.Peer
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, &p)).To(Succeed())
			Expect(p.Status.Parents).To(HaveLen(1))
			return p.Status.Parents[0]
		}

		a := newPeer(ns, "carrier-a", "203.0.113.0/28")
		a.Spec.Destinations = []sipv1alpha1.PeerDestination{{URI: "sip:sip1.carrier-a.example"}, {URI: "sip:198.51.100.2:5080;transport=tcp", HealthCheck: ptr.To(false)}}
		Expect(k8sClient.Create(ctx, a)).To(Succeed())
		Expect(k8sClient.Create(ctx, newPeer(ns, "no-destinations", "192.0.2.0/28"))).To(Succeed())
		reconcile1(r, ns)
		Expect(parent("carrier-a").SetID).To(Equal(ptr.To(int32(100))))
		Expect(parent("no-destinations").SetID).To(BeNil())
		data := tables(ns)
		Expect(data[dispatcherListKey]).To(HaveSuffix("# set 100: Peer carrier-a\n" +
			"100 sip:sip1.carrier-a.example 8 2 duid=carrier-a-0;sockname=public\n" +
			"100 sip:198.51.100.2:5080;transport=tcp 0 1 duid=carrier-a-1;sockname=public\n"))
		Expect(data[peerTableKey]).To(ContainSubstring(":set\\:\\:carrier-a:0:0:100:0\n"))
		Expect(data[versionTableKey]).To(ContainSubstring(":peer:2\n"))
		Expect(template(ns)).To(Equal(before), "destinations are data: no roll")

		By("the peer htable reloads before the dispatcher list, so the gauge always finds the destination's Peer")
		now = now.Add(2 * time.Minute)
		reconcile1(r, ns)
		Expect(notifier.peers).To(ConsistOf("dst::sip:sip1.carrier-a.example=carrier-a", "dst::sip:198.51.100.2:5080;transport=tcp=carrier-a", "set::carrier-a=100",
			"p::carrier-a::refer=edge", "p::no-destinations::refer=edge"))
		Expect(notifier.loaded).To(HaveKeyWithValue(int32(100), []string{"sip:sip1.carrier-a.example", "sip:198.51.100.2:5080;transport=tcp"}))
		Expect(notifier.admitted).NotTo(ContainElement("198.51.100.2"), "a Peer's destination isn't a node: not admitted past the source check")

		By("Available follows the dispatcher's view: the unprobed destination counts as up")
		available := func() *metav1.Condition {
			return meta.FindStatusCondition(parent("carrier-a").Conditions, sipv1alpha1.PeerAvailable)
		}
		Expect(available()).To(BeNil(), "no pod holds the set yet")
		notifier.mu.Lock()
		notifier.targets = map[int32][]dispatcherTarget{100: {{URI: "sip:sip1.carrier-a.example", Flags: "AP"}, {URI: "sip:198.51.100.2:5080;transport=tcp", Flags: "AX"}}}
		notifier.mu.Unlock()
		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: "proxy"}})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(BeNumerically("<=", peerAvailableEvery), "looks again while the fleet has Peer destinations")
		Expect(available().Status).To(Equal(metav1.ConditionTrue))
		Expect(available().Message).To(Equal("2/2 destinations up"))
		notifier.mu.Lock()
		notifier.targets[100][0].Flags = "IP"
		notifier.mu.Unlock()
		reconcile1(r, ns)
		Expect(available().Message).To(Equal("1/2 destinations up"))
		var p sipv1alpha1.Peer
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "carrier-a"}, &p)).To(Succeed())
		rv := p.ResourceVersion
		reconcile1(r, ns)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "carrier-a"}, &p)).To(Succeed())
		Expect(p.ResourceVersion).To(Equal(rv), "no write while the count stands")

		By("a second Peer takes the next set, and keeps it when the first goes")
		b := newPeer(ns, "carrier-b", "198.51.100.0/28")
		b.Spec.Destinations = []sipv1alpha1.PeerDestination{{URI: "sip:carrier-b.example"}}
		Expect(k8sClient.Create(ctx, b)).To(Succeed())
		reconcile1(r, ns)
		Expect(parent("carrier-b").SetID).To(Equal(ptr.To(int32(101))))
		Expect(k8sClient.Delete(ctx, newPeer(ns, "carrier-a"))).To(Succeed())
		reconcile1(r, ns)
		Expect(parent("carrier-b").SetID).To(Equal(ptr.To(int32(101))))
		Expect(tables(ns)[dispatcherListKey]).NotTo(ContainSubstring("carrier-a"))

		By("removing its destinations takes the set and the Available condition away")
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "carrier-b"}, b)).To(Succeed())
		b.Spec.Destinations = nil
		Expect(k8sClient.Update(ctx, b)).To(Succeed())
		reconcile1(r, ns)
		Expect(parent("carrier-b").SetID).To(BeNil())
		Expect(meta.FindStatusCondition(parent("carrier-b").Conditions, sipv1alpha1.PeerAvailable)).To(BeNil())
		Expect(template(ns)).To(Equal(before))
	})

	It("keeps a Peer's digest credentials in a Secret, reloads them live, and reports a missing one", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, newProxy(ns, nil))).To(Succeed())
		notifier := &fakeNotifier{}
		now := time.Now()
		r := &KamailioClusterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Now: func() time.Time { return now },
			NewNotifier: func(string, string) DispatcherNotifier { return notifier }}
		pod := kamailioPod(ns, "proxy-kamailio-0", "10.0.9.1", "r1")
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		pod.Status.PodIP = "10.0.9.1"
		setKamailioPodReady(ctx, pod)
		reconcile1(r, ns)
		before := template(ns)
		resolved := func() *metav1.Condition {
			var p sipv1alpha1.Peer
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "teamup"}, &p)).To(Succeed())
			Expect(p.Status.Parents).To(HaveLen(1))
			return meta.FindStatusCondition(p.Status.Parents[0].Conditions, sipv1alpha1.PeerResolvedRefs)
		}
		creds := func() map[string][]byte {
			var s corev1.Secret
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "proxy-kamailio-credentials"}, &s)).To(Succeed())
			return s.Data
		}

		p := newPeer(ns, "teamup", "172.30.0.20/32")
		p.Spec.AuthSecretRef = &sipv1alpha1.PeerSecretRef{Name: "teamup-sip"}
		p.Spec.Numbers = &sipv1alpha1.PeerNumbers{Inbound: sipv1alpha1.NumberFormatNational, CountryCode: "1", Outbound: sipv1alpha1.NumberFormatE164NoPlus}
		Expect(k8sClient.Create(ctx, p)).To(Succeed())
		reconcile1(r, ns)
		Expect(resolved().Status).To(Equal(metav1.ConditionFalse))
		Expect(resolved().Reason).To(Equal(sipv1alpha1.PeerReasonRefNotResolved))
		Expect(resolved().Message).To(ContainSubstring("Secret teamup-sip not found"))
		Expect(string(creds()[credTableKey])).NotTo(ContainSubstring("teamup"))
		Expect(tables(ns)[dialplanTableKey]).To(ContainSubstring(`+1\\1`), "the number formats are dialplan rules")

		By("creating the Secret resolves it, and the password reaches only the Secret, and the reload only as a digest")
		Expect(k8sClient.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "teamup-sip", Namespace: ns},
			Data: map[string][]byte{"username": []byte("edge"), "password": []byte("s3cret")}})).To(Succeed())
		reconcile1(r, ns)
		Expect(resolved().Status).To(Equal(metav1.ConditionTrue))
		Expect(string(creds()[credTableKey])).To(ContainSubstring(`teamup\:\:pass:0:0:s3cret:0`))
		for _, v := range tables(ns) {
			Expect(v).NotTo(ContainSubstring("s3cret"))
		}
		now = now.Add(2 * time.Minute)
		reconcile1(r, ns)
		Expect(notifier.cred).To(ContainElement("teamup::pass=" + secretDigest("s3cret")))
		Expect(strings.Join(notifier.cred, " ")).NotTo(ContainSubstring("s3cret"))
		Expect(kamailioTableOf(proxy(ns), credTableKey).Hash).NotTo(ContainSubstring("s3cret"))
		Expect(template(ns)).To(Equal(before), "credentials are data: no roll")
	})

	It("reports a TLS Peer's missing CA bundle and an unchecked certificate", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, newProxy(ns, nil))).To(Succeed())
		r := &KamailioClusterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		peer := func() *sipv1alpha1.Peer {
			var p sipv1alpha1.Peer
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "pbx-a"}, &p)).To(Succeed())
			return &p
		}
		resolved := func() *metav1.Condition {
			p := peer()
			Expect(p.Status.Parents).To(HaveLen(1))
			return meta.FindStatusCondition(p.Status.Parents[0].Conditions, sipv1alpha1.PeerResolvedRefs)
		}

		p := newPeer(ns, "pbx-a", "172.30.0.30/32")
		p.Spec.Transport = ptr.To(sipv1alpha1.PeerTransportTLS)
		p.Spec.TLS = &sipv1alpha1.PeerTLS{CASecretRef: &sipv1alpha1.PeerSecretRef{Name: "pbx-a-ca"}, Verify: sipv1alpha1.PeerTLSVerifyFull}
		Expect(k8sClient.Create(ctx, p)).To(Succeed())
		reconcile1(r, ns)
		Expect(resolved().Status).To(Equal(metav1.ConditionFalse))
		Expect(resolved().Message).To(Equal("Secret pbx-a-ca not found: TLS connections to the peer fail"))
		Expect(meta.FindStatusCondition(peer().Status.Conditions, sipv1alpha1.PeerTLSVerification)).To(BeNil())

		By("a Secret whose ca.crt holds no certificate doesn't resolve it either")
		ca := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "pbx-a-ca", Namespace: ns}, Data: map[string][]byte{"ca.crt": []byte("not PEM")}}
		Expect(k8sClient.Create(ctx, ca)).To(Succeed())
		reconcile1(r, ns)
		Expect(resolved().Message).To(ContainSubstring("has no certificates in ca.crt"))

		By("a CA certificate resolves it")
		root, _ := newTestCert(GinkgoT(), "pbx-a root", nil, true, nil, time.Now().Add(time.Hour))
		ca.Data = map[string][]byte{"ca.crt": root.pem}
		Expect(k8sClient.Update(ctx, ca)).To(Succeed())
		reconcile1(r, ns)
		Expect(resolved().Status).To(Equal(metav1.ConditionTrue))

		By("verify: None is a warning on the Peer")
		p = peer()
		p.Spec.TLS.Verify = sipv1alpha1.PeerTLSVerifyNone
		Expect(k8sClient.Update(ctx, p)).To(Succeed())
		reconcile1(r, ns)
		c := meta.FindStatusCondition(peer().Status.Conditions, sipv1alpha1.PeerTLSVerification)
		Expect(c).NotTo(BeNil())
		Expect(c.Status).To(Equal(metav1.ConditionFalse))
		Expect(c.Reason).To(Equal(sipv1alpha1.PeerReasonVerificationOff))
	})
})
