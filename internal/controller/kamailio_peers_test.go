package controller

import (
	"context"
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
	content, want := addressTable(nil)
	if !strings.Contains(content, "1:1:0.0.0.0:1:0:\n") || !strings.Contains(content, "4:1:8000\\:\\::1:0:\n") {
		t.Errorf("with no claims every source is taken, untagged:\n%s", content)
	}
	if len(want) != 4 {
		t.Errorf("want %v", want)
	}
	content, want = addressTable([]sourceClaim{{tag: "carrier", sources: parseSources([]string{"198.51.100.7/32", "2001:db8::/32"})}})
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
		})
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
			{tag: "twilio", sources: parseSources([]string{"54.172.60.0/30", "54.244.51.0/30"})},
			{tag: "bench", sources: parseSources([]string{"10.244.0.0/16", "2001:db8::/32"})},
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

	It("refuses a Peer without a parent or with a source that isn't a CIDR", func() {
		ns := newNamespace(ctx)
		for _, p := range []*sipv1alpha1.Peer{
			newPeer(ns, "a", "198.51.100.7"),
			newPeer(ns, "b", "sip.carrier.example"),
			newPeer(ns, "c"),
			{ObjectMeta: metav1.ObjectMeta{Name: "d", Namespace: ns}, Spec: sipv1alpha1.PeerSpec{Sources: []string{"198.51.100.0/30"}}},
		} {
			err := k8sClient.Create(ctx, p)
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "%s: %v", p.Name, err)
		}
	})
})
