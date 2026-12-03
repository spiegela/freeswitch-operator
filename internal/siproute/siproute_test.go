package siproute

import "testing"

func TestLookupPrecedence(t *testing.T) {
	table := map[string]string{
		UserKey(AnyPeer, "+15550199"):   "exact-any",
		PrefixKey("carrier", "+1555"):   "peer-short",
		PrefixKey(AnyPeer, "+155501"):   "any-long",
		PrefixKey(AnyPeer, "+1555"):     "any-short",
		UserKey("carrier", "+15550100"): "exact-peer",
	}
	for _, tc := range []struct{ peer, user, want string }{
		{"carrier", "+15550199", "exact-any"},  // exact over any prefix, even the peer's
		{"carrier", "+15550100", "exact-peer"}, // the peer's exact
		{"carrier", "+15550123", "any-long"},   // the longer prefix over fromPeer
		{"carrier", "+15559999", "peer-short"}, // fromPeer at equal length
		{"", "+15559999", "any-short"},
		{"", "+44", ""},
		{"", "", ""},
	} {
		if got, _, _ := Lookup(table, tc.peer, tc.user); got != tc.want {
			t.Errorf("%s from %q: %q, want %q", tc.user, tc.peer, got, tc.want)
		}
	}
}

func TestRewrite(t *testing.T) {
	for _, tc := range []struct{ re, repl, in, want string }{
		{`^\+1(\d{10})$`, `1\1`, "+12125550199", "12125550199"},
		{`^\+1(\d{10})$`, `1\1`, "2125550199", "2125550199"}, // no match: unchanged
		{`^0`, `+44`, "0207", "+44"},                         // the whole number becomes the replacement
		{`^(\d)(\d)$`, `$\2\1`, "12", "$21"},
	} {
		if got, err := Rewrite(tc.re, tc.repl, tc.in); err != nil || got != tc.want {
			t.Errorf("%s -> %s on %s: %q %v, want %q", tc.re, tc.repl, tc.in, got, err, tc.want)
		}
	}
	if _, err := Rewrite(`^\d+$`, `\1`, "1"); err == nil {
		t.Error("a missing group should fail")
	}
}

func TestParseDBText(t *testing.T) {
	rows := ParseDBText("id(int) key_name(string)\n1:in\\:\\:*\\:\\:p\\:\\:+1:x\\\\y\n")
	if len(rows) != 1 || rows[0][1] != "in::*::p::+1" || rows[0][2] != `x\y` {
		t.Errorf("%q", rows)
	}
}
