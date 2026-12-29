package scenario

import (
	"strings"
	"testing"
)

func TestTLSCalls(t *testing.T) {
	for name, c := range map[string]struct{ requires, call, want string }{
		"tls":          {"[tls]", "transport: tls, srtp: true, expect: {status: 200}", ""},
		"no tls cap":   {"[mock]", "transport: tls, expect: {status: 200}", "needs requires: [tls]"},
		"legacy":       {"[tls]", "transport: tls, legacyCipher: true, keepaliveMs: 5000, expect: {status: 200}", ""},
		"legacy, udp":  {"[tls]", "legacyCipher: true, expect: {status: 200}", "need transport: tls"},
		"refused":      {"[tls]", "transport: tls, expect: {tlsRefused: true}", ""},
		"refused, 200": {"[tls]", "transport: tls, expect: {tlsRefused: true, status: 200}", "not both"},
		"no status":    {"[tls]", "transport: tls, expect: {}", "expect.tlsRefused is required"},
		"srtp on udp":  {"[tls]", "srtp: true, expect: {status: 200}", "needs transport: tls"},
		"tls traced":   {"[tls, sip-trace]", "transport: tls, expect: {status: 200, sip: [{in: 200 INVITE, min: 1}]}", "over TLS"},
		"no transport": {"[tls]", "transport: sctp, expect: {status: 200}", "must be tls"},
	} {
		_, err := Parse([]byte("name: s\nrequires: " + c.requires + "\ncalls:\n  - {id: a, to: agent, " + c.call + "}\n"))
		if (c.want == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want %q", name, err, c.want)
		}
	}
}

func TestShippedScenariosLoad(t *testing.T) {
	ss, err := LoadDir("../../scenarios")
	if err != nil {
		t.Fatal(err)
	}
	if len(ss) < 10 {
		t.Fatalf("loaded %d scenarios, expected the full set", len(ss))
	}
	names := map[string]bool{}
	long := 0
	for _, s := range ss {
		if names[s.Name] {
			t.Errorf("duplicate scenario name %q", s.Name)
		}
		names[s.Name] = true
		if s.Long {
			long++
		}
	}
	// -short (pull requests) must still run most of the set.
	if long == 0 || long*2 > len(ss) {
		t.Errorf("%d of %d scenarios are marked long; want some, and fewer than half", long, len(ss))
	}
}

func TestParse(t *testing.T) {
	s, err := Parse([]byte(`
name: x
requires: [mock, codec:g722]
calls:
  - id: a
    to: agent
    codecs: [pcma]
    headers: {X-A: "1"}
    steps:
      - tone: {hz: 600, ms: 100}
      - digits: {digits: "12#"}
      - hangup: {}
    expect:
      status: 200
      digits: ""
      backend: {calls: 0}
`))
	if err != nil {
		t.Fatal(err)
	}
	c := s.Calls[0]
	if c.Expect.Digits == nil || *c.Expect.Digits != "" {
		t.Errorf("an explicit empty digits expectation must be kept")
	}
	if c.Expect.Backend.Calls == nil || *c.Expect.Backend.Calls != 0 {
		t.Errorf("calls: 0 must be kept")
	}
	if got := s.Missing(map[string]bool{"mock": true}); len(got) != 1 || got[0] != "codec:g722" {
		t.Errorf("Missing = %v", got)
	}
}

const fleetCalls = "name: x\nrequires: [fleet]\ncalls: [{id: a, to: b, expect: {status: 200}}]\n"

func TestParseActions(t *testing.T) {
	s, err := Parse([]byte(`
name: x
requires: [mock, fleet, node-blackout]
calls:
  - {id: a, to: agent, expect: {status: 200}}
  - {id: b, to: agent, startAfter: drained, expect: {status: 200, backend: {otherNodeThan: a}}}
actions:
  - {name: drained, afterAnswered: a, afterMs: 100, drainNodeOf: a}
  - {waitMember: {of: a, state: Draining}}
  - {hangup: a}
  - {uncordon: {}}
  - {rollFleet: {}}
  - {breakConfig: {configMap: c, key: k, replace: x, with: y}}
  - {expectRollStuck: {forMs: 10}}
  - {restoreConfig: {}}
  - {afterEnded: a, waitFleetCurrent: {timeoutMs: 5}}
  - {blackoutNodeOf: {of: a, forMs: 1000}}
  - {waitNode: {of: a, state: NotReady}}
`))
	if err != nil {
		t.Fatal(err)
	}
	kinds := make([]string, 0, len(s.Actions))
	for i := range s.Actions {
		kinds = append(kinds, s.Actions[i].Kind())
	}
	want := "drainNodeOf waitMember hangup uncordon rollFleet breakConfig expectRollStuck restoreConfig waitFleetCurrent " +
		"blackoutNodeOf waitNode"
	if got := strings.Join(kinds, " "); got != want {
		t.Errorf("kinds = %s", got)
	}
	if !s.NeedsFleet() {
		t.Errorf("NeedsFleet = false")
	}
	hangupOnly, err := Parse([]byte("name: y\ncalls: [{id: a, to: b, expect: {status: 200}}]\nactions: [{afterMs: 5, hangup: a}]"))
	if err != nil {
		t.Fatal(err)
	}
	if hangupOnly.NeedsFleet() {
		t.Errorf("hanging up a call doesn't need the fleet")
	}
}

func TestParseMediaAddress(t *testing.T) {
	for _, addr := range []string{"203.0.113.5", "2001:db8::5"} {
		if _, err := Parse([]byte("name: x\ncalls: [{id: a, to: b, expect: {status: 200, mediaAddress: '" + addr + "'}}]")); err != nil {
			t.Errorf("%s: %v", addr, err)
		}
	}
	s, err := Parse([]byte(fleetCalls))
	if err != nil {
		t.Fatal(err)
	}
	if s.NeedsFleet() {
		t.Errorf("requiring fleet alone doesn't need it")
	}
	s, err = Parse([]byte("name: x\nrequires: [fleet]\ncalls: [{id: a, to: b, expect: {status: 200, mediaAddress: fleet}}]"))
	if err != nil {
		t.Fatal(err)
	}
	if !s.NeedsFleet() {
		t.Errorf("checking media addresses against the fleet needs it")
	}
}

func TestParseErrors(t *testing.T) {
	cases := map[string]string{
		"unknown field":          "name: x\nbogus: 1\noptions: {expectStatus: 200}",
		"no name":                "options: {expectStatus: 200}",
		"nothing to do":          "name: x",
		"missing status":         "name: x\ncalls: [{id: a, to: b}]",
		"duplicate id":           "name: x\ncalls: [{id: a, to: b, expect: {status: 200}}, {id: a, to: b, expect: {status: 200}}]",
		"unknown codec":          "name: x\ncalls: [{id: a, to: b, codecs: [opus], expect: {status: 200}}]",
		"answer from caller":     "name: x\ncalls: [{id: a, to: b, steps: [{answer: {}}], expect: {status: 200}}]",
		"bad endedBy":            "name: x\ncalls: [{id: a, to: b, expect: {status: 200, endedBy: both}}]",
		"infos min over max":     "name: x\ncalls: [{id: a, to: b, expect: {status: 200, backend: {infos: [{min: 2, max: 1}]}}}]",
		"infos negative":         "name: x\ncalls: [{id: a, to: b, expect: {status: 200, target: {infos: [{max: -1}]}}}]",
		"livekit unrequired":     "name: x\ncalls: [{id: a, to: b, expect: {status: 200, livekit: {}}}]",
		"callTrace unrequired":   "name: x\nrequires: [sip-trace]\ncalls: [{id: a, to: b, expect: {status: 200, callTrace: {outcome: answered}}}]",
		"callTrace no sip-trace": "name: x\nrequires: [call-trace]\ncalls: [{id: a, to: b, expect: {status: 200, callTrace: {outcome: answered}}}]",
		"cdr unrequired":         "name: x\nrequires: [sip-trace, call-trace]\ncalls: [{id: a, to: b, expect: {status: 200, cdr: {outcome: busy}}}]",
		"cdr no sip-trace":       "name: x\nrequires: [cdr, edge-capture]\ncalls: [{id: a, to: b, expect: {status: 200, cdr: {outcome: busy}}}]",
		"cdr no edge capture":    "name: x\nrequires: [sip-trace, call-trace, cdr]\ncalls: [{id: a, to: b, expect: {status: 200, cdr: {outcome: busy}}}]",
		"livekit data bounds":    "name: x\nrequires: [livekit]\ncalls: [{id: a, to: b, expect: {status: 200, livekit: {data: [{min: 3, max: 1}]}}}]",
		"empty route":            "name: x\noptions: {expectStatus: 200}\nbackend: {routes: {r: {steps: []}}}",
		"node unrequired":        "name: x\nraw: [{id: r, at: node, message: OPTIONS, expect: {status: 200}}]",
		"node for a call":        "name: x\nrequires: [fleet]\ncalls: [{id: a, to: b, at: node, expect: {status: 200}}]",
		"two kinds":              fleetCalls + "actions: [{rollFleet: {}, hangup: a}]",
		"no kind":                fleetCalls + "actions: [{afterMs: 5}]",
		"unknown call":           fleetCalls + "actions: [{drainNodeOf: b}]",
		"unknown trigger":        fleetCalls + "actions: [{afterAnswered: b, rollFleet: {}}]",
		"bad member state":       fleetCalls + "actions: [{waitMember: {of: a, state: Sleepy}}]",
		"no stuck time":          fleetCalls + "actions: [{expectRollStuck: {}}]",
		"blackout unrequired":    fleetCalls + "actions: [{blackoutNodeOf: {of: a, forMs: 1000}}]",
		"blackout no time": "name: x\nrequires: [fleet, node-blackout]\ncalls: [{id: a, to: b, expect: {status: 200}}]\n" +
			"actions: [{blackoutNodeOf: {of: a}}]",
		"blackout too long": "name: x\nrequires: [fleet, node-blackout]\ncalls: [{id: a, to: b, expect: {status: 200}}]\n" +
			"actions: [{blackoutNodeOf: {of: a, forMs: 3600000}}]",
		"blackout no call": "name: x\nrequires: [fleet, node-blackout]\ncalls: [{id: a, to: b, expect: {status: 200}}]\n" +
			"actions: [{blackoutNodeOf: {of: b, forMs: 1000}}]",
		"blackout repeated": "name: x\nrequires: [fleet, node-blackout]\ncalls: [{id: a, to: b, repeat: {count: 2}, expect: {status: 200}}]\n" +
			"actions: [{blackoutNodeOf: {of: a, forMs: 1000}}]",
		"wait node repeated": "name: x\nrequires: [fleet]\ncalls: [{id: a, to: b, repeat: {count: 2}, expect: {status: 200}}]\n" +
			"actions: [{waitNode: {of: a, state: Ready}}]",
		"move unrequired": fleetCalls + "actions: [{moveFreeswitchOf: a}]",
		"move untracked": "name: x\nrequires: [fleet, spare-node]\ncalls: [{id: a, to: b, expect: {status: 200}}]\n" +
			"actions: [{moveFreeswitchOf: a}]",
		"crash untracked":   fleetCalls + "actions: [{crashFreeswitchOf: a}]",
		"recover untracked": fleetCalls + "actions: [{expectRecovered: a}]",
		"move no call": "name: x\nrequires: [fleet, spare-node, call-recovery]\ncalls: [{id: a, to: b, expect: {status: 200}}]\n" +
			"actions: [{moveFreeswitchOf: b}]",
		"move repeated": "name: x\nrequires: [fleet, spare-node, call-recovery]\ncalls: [{id: a, to: b, repeat: {count: 2}, expect: {status: 200}}]\n" +
			"actions: [{moveFreeswitchOf: a}]",
		"kill app unrequired":    fleetCalls + "actions: [{killAppOf: a}]",
		"kill app no call":       "name: x\nrequires: [fleet, ivr]\ncalls: [{id: a, to: b, expect: {status: 200}}]\nactions: [{killAppOf: b}]",
		"kill app repeated":      "name: x\nrequires: [fleet, ivr]\ncalls: [{id: a, to: b, repeat: {count: 2}, expect: {status: 200}}]\nactions: [{killAppOf: a}]",
		"app elsewhere, no kill": "name: x\nrequires: [fleet, ivr]\ncalls: [{id: a, to: b, expect: {status: 200}}]\nactions: [{expectAppElsewhere: a}]",
		"bad node state":         fleetCalls + "actions: [{waitNode: {of: a, state: Unknown}}]",
		"wait node no call":      fleetCalls + "actions: [{waitNode: {of: b, state: Ready}}]",
		"break nothing":          fleetCalls + "actions: [{breakConfig: {configMap: c, key: k, replace: x, with: x}}]",
		"break neither":          fleetCalls + "actions: [{breakConfig: {configMap: c, key: k, with: x}}]",
		"break both":             fleetCalls + "actions: [{breakConfig: {configMap: c, key: k, replace: x, match: y, with: z}}]",
		"break bad match":        fleetCalls + "actions: [{breakConfig: {configMap: c, key: k, match: '(', with: z}}]",
		"duplicate action":       fleetCalls + "actions: [{name: n, rollFleet: {}}, {name: n, uncordon: {}}]",
		"start after none":       "name: x\nrequires: [fleet]\ncalls: [{id: a, to: b, startAfter: n, expect: {status: 200}}]",
		"fleet unrequired":       "name: x\ncalls: [{id: a, to: b, expect: {status: 200}}]\nactions: [{rollFleet: {}}]",
		"other node of self":     "name: x\ncalls: [{id: a, to: b, expect: {status: 200, backend: {otherNodeThan: a}}}]",
		"other node target":      "name: x\ncalls: [{id: a, to: b, expect: {status: 200, target: {otherNodeThan: a}}}]",
		"kamailio reply to-tag":  "name: x\nraw: [{id: r, message: \"MESSAGE sip:a@b SIP/2.0\\nTo: <sip:a@b>;tag=x\\n\", expect: {status: 405, kamailioReply: true}}]",
		"mock source unrequired": "name: x\npeers: [{name: p, sources: [mock]}]\ncalls: [{id: a, to: b, expect: {status: 200}}]",
		"raw no expect":          "name: x\nraw: [{id: r, message: OPTIONS}]",
		"raw no message":         "name: x\nraw: [{id: r, expect: {status: 200}}]",
		"raw no id":              "name: x\nraw: [{message: OPTIONS, expect: {status: 200}}]",
		"raw duplicate":          "name: x\nraw: [{id: r, message: A, expect: {status: 200}}, {id: r, message: B, expect: {status: 200}}]",
		"raw bad transport":      "name: x\nraw: [{id: r, transport: sctp, message: A, expect: {status: 200}}]",
		"raw closed on udp":      "name: x\nraw: [{id: r, message: A, expect: {closed: true}}]",
		"raw none and code":      "name: x\nraw: [{id: r, message: A, expect: {noResponse: true, status: 200}}]",
		"netem unrequired": "name: x\ncalls: [{id: a, to: b, expect: {status: 200}}]\n" +
			"impairments: [{link: carrier-edge, direction: both, traffic: rtp, loss: 5%}]",
		"drop unrequired": "name: x\nrequires: [netem]\ncalls: [{id: a, to: b, expect: {status: 200}}]\n" +
			"impairments: [{link: carrier-edge, direction: to-edge, traffic: sip, drop: first INVITE}]",
		"sip unrequired":           "name: x\ncalls: [{id: a, to: b, expect: {status: 200, sip: [{out: INVITE, min: 2}]}}]",
		"media address name":       "name: x\ncalls: [{id: a, to: b, expect: {status: 200, mediaAddress: edge.example}}]",
		"media address pool":       "name: x\nrequires: [fleet]\ncalls: [{id: a, to: b, expect: {status: 200, mediaAddress: pool}}]",
		"media address unrequired": "name: x\ncalls: [{id: a, to: b, expect: {status: 200, mediaAddress: fleet}}]",
		"audio back no failover": "name: x\nrequires: [fleet]\ncalls: [{id: a, to: b, expect: {status: 200, tonesHeard: [1000], " +
			"audioBack: {afterFailoverMs: 5000}}}]\nactions: [{hangup: a}]",
		"audio back no dark": "name: x\nrequires: [fleet]\ncalls: [{id: a, to: b, expect: {status: 200, tonesHeard: [1000], " +
			"audioBack: {afterDarkMs: 5000}}}]\nactions: [{waitFailover: {of: a}}]",
		"audio back no tones": "name: x\nrequires: [fleet]\ncalls: [{id: a, to: b, expect: {status: 200, " +
			"audioBack: {afterFailoverMs: 5000}}}]\nactions: [{waitFailover: {of: a}}]",
		"audio back no bound": "name: x\nrequires: [fleet]\ncalls: [{id: a, to: b, expect: {status: 200, tonesHeard: [1000], " +
			"audioBack: {}}}]\nactions: [{waitFailover: {of: a}}]",
		"reorder alone": "name: x\nrequires: [netem]\ncalls: [{id: a, to: b, expect: {status: 200}}]\n" +
			"impairments: [{link: carrier-edge, direction: both, traffic: rtp, reorder: 5%}]",
	}
	for name, y := range cases {
		if _, err := Parse([]byte(y)); err == nil {
			t.Errorf("%s: expected an error", name)
		} else if strings.TrimSpace(err.Error()) == "" {
			t.Errorf("%s: empty error", name)
		}
	}
}

func TestBreakConfigApply(t *testing.T) {
	const profile = `<param name="sip-ip" value="x"/><param name="sip-port" value="5062"/><param name="sip-port" value="5070"/>`
	for name, c := range map[string]struct {
		b    BreakConfig
		want string // empty: an error
	}{
		"replace": {BreakConfig{Replace: `value="5062"`, With: `value="5061"`},
			`<param name="sip-ip" value="x"/><param name="sip-port" value="5061"/><param name="sip-port" value="5070"/>`},
		"replace missing": {BreakConfig{Replace: `value="5060"`, With: `value="5061"`}, ""},
		"match first only": {BreakConfig{Match: `<param name="sip-port" value="[0-9]+"/>`, With: `<param name="sip-port" value="5061"/>`},
			`<param name="sip-ip" value="x"/><param name="sip-port" value="5061"/><param name="sip-port" value="5070"/>`},
		"match groups": {BreakConfig{Match: `(name="sip-port" value=)"[0-9]+"`, With: `${1}"5061"`},
			`<param name="sip-ip" value="x"/><param name="sip-port" value="5061"/><param name="sip-port" value="5070"/>`},
		"match missing":   {BreakConfig{Match: `name="tls-port"`, With: "x"}, ""},
		"match unchanged": {BreakConfig{Match: `value="50[0-9]2"`, With: `value="5062"`}, ""},
	} {
		got, err := c.b.Apply(profile)
		switch {
		case c.want == "" && err == nil:
			t.Errorf("%s: got %s, want an error", name, got)
		case c.want != "" && err != nil:
			t.Errorf("%s: %v", name, err)
		case got != c.want:
			t.Errorf("%s: got\n%s\nwant\n%s", name, got, c.want)
		}
	}
}
