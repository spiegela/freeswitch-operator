package main

import (
	"strings"
	"testing"

	sipv1alpha1 "github.com/spiegela/freeswitch-operator/api/v1alpha1"
)

// Tables as the operator renders them (see TestRenderRoutes): a prefix to west with a rewrite and a header, a
// fromPeer prefix to east, and a refusal.
const routeTable = "id(int,auto) key_name(string) key_type(int) value_type(int) key_value(string) expires(int)\n" +
	"1:in\\:\\:*\\:\\:p\\:\\:+1555010:0:0:older/support:0\n" +
	"2:in\\:\\:bench\\:\\:p\\:\\:+1555:0:0:newer/peer:0\n" +
	"3:in\\:\\:*\\:\\:p\\:\\:+1900:0:0:older/barred:0\n" +
	"4:r\\:\\:older/support\\:\\:ds:0:0:2=4;1=4:0\n" +
	"5:r\\:\\:older/support\\:\\:dp:0:0:1234:0\n" +
	"6:r\\:\\:older/support\\:\\:h\\:\\:0:0:0:X-Edge-Assistant\\: support:0\n" +
	"7:r\\:\\:newer/peer\\:\\:ds:0:0:1=4:0\n" +
	"8:r\\:\\:older/barred\\:\\:reject:0:0:403:0\n" +
	"9:r\\:\\:older/barred\\:\\:reason:0:0:Rejected:0\n"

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
