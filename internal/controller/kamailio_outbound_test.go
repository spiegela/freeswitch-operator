package controller

import (
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	sipv1alpha1 "github.com/spiegela/freeswitch-operator/api/v1alpha1"
	"github.com/spiegela/freeswitch-operator/internal/siproute"
)

func outMatch(p, fleet, code string) sipv1alpha1.SIPRouteMatch {
	return sipv1alpha1.SIPRouteMatch{Number: &sipv1alpha1.SIPRouteNumberMatch{Prefix: p}, FromBackend: &sipv1alpha1.SIPRouteFromBackend{Fleet: fleet, DialCode: code}}
}

func toPeers(peers ...string) []sipv1alpha1.SIPRouteBackendRef {
	out := make([]sipv1alpha1.SIPRouteBackendRef, len(peers))
	for i, p := range peers {
		out[i] = sipv1alpha1.SIPRouteBackendRef{Kind: sipv1alpha1.SIPRouteBackendPeer, Name: p}
	}
	return out
}

func callerID(def string, numbers ...string) sipv1alpha1.SIPRouteFilter {
	return sipv1alpha1.SIPRouteFilter{Type: sipv1alpha1.SIPRouteFilterSetCallerID, SetCallerID: &sipv1alpha1.SIPRouteSetCallerID{Numbers: numbers, Default: def}}
}

// checkOutbound is check-kamailio-outbound's edge. Fleets: east (set 1, E.164, at most 1 outbound call) and west (set
// 2, E.164 without +). Peers: carrier-a (set 100, at .41, takes E.164 without +, from sbc.example.test), carrier-b
// (101, at .42), pbx (102, at .41, a cap of 1 call and +1 but not +1900) and voice-ai (103, at .41, reached as
// ai.example.test, challenging support-agent's calls). East's transfer legs keep X-Conversation-Id. Routes, outbound: out/us (+1 from any fleet, caller IDs
// +15550100 and +15550101, default +15550100, to carrier-a then carrier-b), out/premium (+1900, refused), out/strict
// (+44, +15550100 only, no default), out/tenant (west's +1 after code 7001, to the pbx, transfers under its caller ID
// check), out/agent (support-agent,
// to voice-ai with the route's own credentials), out/stopped (+33, suspended), out/app (+1555017, to the IVR
// application ivr on west); inbound: in/to-ai (+15550191 to
// voice-ai, through a fleet).
func checkOutbound() (routes []sipv1alpha1.SIPRoute, peers []*sipv1alpha1.Peer, fleets []dispatchSet, sets []peerSet, cred map[string]string) {
	at := func(n string) []sipv1alpha1.PeerDestination {
		return []sipv1alpha1.PeerDestination{{URI: "sip:172.30.0." + n + ":5060", HealthCheck: ptr.To(false)}}
	}
	peer := func(name string, spec sipv1alpha1.PeerSpec) *sipv1alpha1.Peer {
		return &sipv1alpha1.Peer{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: spec}
	}
	peers = []*sipv1alpha1.Peer{
		peer("carrier-a", sipv1alpha1.PeerSpec{Sources: []string{"198.51.100.1/32"}, Destinations: at("41"),
			Numbers: &sipv1alpha1.PeerNumbers{Inbound: sipv1alpha1.NumberFormatE164, Outbound: sipv1alpha1.NumberFormatE164NoPlus},
			Hosts:   &sipv1alpha1.PeerHosts{From: "sbc.example.test"}}),
		peer("carrier-b", sipv1alpha1.PeerSpec{Sources: []string{"198.51.100.2/32"}, Destinations: at("42")}),
		peer("pbx", sipv1alpha1.PeerSpec{Sources: []string{"198.51.100.3/32"}, Destinations: at("41"), MaxCalls: ptr.To[int32](1),
			AllowedDestinations: &sipv1alpha1.PeerAllowedDestinations{Prefixes: []string{"+1"}, Except: []string{"+1900"}}}),
		peer("voice-ai", sipv1alpha1.PeerSpec{Sources: []string{"198.51.100.4/32"}, Destinations: at("41"),
			Hosts: &sipv1alpha1.PeerHosts{RequestURI: "ai.example.test"}}),
	}
	for i, p := range peers {
		sets = append(sets, peerSet{peer: p, setID: int32(100 + i)})
	}
	fleets = []dispatchSet{{cluster: "east", setID: 1, maxOut: ptr.To[int32](1), xfer: &sipv1alpha1.FleetTransfers{Headers: []string{"X-Conversation-Id"}}},
		{cluster: "west", setID: 2, numbers: &sipv1alpha1.FleetNumbers{Format: sipv1alpha1.NumberFormatE164NoPlus}}}
	reject := sipv1alpha1.SIPRouteFilter{Type: sipv1alpha1.SIPRouteFilterReject, Reject: &sipv1alpha1.SIPRouteReject{Code: 403}}
	agent := sipv1alpha1.SIPRouteMatch{User: &sipv1alpha1.SIPRouteUserMatch{Exact: "support-agent"}, FromBackend: &sipv1alpha1.SIPRouteFromBackend{}}
	tenantID := callerID("+15550170", "+15550170")
	tenantID.SetCallerID.Transfers = sipv1alpha1.SIPRouteTransferCallerIDRule
	app := sipv1alpha1.SIPRouteFilter{Type: sipv1alpha1.SIPRouteFilterSetHeader, SetHeader: &sipv1alpha1.SIPRouteSetHeader{Name: "X-Edge-App", Value: "ivr"}}
	withCreds := toPeers("voice-ai")
	withCreds[0].AuthSecretRef = &sipv1alpha1.PeerSecretRef{Name: "agent-creds"}
	routes = []sipv1alpha1.SIPRoute{
		testRoute("out", 0,
			sipv1alpha1.SIPRouteRule{Name: "us", Matches: []sipv1alpha1.SIPRouteMatch{outMatch("+1", "", "")},
				Filters: []sipv1alpha1.SIPRouteFilter{callerID("+15550100", "+15550100", "+15550101")}, BackendRefs: toPeers("carrier-a", "carrier-b")},
			sipv1alpha1.SIPRouteRule{Name: "premium", Matches: []sipv1alpha1.SIPRouteMatch{outMatch("+1900", "", "")}, Filters: []sipv1alpha1.SIPRouteFilter{reject}},
			sipv1alpha1.SIPRouteRule{Name: "strict", Matches: []sipv1alpha1.SIPRouteMatch{outMatch("+44", "", "")},
				Filters: []sipv1alpha1.SIPRouteFilter{callerID("", "+15550100")}, BackendRefs: toPeers("carrier-a")},
			sipv1alpha1.SIPRouteRule{Name: "tenant", Matches: []sipv1alpha1.SIPRouteMatch{outMatch("+1", "west", "7001")},
				Filters: []sipv1alpha1.SIPRouteFilter{tenantID}, BackendRefs: toPeers("pbx")},
			sipv1alpha1.SIPRouteRule{Name: "agent", Matches: []sipv1alpha1.SIPRouteMatch{agent},
				Filters: []sipv1alpha1.SIPRouteFilter{callerID("+15550100", "+15550100")}, BackendRefs: withCreds},
			sipv1alpha1.SIPRouteRule{Name: "stopped", Matches: []sipv1alpha1.SIPRouteMatch{outMatch("+33", "", "")}, Suspended: true,
				Filters: []sipv1alpha1.SIPRouteFilter{callerID("+15550100", "+15550100")}, BackendRefs: toPeers("carrier-a")},
			sipv1alpha1.SIPRouteRule{Name: "app", Matches: []sipv1alpha1.SIPRouteMatch{outMatch("+1555017", "", "")},
				Filters: []sipv1alpha1.SIPRouteFilter{callerID("+15550100", "+15550100"), app}, BackendRefs: to("west")},
		),
		testRoute("in", 5,
			sipv1alpha1.SIPRouteRule{Name: "to-ai", Matches: []sipv1alpha1.SIPRouteMatch{user("+15550191", "")}, BackendRefs: toPeers("voice-ai")},
		),
	}
	cred = map[string]string{siproute.RuleKey("out/agent", "voice-ai::user"): "route-user", siproute.RuleKey("out/agent", "voice-ai::pass"): "route-pass"}
	return routes, peers, fleets, sets, cred
}

func TestRenderOutbound(t *testing.T) {
	routes, _, fleets, sets, _ := checkOutbound()
	names := make([]string, 0, len(sets))
	for _, s := range sets {
		names = append(names, s.peer.Name)
	}
	rt, outcomes := renderRoutes(routes, fleets, nil, names...)
	table := siproute.ParseHTable(rt.route)
	for _, tc := range []struct{ set, user, rule string }{
		{"1", "+15551230000", "out/us"},
		{"1", "+19005550100", "out/premium"},   // the longer prefix
		{"2", "700115551230000", "out/tenant"}, // west writes 1 plus 10, made E.164 once the code is off
		{"2", "70014455512300", ""},            // a code's call is matched among its rules only
		{"1", "70015551230000", ""},            // east's rules name no code: 7001 is part of an unrouted number
		{"1", "support-agent", "out/agent"},
		{"1", "+15550177", "out/app"},
		{"1", "+815551230000", ""},
	} {
		code, rest := siproute.DialCode(table, tc.set, tc.user)
		if tc.set == "2" {
			rest = "+" + rest
		}
		if got, _, _ := siproute.LookupOut(table, tc.set, code, rest); got != tc.rule {
			t.Errorf("%s from set %s: rule %q, want %q", tc.user, tc.set, got, tc.rule)
		}
	}
	for k, want := range map[string]string{
		siproute.RuleKey("out/us", "p::0"):              "carrier-a",
		siproute.RuleKey("out/us", "p::1"):              "carrier-b",
		siproute.RuleKey("out/us", "cid::+15550101"):    "1",
		siproute.RuleKey("out/us", "cidd"):              "+15550100",
		siproute.RuleKey("out/strict", "cidd"):          "",
		siproute.RuleKey("out/us", "cidv"):              "+15550100", // a transfer's Diversion: the default
		siproute.RuleKey("out/strict", "cidv"):          "+15550100", // or the first number
		siproute.RuleKey("out/tenant", "cidv"):          "",
		siproute.RuleKey("out/tenant", "cidx"):          "Rule",
		siproute.RuleKey("out/us", "cidx"):              "",
		siproute.RuleKey("out/stopped", "suspended"):    "1",
		siproute.RuleKey("out/app", "ds"):               "2=4", // fleets, not Peers: an IVR application's
		siproute.RuleKey("out/app", "p::0"):             "",
		siproute.RuleKey("out/app", "h::0"):             "X-Edge-App: ivr",
		siproute.RuleKey("in/to-ai", "p::0"):            "voice-ai",
		siproute.RuleKey("in/to-ai", "ds"):              "",
		siproute.RuleKey("out/premium", "reject"):       "403",
		siproute.CodeKey("2", "7001"):                   "1",
		siproute.UserKey(siproute.AnyPeer, "+15550191"): "in/to-ai",
	} {
		if table[k] != want {
			t.Errorf("%s = %q, want %q", k, table[k], want)
		}
	}
	if b := renderPeerBehaviour(nil, fleets, nil); b.entries["f::1::xh::x-conversation-id"] != "1" || b.entries["f::2::xh::x-conversation-id"] != "" {
		t.Errorf("east's transfer headers: %v", b.entries)
	}
	if !slices.Equal(rt.suspended, []string{"out/stopped"}) {
		t.Errorf("suspended %v", rt.suspended)
	}
	if c := outcomes["out"].creds; len(c) != 1 || c[0] != (credRef{rule: "out/agent", peer: "voice-ai", secret: "agent-creds"}) {
		t.Errorf("creds %v", c)
	}
	for name, o := range outcomes {
		if len(o.unresolved)+len(o.invalid)+len(o.conflicts) > 0 {
			t.Errorf("%s: %+v", name, o)
		}
	}

	// A Peer without destinations, or an unknown fleet, doesn't resolve; the rule then answers 503.
	bad := testRoute("bad", 0, sipv1alpha1.SIPRouteRule{Name: "x", Matches: []sipv1alpha1.SIPRouteMatch{outMatch("+1", "", "")},
		Filters: []sipv1alpha1.SIPRouteFilter{callerID("+15550100", "+15550100")}, BackendRefs: toPeers("nowhere")},
		sipv1alpha1.SIPRouteRule{Name: "y", Matches: []sipv1alpha1.SIPRouteMatch{outMatch("+44", "gone", "")},
			Filters: []sipv1alpha1.SIPRouteFilter{callerID("+15550100", "+15550100")}, BackendRefs: toPeers("carrier-a")})
	rt, outcomes = renderRoutes([]sipv1alpha1.SIPRoute{bad}, fleets, nil, names...)
	table = siproute.ParseHTable(rt.route)
	if table[siproute.RuleKey("bad/x", "reject")] != "503" || len(outcomes["bad"].unresolved) != 2 ||
		!strings.Contains(strings.Join(outcomes["bad"].unresolved, ";"), "fleet gone") {
		t.Errorf("%v %+v", table, outcomes["bad"])
	}
}

func TestOutboundBehaviourKeys(t *testing.T) {
	_, peers, fleets, _, _ := checkOutbound()
	b := renderPeerBehaviour(peers, fleets, nil)
	for k, want := range map[string]string{
		"p::pbx::max":        "1",
		"p::pbx::ad":         "1",
		"p::pbx::ad::+1":     "1",
		"p::pbx::ad::+1900":  "0",
		"f::1::maxout":       "1",
		"f::1::name":         "east",
		"f::2::maxout":       "",
		"p::carrier-a::from": "sbc.example.test",
	} {
		if b.entries[k] != want {
			t.Errorf("%s = %q, want %q", k, b.entries[k], want)
		}
	}
}

func TestSuspensionChanges(t *testing.T) {
	got := suspensionChanges([]string{"a/1", "a/2"}, []string{"a/2", "a/3"})
	if len(got) != 2 || got["a/1"] || !got["a/3"] {
		t.Errorf("%v", got)
	}
}
