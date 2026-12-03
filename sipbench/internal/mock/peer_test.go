package mock

import (
	"encoding/json"
	"io"
	"log/slog"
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

func TestRequireRequest(t *testing.T) {
	invite := func(ruri, to, from string) *sip.Request {
		var u, tu, fu sip.Uri
		for i, s := range []string{ruri, to, from} {
			if err := sip.ParseUri(s, []*sip.Uri{&u, &tu, &fu}[i]); err != nil {
				t.Fatal(err)
			}
		}
		req := sip.NewRequest(sip.INVITE, u)
		req.AppendHeader(&sip.ToHeader{Address: tu})
		req.AppendHeader(&sip.FromHeader{Address: fu})
		return req
	}
	zoom := &Require{Host: "zoom.test", ToHost: true}
	teamup := &Require{FromName: true}
	for _, c := range []struct {
		r              *Require
		ruri, to, from string
		want           int
	}{
		{zoom, "sip:+15555550100@zoom.test", "sip:+15555550100@zoom.test", "sip:a@192.0.2.1", 0},
		{zoom, "sip:+15555550100@zoom.test", "sip:+15555550100@192.0.2.9", "sip:a@192.0.2.1", 404},
		{zoom, "sip:+15555550100@192.0.2.9", "sip:+15555550100@zoom.test", "sip:a@192.0.2.1", 404},
		{teamup, "sip:+15555550100@192.0.2.9", "sip:+15555550100@192.0.2.9", "sip:a@pbx.test", 0},
		{teamup, "sip:+15555550100@192.0.2.9", "sip:+15555550100@192.0.2.9", "sip:a@192.0.2.1", 403},
		{teamup, "sip:+15555550100@192.0.2.9", "sip:+15555550100@192.0.2.9", "sip:a@[2001:db8::1]", 403},
		{nil, "sip:x@192.0.2.9", "sip:x@192.0.2.9", "sip:a@192.0.2.1", 0},
	} {
		if got, _ := c.r.refuse(invite(c.ruri, c.to, c.from)); got != c.want {
			t.Errorf("%+v %s / To %s / From %s: %d, want %d", c.r, c.ruri, c.to, c.from, got, c.want)
		}
	}
	plus1 := &Require{ReferTo: "+1"}
	for uri, want := range map[string]int{"sip:+15555550100@x.test": 0, "sip:5555550100@x.test": 403, "sip:+445555550100@x.test": 403} {
		var u sip.Uri
		if err := sip.ParseUri(uri, &u); err != nil {
			t.Fatal(err)
		}
		if got, _ := plus1.refuseRefer(u); got != want {
			t.Errorf("Refer-To %s: %d, want %d", uri, got, want)
		}
	}
	if got, _ := (*Require)(nil).refuseRefer(sip.Uri{User: "5"}); got != 0 {
		t.Errorf("no requirement refused a REFER with %d", got)
	}
}

func TestBindingsAPI(t *testing.T) {
	cfg, err := ParseConfig([]byte("routes: {agent: {steps: [{answer: {}}]}}"))
	if err != nil {
		t.Fatal(err)
	}
	s := NewServer(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	now := time.Now()
	s.bindings[""] = map[string][]binding{"+15550100": {
		{contact: sip.Uri{Scheme: "sip", User: "a", Host: "192.0.2.1"}, expires: now.Add(time.Minute)},
		{contact: sip.Uri{Scheme: "sip", User: "b", Host: "192.0.2.2"}, expires: now.Add(-time.Second)},
	}}
	var got map[string][]string
	if err := json.Unmarshal(do(t, s.Handler(), "GET", "/bindings", "").Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || len(got["+15550100"]) != 1 || got["+15550100"][0] != "sip:a@192.0.2.1" {
		t.Errorf("bindings: %v", got)
	}
}

// A config's peer settings survive the copies the server keeps of it (at start and on /reset).
func TestConfigKeepsPeerSettings(t *testing.T) {
	cfg, err := ParseConfig([]byte(`routes: {peer: {challenge: {realm: r, username: u, password: p}, require: {e164: true},
  registrar: {mode: all}, steps: [{answer: {}}]}}`))
	if err != nil {
		t.Fatal(err)
	}
	s := NewServer(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	do(t, s.Handler(), "POST", "/reset", "")
	if r := s.config().Routes["peer"]; r.Challenge == nil || r.Require == nil || r.Registrar == nil {
		t.Errorf("peer settings lost: %+v", r)
	}
}
