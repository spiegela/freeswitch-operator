package controller

import (
	"context"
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
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	sipv1alpha1 "github.com/spiegela/freeswitch-operator/api/v1alpha1"
	"github.com/spiegela/freeswitch-operator/internal/siproute"
)

func testRoute(name string, age int, rules ...sipv1alpha1.SIPRouteRule) sipv1alpha1.SIPRoute {
	return sipv1alpha1.SIPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: metav1.NewTime(time.Unix(1_700_000_000+int64(age), 0))},
		Spec:       sipv1alpha1.SIPRouteSpec{ParentRefs: []sipv1alpha1.PeerParentRef{{Name: "edge"}}, Rules: rules},
	}
}

func prefix(p, peer string) sipv1alpha1.SIPRouteMatch {
	return sipv1alpha1.SIPRouteMatch{Number: &sipv1alpha1.SIPRouteNumberMatch{Prefix: p}, FromPeer: peer}
}

func user(u, peer string) sipv1alpha1.SIPRouteMatch {
	return sipv1alpha1.SIPRouteMatch{User: &sipv1alpha1.SIPRouteUserMatch{Exact: u}, FromPeer: peer}
}

func to(fleets ...string) []sipv1alpha1.SIPRouteBackendRef {
	out := make([]sipv1alpha1.SIPRouteBackendRef, len(fleets))
	for i, f := range fleets {
		out[i] = sipv1alpha1.SIPRouteBackendRef{Kind: "FreeswitchCluster", Name: f}
	}
	return out
}

// checkRoutes are the SIPRoutes check-kamailio-routes runs Kamailio with (its sets: east 1, west 2; its client's
// network is the Peer bench). TestRenderRoutes checks the same tables in Go.
func checkRoutes() []sipv1alpha1.SIPRoute {
	return []sipv1alpha1.SIPRoute{
		testRoute("older", 0,
			sipv1alpha1.SIPRouteRule{Name: "support", Matches: []sipv1alpha1.SIPRouteMatch{prefix("+1555010", "")}, BackendRefs: to("west"),
				Filters: []sipv1alpha1.SIPRouteFilter{
					{Type: sipv1alpha1.SIPRouteFilterRewriteNumber, RewriteNumber: &sipv1alpha1.SIPRouteRewriteNumber{Regex: `^\+1(\d{10})$`, Replacement: `1\1`}},
					{Type: sipv1alpha1.SIPRouteFilterSetHeader, SetHeader: &sipv1alpha1.SIPRouteSetHeader{Name: "X-Edge-Assistant", Value: "support"}},
				}},
			sipv1alpha1.SIPRouteRule{Name: "barred", Matches: []sipv1alpha1.SIPRouteMatch{prefix("+1900", "")},
				Filters: []sipv1alpha1.SIPRouteFilter{{Type: sipv1alpha1.SIPRouteFilterReject, Reject: &sipv1alpha1.SIPRouteReject{Code: 403}}}},
			sipv1alpha1.SIPRouteRule{Name: "by-name", Matches: []sipv1alpha1.SIPRouteMatch{user("SUPPORT", "")}, BackendRefs: to("east", "west")},
		),
		testRoute("newer", 10,
			sipv1alpha1.SIPRouteRule{Name: "dup", Matches: []sipv1alpha1.SIPRouteMatch{prefix("+1555010", ""), prefix("+1666", "")}, BackendRefs: to("east")},
			sipv1alpha1.SIPRouteRule{Name: "peer", Matches: []sipv1alpha1.SIPRouteMatch{prefix("+1555", "bench"), prefix("+1555", "nobody")}, BackendRefs: to("east")},
			sipv1alpha1.SIPRouteRule{Name: "ghost", Matches: []sipv1alpha1.SIPRouteMatch{prefix("+1777", "")}, BackendRefs: to("gone")},
		),
	}
}

func TestRenderRoutes(t *testing.T) {
	rt, outcomes := renderRoutes(checkRoutes(), []dispatchSet{{cluster: "east", setID: 1}, {cluster: "west", setID: 2}}, []string{"bench"})
	table := siproute.ParseHTable(rt.route)

	for _, tc := range []struct{ peer, user, rule string }{
		{"bench", "+15550101234", "older/support"}, // the longer prefix, though bench has its own +1555
		{"bench", "+15559999", "newer/peer"},       // fromPeer
		{"", "+15559999", ""},                      // not from bench: nothing
		{"", "SUPPORT", "older/by-name"},           // exact user
		{"", "+19005551234", "older/barred"},
		{"", "+16665550000", "newer/dup"}, // the rest of a rule with a conflicting match still routes
		{"", "+17775550000", "newer/ghost"},
		{"", "2000", ""},
	} {
		got, _, _ := siproute.Lookup(table, tc.peer, tc.user)
		if got != tc.rule {
			t.Errorf("%s from %q: rule %q, want %q", tc.user, tc.peer, got, tc.rule)
		}
	}
	for k, want := range map[string]string{
		siproute.RuleKey("older/support", "ds"):       "2=4",
		siproute.RuleKey("older/support", "h::0"):     "X-Edge-Assistant: support",
		siproute.RuleKey("older/by-name", "ds"):       "1=4;2=4",
		siproute.RuleKey("older/barred", "reject"):    "403",
		siproute.RuleKey("newer/ghost", "reject"):     "503",
		siproute.RuleKey("newer/ghost", "reason"):     "No Backend Available",
		siproute.UserKey(siproute.AnyPeer, "SUPPORT"): "older/by-name",
	} {
		if table[k] != want {
			t.Errorf("%s = %q, want %q", k, table[k], want)
		}
	}
	dp := siproute.ParseDialplan(rt.dialplan)
	rule, ok := dp[table[siproute.RuleKey("older/support", "dp")]]
	if !ok || len(dp) != 1 {
		t.Fatalf("dialplan %v, route names dpid %q", dp, table[siproute.RuleKey("older/support", "dp")])
	}
	if got, _ := siproute.Rewrite(rule.Regex, rule.Replacement, "+15550101234"); got != "15550101234" {
		t.Errorf("rewrite gives %q", got)
	}
	if len(rt.wantDialplan) != 1 || !strings.HasSuffix(rt.wantDialplan[0], ` ^\+1(\d{10})$ 1\1`) {
		t.Errorf("wantDialplan %v", rt.wantDialplan)
	}

	older, newer := outcomes["older"], outcomes["newer"]
	if c := routeConditions(older, 1); c[0].Status != metav1.ConditionTrue || c[1].Status != metav1.ConditionTrue || c[2].Status != metav1.ConditionFalse {
		t.Errorf("older: %+v", c)
	}
	c := routeConditions(newer, 1)
	if c[0].Status != metav1.ConditionTrue {
		t.Errorf("newer Accepted: %+v", c[0])
	}
	if c[1].Status != metav1.ConditionFalse || !strings.Contains(c[1].Message, "fromPeer nobody") || !strings.Contains(c[1].Message, "FreeswitchCluster gone") {
		t.Errorf("newer ResolvedRefs: %+v", c[1])
	}
	if c[2].Status != metav1.ConditionTrue || c[2].Message != "rule newer/dup: prefix +1555010 is older/support's" {
		t.Errorf("newer Conflicted: %+v", c[2])
	}
}

func TestRenderRoutesLeftOut(t *testing.T) {
	bad := testRoute("bad", 0, sipv1alpha1.SIPRouteRule{Matches: []sipv1alpha1.SIPRouteMatch{prefix("+1", "")}, BackendRefs: to("east"),
		Filters: []sipv1alpha1.SIPRouteFilter{{Type: sipv1alpha1.SIPRouteFilterRewriteNumber, RewriteNumber: &sipv1alpha1.SIPRouteRewriteNumber{Regex: `^(\d+$`, Replacement: `\1`}}}})
	groups := testRoute("groups", 0, sipv1alpha1.SIPRouteRule{Matches: []sipv1alpha1.SIPRouteMatch{prefix("+2", "")}, BackendRefs: to("east"),
		Filters: []sipv1alpha1.SIPRouteFilter{{Type: sipv1alpha1.SIPRouteFilterRewriteNumber, RewriteNumber: &sipv1alpha1.SIPRouteRewriteNumber{Regex: `^\d+$`, Replacement: `\1`}}}})
	lost := testRoute("lost", 5, sipv1alpha1.SIPRouteRule{Matches: []sipv1alpha1.SIPRouteMatch{prefix("+3", "")}, BackendRefs: to("east")})
	holder := testRoute("holder", 1, sipv1alpha1.SIPRouteRule{Matches: []sipv1alpha1.SIPRouteMatch{prefix("+3", "")}, BackendRefs: to("east")})
	rt, out := renderRoutes([]sipv1alpha1.SIPRoute{bad, groups, lost, holder}, []dispatchSet{{cluster: "east", setID: 1}}, nil)
	for _, name := range []string{"bad", "groups", "lost"} {
		c := routeConditions(out[name], 3)
		if c[0].Status != metav1.ConditionFalse || c[0].Reason != sipv1alpha1.SIPRouteReasonNothingRouted {
			t.Errorf("%s: %+v", name, c[0])
		}
	}
	if !strings.Contains(routeConditions(out["bad"], 1)[0].Message, "doesn't compile") ||
		!strings.Contains(routeConditions(out["groups"], 1)[0].Message, "names group 1") ||
		!strings.Contains(routeConditions(out["lost"], 1)[0].Message, "holder/0") {
		t.Errorf("messages: %v / %v / %v", routeConditions(out["bad"], 1)[0].Message, routeConditions(out["groups"], 1)[0].Message, routeConditions(out["lost"], 1)[0].Message)
	}
	// Only holder's rule is in the tables, and no rewrite is.
	if want := []string{"in::*::p::+3=holder/0", "r::holder/0::ds=1=4"}; !slices.Equal(rt.wantRoute, want) || len(rt.wantDialplan) != 0 {
		t.Errorf("tables: %v %v", rt.wantRoute, rt.wantDialplan)
	}
}

func TestRouteDPIDStable(t *testing.T) {
	a := routeDPID("support-line/main", map[int]bool{})
	if b := routeDPID("support-line/main", map[int]bool{}); a != b || a < firstRouteDPID {
		t.Errorf("dpid %d then %d", a, b)
	}
	if c := routeDPID("support-line/main", map[int]bool{a: true}); c != a+1 {
		t.Errorf("collision: %d", c)
	}
}

var _ = Describe("KamailioCluster routes", func() {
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
	condition := func(ns, name, typ string) *metav1.Condition {
		var rt sipv1alpha1.SIPRoute
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, &rt)).To(Succeed())
		for _, s := range rt.Status.Parents {
			if s.ParentRef.Name == "proxy" {
				return meta.FindStatusCondition(s.Conditions, typ)
			}
		}
		return nil
	}
	newRoute := func(ns, name string, rules ...sipv1alpha1.SIPRouteRule) *sipv1alpha1.SIPRoute {
		rt := testRoute(name, 0, rules...)
		rt.CreationTimestamp = metav1.Time{}
		rt.Namespace = ns
		rt.Spec.ParentRefs = []sipv1alpha1.PeerParentRef{{Name: "proxy"}}
		return &rt
	}

	It("renders routes into the route and dialplan tables, reloads them live in order, and reports each route", func() {
		ns := newNamespace(ctx)
		for name, id := range map[string]int32{"east": 1, "west": 2} {
			Expect(k8sClient.Create(ctx, newCluster(ns, func(f *sipv1alpha1.FreeswitchCluster) {
				f.Name = name
				f.Spec.Dispatcher = &sipv1alpha1.DispatcherSpec{ConfigMapName: name + "-dispatcher", SetID: id}
			}))).To(Succeed())
		}
		Expect(k8sClient.Create(ctx, newProxy(ns, func(kc *sipv1alpha1.KamailioCluster) {
			kc.Spec.Dispatch = []sipv1alpha1.DispatchTarget{{FreeswitchCluster: "west"}, {FreeswitchCluster: "east"}}
		}))).To(Succeed())
		notifier := &fakeNotifier{}
		now := time.Now()
		r := &KamailioClusterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Now: func() time.Time { return now },
			NewNotifier: func(string, string) DispatcherNotifier { return notifier }}
		pod := kamailioPod(ns, "proxy-kamailio-0", "10.0.9.1", "r1")
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		pod.Status.PodIP = "10.0.9.1"
		setKamailioPodReady(ctx, pod)
		reconcile1(r, ns)
		Expect(tables(ns)[versionTableKey]).To(ContainSubstring("3:route:2\n4:dialplan:2\n"))
		Expect(tables(ns)).To(HaveKey(routeTableKey))
		before := template(ns)
		now = now.Add(2 * time.Minute)
		reconcile1(r, ns)

		By("the first route: its keys and its rewrite, reloaded live, dialplan first")
		routes := checkRoutes()
		older := newRoute(ns, "older", routes[0].Spec.Rules...)
		Expect(k8sClient.Create(ctx, older)).To(Succeed())
		reconcile1(r, ns)
		Expect(template(ns)).To(Equal(before), "routes are data: no roll")
		table := siproute.ParseHTable(tables(ns)[routeTableKey])
		Expect(table).To(HaveKeyWithValue(siproute.PrefixKey("*", "+1555010"), "older/support"))
		Expect(table).To(HaveKeyWithValue(siproute.RuleKey("older/support", "ds"), "2=4"))
		Expect(siproute.ParseDialplan(tables(ns)[dialplanTableKey])).To(HaveLen(1))
		now = now.Add(2 * time.Minute)
		reconcile1(r, ns)
		Expect(notifier.dialplan).To(HaveLen(1))
		Expect(notifier.routes).To(ContainElement("in::*::p::+1555010=older/support"))
		var kc sipv1alpha1.KamailioCluster
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "proxy"}, &kc)).To(Succeed())
		for _, name := range []string{routeTableKey, dialplanTableKey} {
			Expect(kamailioTableOf(&kc, name).ReloadedHash).To(Equal(kamailioTableOf(&kc, name).Hash), name)
		}
		Expect(condition(ns, "older", sipv1alpha1.SIPRouteAccepted).Status).To(Equal(metav1.ConditionTrue))
		Expect(condition(ns, "older", sipv1alpha1.SIPRouteResolvedRefs).Status).To(Equal(metav1.ConditionTrue))
		Expect(condition(ns, "older", sipv1alpha1.SIPRouteConflicted).Status).To(Equal(metav1.ConditionFalse))

		By("a newer route with an identical match: that match is left out, Conflicted; the rest of it routes")
		// Creation times are whole seconds; at a tie the name decides, and "newer" sorts first.
		time.Sleep(1100 * time.Millisecond)
		newer := newRoute(ns, "newer", routes[1].Spec.Rules...)
		Expect(k8sClient.Create(ctx, newer)).To(Succeed())
		reconcile1(r, ns)
		c := condition(ns, "newer", sipv1alpha1.SIPRouteConflicted)
		Expect(c.Status).To(Equal(metav1.ConditionTrue))
		Expect(c.Message).To(ContainSubstring("prefix +1555010 is older/support's"))
		Expect(condition(ns, "newer", sipv1alpha1.SIPRouteAccepted).Status).To(Equal(metav1.ConditionTrue))
		rr := condition(ns, "newer", sipv1alpha1.SIPRouteResolvedRefs)
		Expect(rr.Status).To(Equal(metav1.ConditionFalse))
		Expect(rr.Message).To(ContainSubstring("FreeswitchCluster gone"))
		table = siproute.ParseHTable(tables(ns)[routeTableKey])
		Expect(table).To(HaveKeyWithValue(siproute.PrefixKey("*", "+1555010"), "older/support"))
		Expect(table).To(HaveKeyWithValue(siproute.RuleKey("newer/ghost", "reject"), "503"))

		By("a route that stops naming the fleet loses its entry and its keys")
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "older"}, older)).To(Succeed())
		older.Spec.ParentRefs = []sipv1alpha1.PeerParentRef{{Name: "elsewhere"}}
		Expect(k8sClient.Update(ctx, older)).To(Succeed())
		reconcile1(r, ns)
		Expect(condition(ns, "older", sipv1alpha1.SIPRouteAccepted)).To(BeNil())
		table = siproute.ParseHTable(tables(ns)[routeTableKey])
		Expect(table).To(HaveKeyWithValue(siproute.PrefixKey("*", "+1555010"), "newer/dup"), "the newer route takes the match over")
		Expect(siproute.ParseDialplan(tables(ns)[dialplanTableKey])).To(BeEmpty())
		Expect(template(ns)).To(Equal(before))
	})

	It("refuses a route that can't work at admission", func() {
		ns := newNamespace(ctx)
		reject := sipv1alpha1.SIPRouteFilter{Type: sipv1alpha1.SIPRouteFilterReject, Reject: &sipv1alpha1.SIPRouteReject{Code: 403}}
		header := func(name, value string) sipv1alpha1.SIPRouteFilter {
			return sipv1alpha1.SIPRouteFilter{Type: sipv1alpha1.SIPRouteFilterSetHeader, SetHeader: &sipv1alpha1.SIPRouteSetHeader{Name: name, Value: value}}
		}
		rewrite := sipv1alpha1.SIPRouteFilter{Type: sipv1alpha1.SIPRouteFilterRewriteNumber, RewriteNumber: &sipv1alpha1.SIPRouteRewriteNumber{Regex: "^1", Replacement: "2"}}
		m := []sipv1alpha1.SIPRouteMatch{prefix("+1", "")}
		Expect(k8sClient.Create(ctx, newRoute(ns, "fine", sipv1alpha1.SIPRouteRule{Name: "a", Matches: m, BackendRefs: to("east"), Filters: []sipv1alpha1.SIPRouteFilter{rewrite, header("X-Edge-Assistant", "x")}},
			sipv1alpha1.SIPRouteRule{Matches: []sipv1alpha1.SIPRouteMatch{user("SUPPORT", "carrier")}, Filters: []sipv1alpha1.SIPRouteFilter{reject}}))).To(Succeed())
		out := []sipv1alpha1.SIPRouteMatch{outMatch("+1", "", "")}
		cid := callerID("+15550100", "+15550100")
		Expect(k8sClient.Create(ctx, newRoute(ns, "fine-out", sipv1alpha1.SIPRouteRule{Matches: out, BackendRefs: toPeers("carrier"), Filters: []sipv1alpha1.SIPRouteFilter{cid}},
			sipv1alpha1.SIPRouteRule{Matches: []sipv1alpha1.SIPRouteMatch{outMatch("+1555017", "", "")}, BackendRefs: to("east"), Filters: []sipv1alpha1.SIPRouteFilter{cid, header("X-Edge-App", "ivr")}}))).To(Succeed())
		for name, rule := range map[string]sipv1alpha1.SIPRouteRule{
			"no-target":    {Matches: m},
			"out-to-fleet": {Matches: out, BackendRefs: to("east"), Filters: []sipv1alpha1.SIPRouteFilter{cid}},
			"out-header":   {Matches: out, BackendRefs: to("east"), Filters: []sipv1alpha1.SIPRouteFilter{cid, header("X-Edge-Assistant", "ivr")}},
			"out-bad-app":  {Matches: out, BackendRefs: to("east"), Filters: []sipv1alpha1.SIPRouteFilter{cid, header("X-Edge-App", "an app")}},
			"out-no-cid":   {Matches: out, BackendRefs: to("east"), Filters: []sipv1alpha1.SIPRouteFilter{header("X-Edge-App", "ivr")}},
			"out-mixed":    {Matches: out, BackendRefs: append(to("east"), toPeers("carrier")...), Filters: []sipv1alpha1.SIPRouteFilter{cid, header("X-Edge-App", "ivr")}},
			"both":         {Matches: m, BackendRefs: to("east"), Filters: []sipv1alpha1.SIPRouteFilter{reject}},
			"reject-plus":  {Matches: m, Filters: []sipv1alpha1.SIPRouteFilter{reject, header("X-Edge-A", "1")}},
			"two-rewrites": {Matches: m, BackendRefs: to("east"), Filters: []sipv1alpha1.SIPRouteFilter{rewrite, rewrite}},
			"bad-prefix":   {Matches: []sipv1alpha1.SIPRouteMatch{prefix("+1 555", "")}, BackendRefs: to("east")},
			"both-match":   {Matches: []sipv1alpha1.SIPRouteMatch{{Number: &sipv1alpha1.SIPRouteNumberMatch{Prefix: "1"}, User: &sipv1alpha1.SIPRouteUserMatch{Exact: "1"}}}, BackendRefs: to("east")},
			"no-match":     {Matches: []sipv1alpha1.SIPRouteMatch{{}}, BackendRefs: to("east")},
			"edge-header":  {Matches: m, BackendRefs: to("east"), Filters: []sipv1alpha1.SIPRouteFilter{header("X-Edge-Peer", "forged")}},
			"other-header": {Matches: m, BackendRefs: to("east"), Filters: []sipv1alpha1.SIPRouteFilter{header("P-Asserted-Identity", "x")}},
			"crlf":         {Matches: m, BackendRefs: to("east"), Filters: []sipv1alpha1.SIPRouteFilter{header("X-Edge-A", "a\r\nVia: x")}},
			"wrong-field":  {Matches: m, Filters: []sipv1alpha1.SIPRouteFilter{{Type: sipv1alpha1.SIPRouteFilterReject, SetHeader: &sipv1alpha1.SIPRouteSetHeader{Name: "X-Edge-A", Value: "1"}}}},
			"code":         {Matches: m, Filters: []sipv1alpha1.SIPRouteFilter{{Type: sipv1alpha1.SIPRouteFilterReject, Reject: &sipv1alpha1.SIPRouteReject{Code: 200}}}},
		} {
			err := k8sClient.Create(ctx, newRoute(ns, name, rule))
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "%s: %v", name, err)
		}
		dup := newRoute(ns, "dup-names", sipv1alpha1.SIPRouteRule{Name: "a", Matches: m, BackendRefs: to("east")}, sipv1alpha1.SIPRouteRule{Name: "a", Matches: m, BackendRefs: to("west")})
		Expect(apierrors.IsInvalid(k8sClient.Create(ctx, dup))).To(BeTrue())
	})
})
