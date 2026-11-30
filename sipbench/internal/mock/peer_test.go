package mock

import (
	"testing"
	"time"

	"github.com/emiago/sipgo/sip"
)

func TestRegister(t *testing.T) {
	now := time.Now()
	b := func(user string, secs int) binding {
		return binding{contact: sip.Uri{Scheme: "sip", User: user, Host: "192.0.2.1"}, expires: now.Add(time.Duration(secs) * time.Second)}
	}
	users := func(bs []binding) string {
		out := ""
		for _, x := range bs {
			out += x.contact.User
		}
		return out
	}
	cases := []struct {
		name      string
		mode      string
		cur, adds []binding
		removeAll bool
		want      string
		refused   bool
	}{
		{name: "all adds", mode: RegistrarAll, cur: []binding{b("a", 60)}, adds: []binding{b("b", 60)}, want: "ab"},
		{name: "all refreshes in place", mode: RegistrarAll, cur: []binding{b("a", 60), b("b", 60)}, adds: []binding{b("a", 90)}, want: "ab"},
		{name: "latest replaces", mode: RegistrarLatest, cur: []binding{b("a", 60)}, adds: []binding{b("b", 60)}, want: "b"},
		{name: "single refuses a second", mode: RegistrarSingle, cur: []binding{b("a", 60)}, adds: []binding{b("b", 60)}, want: "a", refused: true},
		{name: "single refreshes the first", mode: RegistrarSingle, cur: []binding{b("a", 60)}, adds: []binding{b("a", 90)}, want: "a"},
		{name: "single after unregister", mode: RegistrarSingle, cur: []binding{b("a", 60)}, adds: []binding{b("a", 0), b("b", 60)}, want: "b"},
		{name: "expires 0 removes", mode: RegistrarAll, cur: []binding{b("a", 60), b("b", 60)}, adds: []binding{b("a", 0)}, want: "b"},
		{name: "wildcard removes all", mode: RegistrarAll, cur: []binding{b("a", 60)}, removeAll: true, want: ""},
	}
	for _, c := range cases {
		got, refused := register(c.mode, c.cur, c.adds, c.removeAll, now)
		if users(got) != c.want || refused != c.refused {
			t.Errorf("%s: got %q refused=%v, want %q refused=%v", c.name, users(got), refused, c.want, c.refused)
		}
	}
}

func TestRequire(t *testing.T) {
	r := &Require{Host: "carrier.test", E164: true}
	for uri, want := range map[string]int{
		"sip:+15555550100@carrier.test": 0,
		"sip:+15555550100@CARRIER.test": 0,
		"sip:+15555550100@other.test":   404,
		"sip:15555550100@carrier.test":  484,
		"sip:+0555@carrier.test":        484,
	} {
		var u sip.Uri
		if err := sip.ParseUri(uri, &u); err != nil {
			t.Fatal(err)
		}
		if got, _ := r.check(u); got != want {
			t.Errorf("%s: %d, want %d", uri, got, want)
		}
	}
	if got, _ := (*Require)(nil).check(sip.Uri{}); got != 0 {
		t.Errorf("no requirement refused with %d", got)
	}
}
