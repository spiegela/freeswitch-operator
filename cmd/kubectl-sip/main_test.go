package main

import (
	"strings"
	"testing"

	sipv1alpha1 "github.com/spiegela/freeswitch-operator/api/v1alpha1"
)

// Tables as the operator renders them (see TestRenderRoutes): a prefix to west with a rewrite and a header, a
// fromPeer prefix to east, a refusal, and a suspended rule.
const routeTable = "id(int,auto) key_name(string) key_type(int) value_type(int) key_value(string) expires(int)\n" +
	"1:in\\:\\:*\\:\\:p\\:\\:+1555010:0:0:older/support:0\n" +
	"2:in\\:\\:bench\\:\\:p\\:\\:+1555:0:0:newer/peer:0\n" +
	"3:in\\:\\:*\\:\\:p\\:\\:+1900:0:0:older/barred:0\n" +
	"4:r\\:\\:older/support\\:\\:ds:0:0:2=4;1=4:0\n" +
	"5:r\\:\\:older/support\\:\\:dp:0:0:1234:0\n" +
	"6:r\\:\\:older/support\\:\\:h\\:\\:0:0:0:X-Edge-Assistant\\: support:0\n" +
	"7:r\\:\\:newer/peer\\:\\:ds:0:0:1=4:0\n" +
	"8:r\\:\\:older/barred\\:\\:reject:0:0:403:0\n" +
	"9:r\\:\\:older/barred\\:\\:reason:0:0:Rejected:0\n" +
	"10:in\\:\\:*\\:\\:p\\:\\:+1800:0:0:older/stopped:0\n" +
	"11:r\\:\\:older/stopped\\:\\:ds:0:0:1=4:0\n" +
	"12:r\\:\\:older/stopped\\:\\:suspended:0:0:1:0\n"

const dialplanTable = "id(int,auto) dpid(int) pr(int) match_op(int) match_exp(string) match_len(int) " +
	"subst_exp(string) repl_exp(string) attrs(string)\n" +
	"1:1234:0:1:^\\\\+1(\\\\d{10})$:0:^\\\\+1(\\\\d{10})$:1\\\\1:older/support\n"

func TestExplain(t *testing.T) {
	kc := &sipv1alpha1.KamailioCluster{Status: sipv1alpha1.KamailioClusterStatus{
		Sets: []sipv1alpha1.DispatchSet{
			{FreeswitchCluster: "west", SetID: 2}, {FreeswitchCluster: "east", SetID: 1}},
		Tables:        []sipv1alpha1.KamailioTable{{Name: "route", Hash: "a", ReloadedHash: "a"}},
		Replicas:      2,
		ReadyReplicas: 2,
	}}
	tables := map[string]string{"route": routeTable, "dialplan": dialplanTable}
	for _, tc := range []struct {
		number, peer string
		want         []string
	}{
		{"+15550101234", "bench", []string{"older/support (number prefix +1555010)", "number: 15550101234",
			"X-Edge-Assistant: support", "failover order: west, east", "2/2 ready"}},
		{"+15559999", "bench", []string{"newer/peer (number prefix +1555 from bench)", "failover order: east"}},
		{"+15559999", "", []string{"no route matches; spec.dispatch: west, east"}},
		{"+19005550000", "", []string{"refused: 403 Rejected"}},
		{"+18005550000", "", []string{"refused: 403 Route Suspended"}},
	} {
		out, err := explain(kc, tables, tc.number, tc.peer)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range tc.want {
			if !strings.Contains(out, w) {
				t.Errorf("%s from %q: no %q in\n%s", tc.number, tc.peer, w, out)
			}
		}
	}
	kc.Status.Tables[0].ReloadedHash = "b"
	if out, _ := explain(kc, tables, "+1", ""); !strings.Contains(out, "not yet reloaded") {
		t.Errorf("pending reload not said:\n%s", out)
	}
}

// Outbound keys as the operator renders them (see TestRenderOutbound): any fleet's +1 to two Peers with a caller ID
// policy, a dial code's rule for set 2, a suspended rule, a refusal and an IVR application's rule.
const outTable = "id(int,auto) key_name(string) key_type(int) value_type(int) key_value(string) expires(int)\n" +
	"1:oc\\:\\:2\\:\\:7001:0:0:1:0\n" +
	"2:out\\:\\:*\\:\\:p\\:\\:+1:0:0:out/us:0\n" +
	"3:out\\:\\:2~7001\\:\\:p\\:\\:+1:0:0:out/tenant:0\n" +
	"4:out\\:\\:*\\:\\:p\\:\\:+33:0:0:out/stopped:0\n" +
	"5:out\\:\\:*\\:\\:p\\:\\:+1900:0:0:out/premium:0\n" +
	"6:r\\:\\:out/us\\:\\:cid\\:\\:+15550100:0:0:1:0\n" +
	"7:r\\:\\:out/us\\:\\:cidd:0:0:+15550100:0\n" +
	"8:r\\:\\:out/us\\:\\:p\\:\\:0:0:0:carrier-a:0\n" +
	"9:r\\:\\:out/us\\:\\:p\\:\\:1:0:0:carrier-b:0\n" +
	"10:r\\:\\:out/tenant\\:\\:p\\:\\:0:0:0:pbx:0\n" +
	"11:r\\:\\:out/stopped\\:\\:suspended:0:0:1:0\n" +
	"12:r\\:\\:out/premium\\:\\:reject:0:0:403:0\n" +
	"13:r\\:\\:out/premium\\:\\:reason:0:0:Rejected:0\n" +
	"14:out\\:\\:*\\:\\:p\\:\\:+1555017:0:0:out/menu:0\n" +
	"15:r\\:\\:out/menu\\:\\:cidd:0:0:+15550100:0\n" +
	"16:r\\:\\:out/menu\\:\\:ds:0:0:2=4;1=4:0\n" +
	"17:r\\:\\:out/menu\\:\\:h\\:\\:0:0:0:X-Edge-App\\: ivr:0\n"

func TestExplainOut(t *testing.T) {
	kc := &sipv1alpha1.KamailioCluster{Status: sipv1alpha1.KamailioClusterStatus{
		Sets: []sipv1alpha1.DispatchSet{{FreeswitchCluster: "west", SetID: 2}, {FreeswitchCluster: "east", SetID: 1}},
	}}
	tables := map[string]string{"route": outTable}
	for _, tc := range []struct {
		number, fleet string
		want          []string
	}{
		{"+15551230000", "east", []string{"out/us (number prefix +1)",
			"1 listed numbers kept; any other replaced by +15550100",
			"Peers, in failover order: Peer carrier-a, Peer carrier-b"}},
		{"7001+15551230000", "west", []string{"dial code 7001 taken off",
			"out/tenant (number prefix +1 from the fleet's set 2 with dial code 7001)", "Peer pbx"}},
		{"7001+15551230000", "east", []string{"no outbound rule matches; refused: 403 No Route"}},
		{"+33155512300", "east", []string{"refused: 403 Route Suspended"}},
		{"+19005550100", "east", []string{"refused: 403 Rejected"}},
		{"+447700900123", "east", []string{"no outbound rule matches"}},
		{"+15550177", "east", []string{"out/menu (number prefix +1555017)",
			"headers: X-Edge-Route: out/menu; X-Edge-App: ivr", "fleets, in failover order: west, east"}},
	} {
		out, err := explainOut(kc, tables, tc.number, tc.fleet)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range tc.want {
			if !strings.Contains(out, w) {
				t.Errorf("%s from %s: no %q in\n%s", tc.number, tc.fleet, w, out)
			}
		}
	}
	if _, err := explainOut(kc, tables, "+1", "north"); err == nil {
		t.Error("a fleet the cluster doesn't dispatch to: no error")
	}
}
