package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	sipv1alpha1 "github.com/spiegela/freeswitch-operator/api/v1alpha1"
)

// applyRule runs a number rule as Kamailio's dialplan would: the whole number replaced when the regex matches.
func applyRule(r *numberRule, n string) string {
	if r == nil {
		return n
	}
	re := regexp.MustCompile(r.regex)
	if !re.MatchString(n) {
		return n
	}
	return re.ReplaceAllString(n, strings.ReplaceAll(r.repl, `\1`, `${1}`))
}

func TestFormatRules(t *testing.T) {
	national, noPlus := sipv1alpha1.NumberFormatNational, sipv1alpha1.NumberFormatE164NoPlus
	for _, tc := range []struct {
		dir    string
		f      sipv1alpha1.NumberFormat
		cc, in string
		want   string
		ext    int32
	}{
		{dir: "from", f: national, cc: "1", in: "5555550100", want: "+15555550100"}, // TeamUp's 10 digits
		{dir: "to", f: national, cc: "1", in: "+15555550100", want: "5555550100"},
		{dir: "to", f: national, cc: "1", in: "+445555550100", want: "+445555550100"}, // another country's number stays E.164
		{dir: "from", f: noPlus, in: "15555550100", want: "+15555550100"},
		{dir: "to", f: noPlus, in: "+15555550100", want: "15555550100"},                               // TeamUp takes 1 plus 10
		{dir: "from", f: national, cc: "1", in: "SUPPORT0123456789ABC", want: "SUPPORT0123456789ABC"}, // a 20-character name
		{dir: "from", f: national, cc: "1", in: "agent-42", want: "agent-42"},                         // a SIP user name
		{dir: "from", f: national, cc: "1", in: "911", want: "911"},                                   // a short code
		{dir: "from", f: noPlus, in: "12345678901234567890", want: "12345678901234567890"},            // too long to be a number
		{dir: "from", f: sipv1alpha1.NumberFormatE164, in: "5555550100", want: "5555550100"},
		{dir: "from", f: noPlus, in: "7555", want: "+7555"}, // an extension, rewritten unless extensionDigits says so
		{dir: "from", f: noPlus, in: "7555", want: "7555", ext: 4},
		{dir: "from", f: noPlus, in: "75550", want: "+75550", ext: 4},
		{dir: "from", f: national, cc: "1", in: "7555", want: "7555", ext: 4},
		{dir: "from", f: national, cc: "1", in: "5555550100", want: "+15555550100", ext: 4},
		{dir: "to", f: noPlus, in: "+15555550100", want: "15555550100", ext: 4},
		{dir: "from", f: national, cc: "1", in: "911", want: "911", ext: 2}, // fewer than 3 changes nothing
	} {
		if got := applyRule(formatRule(tc.dir, tc.f, tc.cc, tc.ext), tc.in); got != tc.want {
			t.Errorf("%s %s(%s) %q = %q, want %q", tc.dir, tc.f, tc.cc, tc.in, got, tc.want)
		}
	}
	// A number goes out the way it came in: E.164 and back.
	for _, n := range []string{"5555550100", "2125550199"} {
		if got := applyRule(formatRule("to", national, "1", 4), applyRule(formatRule("from", national, "1", 4), n)); got != n {
			t.Errorf("round trip of %s gave %s", n, got)
		}
	}
}

func TestRenderPeerBehaviour(t *testing.T) {
	peers, fleets, creds := checkBehaviour()
	b := renderPeerBehaviour(peers, fleets, creds)
	for k, v := range map[string]string{
		"p::teamup::from": "sbc.example.test", "p::teamup::refer": "edge",
		"p::zoomish::ruri": "zoom.example.test", "p::zoomish::refer": "pass",
		"p::zoomish::re::+1900": "1", "p::zoomish::name": "pass", "f::1::notify": "10", "f::2::notify": "3",
	} {
		if b.entries[k] != v {
			t.Errorf("%s = %q, want %q", k, b.entries[k], v)
		}
	}
	// zoomish writes E.164, so it has no rule; east (no format) neither.
	for _, k := range []string{"p::zoomish::dpfrom", "p::zoomish::dpto", "f::1::dpto", "p::zoomish::from", "p::teamup::ruri", "p::teamup::name", "p::teamup::re::+1900"} {
		if v, ok := b.entries[k]; ok {
			t.Errorf("%s = %q, want none", k, v)
		}
	}
	// One rule per format and way, shared: teamup's way out and west's way in are both E.164 without the +.
	if b.entries["p::teamup::dpto"] == "" || b.entries["p::teamup::dpto"] != b.entries["f::2::dpto"] {
		t.Errorf("teamup's dpto %q and west's %q should be one rule", b.entries["p::teamup::dpto"], b.entries["f::2::dpto"])
	}
	if len(b.rules) != 3 {
		t.Errorf("got %d rules, want 3 (from National 1, from and to E164NoPlus): %+v", len(b.rules), b.rules)
	}
	for _, r := range b.rules {
		if r.dpid < firstNumberDPID || r.dpid >= firstRouteDPID {
			t.Errorf("rule %s has dpid %d, outside the number formats' range", r.key, r.dpid)
		}
	}
	// The same input gives the same IDs.
	if again := renderPeerBehaviour(peers, fleets, creds); !slices.Equal(again.rules, b.rules) {
		t.Error("number rules' dialplan IDs change between renders")
	}

	content, want := b.credTable()
	if !strings.Contains(content, `teamup\:\:pass:0:0:s3cret:0`) {
		t.Errorf("cred table lacks teamup's password:\n%s", content)
	}
	if sum := sha256.Sum256([]byte("s3cret")); strings.Contains(secretDigest("s3cret"), hex.EncodeToString(sum[:8])) {
		t.Error("a password's digest is a plain hash, which can be checked against guesses")
	}
	if strings.Contains(strings.Join(want, " "), "s3cret") || !slices.Contains(want, "teamup::pass="+secretDigest("s3cret")) {
		t.Errorf("what the operator checks the cred table against shows a password, or lacks its digest: %v", want)
	}
}

func TestDialplanTableNumbersThenRoutes(t *testing.T) {
	peers, fleets, creds := checkBehaviour()
	b := renderPeerBehaviour(peers, fleets, creds)
	rt, _ := renderRoutes(checkRoutes(), []dispatchSet{{cluster: "east", setID: 1}, {cluster: "west", setID: 2}}, []string{"bench"})
	content, want := dialplanTable(b, rt)
	lines := strings.Split(strings.TrimSuffix(content, "\n"), "\n")
	if got := len(lines) - 1; got != len(b.rules)+len(rt.dialplanRows) || len(want) != got {
		t.Fatalf("dialplan has %d rows (want %d) and %d checks", got, len(b.rules)+len(rt.dialplanRows), len(want))
	}
	for i, l := range lines[1:] {
		if id, _, _ := strings.Cut(l, ":"); id != strconv.Itoa(i+1) {
			t.Errorf("row %d is numbered %q", i+1, id)
		}
	}
}
