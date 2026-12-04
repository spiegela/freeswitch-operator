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

func TestOutbound(t *testing.T) {
	table := map[string]string{
		CodeKey("3", "7001"):                         "1",
		CodeKey(AnyPeer, "70"):                       "1",
		OutPrefixKey("3", "+1"):                      "fleet-us",
		OutPrefixKey(AnyPeer, "+1"):                  "any-us",
		OutPrefixKey(AnyPeer, "+1900"):               "premium",
		OutPrefixKey(OutScope("3", "7001"), "+1"):    "tenant",
		OutUserKey(AnyPeer, "support-agent"):         "agent",
		OutPrefixKey(OutScope(AnyPeer, "70"), "+44"): "uk-code",
	}
	for _, tc := range []struct{ set, user, code, rest string }{
		{"3", "70015551230000", "7001", "5551230000"}, // the longest code the fleet's rules name
		{"4", "70015551230000", "70", "015551230000"}, // another fleet knows only the any-fleet code
		{"3", "+15551230000", "", "+15551230000"},
	} {
		if code, rest := DialCode(table, tc.set, tc.user); code != tc.code || rest != tc.rest {
			t.Errorf("%s from set %s: %q %q, want %q %q", tc.user, tc.set, code, rest, tc.code, tc.rest)
		}
	}
	for _, tc := range []struct{ set, code, user, want string }{
		{"3", "", "+15551230000", "fleet-us"}, // the fleet's over any at equal length
		{"4", "", "+15551230000", "any-us"},
		{"3", "", "+19005550100", "premium"}, // the longer prefix over the fleet's
		{"3", "7001", "+15551230000", "tenant"},
		{"3", "7001", "+445551230000", ""}, // a code is matched among its own rules only
		{"3", "70", "+445551230000", "uk-code"},
		{"3", "", "support-agent", "agent"},
		{"3", "", "+33", ""},
	} {
		if got, _, _ := LookupOut(table, tc.set, tc.code, tc.user); got != tc.want {
			t.Errorf("%s from set %s with code %q: %q, want %q", tc.user, tc.set, tc.code, got, tc.want)
		}
	}
}
