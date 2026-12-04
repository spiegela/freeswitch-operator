package calltrace

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// recordBench is a bench whose tracker hands its records over.
func recordBench(t *testing.T) (*bench, *[]Record) {
	var recs []Record
	b := newBenchWith(t, Config{
		ConversationHeader: "X-Conversation-ID",
		Clusters:           map[uint32]Cluster{1: {KindKamailio, "proxy"}, 2: {KindFreeswitch, "edge"}},
		OnRecord:           func(r Record) { recs = append(recs, r) },
	})
	return b, &recs
}

func one(t *testing.T, recs []Record) Record {
	t.Helper()
	if len(recs) != 1 {
		t.Fatalf("%d records, want 1", len(recs))
	}
	return recs[0]
}

func ptr(n int64) *int64 { return &n }

func eq(a, b *int64) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }

// The call through Kamailio (failing over once), FreeSWITCH and LiveKit gives one record with all of it.
func TestRecordAnsweredCall(t *testing.T) {
	b, recs := recordBench(t)
	playCall(t, b)
	r := one(t, *recs)
	trace := TraceIDFor(a)
	if r.Version != CDRVersion || r.TraceID != hex.EncodeToString(trace[:]) ||
		strings.Join(r.CallIDs, ",") != a+","+leg || r.ConversationID != "conv-1" ||
		r.Caller != "+15550199" || r.Callee != "+15550100" || r.Peer != "carrier-a" || r.Source != carrier.String() ||
		r.KamailioCluster != "proxy" || r.FreeswitchCluster != "edge" || r.Node != fsIn.String() ||
		r.Failovers != 1 || r.Outcome != "answered" || r.Hangup != "caller" || r.SIPStatus != 200 ||
		r.Q850Cause != 16 || r.Room != "call-room" || !r.Complete || r.Closed != "ended" {
		t.Errorf("record: %+v", r)
	}
	if !r.Start.Equal(b.at(0)) || r.Answer == nil || !r.Answer.Equal(b.at(6008)) || !r.End.Equal(b.at(60004)) ||
		!eq(r.SetupMs, ptr(6008)) || !eq(r.TalkMs, ptr(53996)) || !eq(r.AgentJoinMs, ptr(5500)) {
		t.Errorf("record times: %+v", r)
	}
	if len(r.Legs) != 2 || r.Legs[0] != (Leg{a, 200}) || r.Legs[1] != (Leg{leg, 200}) {
		t.Errorf("legs: %+v", r.Legs)
	}
}

func cancelMsg(callID, cseq string) string {
	return "CANCEL sip:+15550100@edge SIP/2.0\nCall-ID: " + callID + "\nCSeq: " + cseq +
		" CANCEL\nFrom: <sip:+15550199@carrier>;tag=caller\nTo: <sip:+15550100@edge>"
}

// One hop seen (the caller's, as sipbench's sidecar sees it): each way a call ends gives its outcome.
func TestRecordOutcomes(t *testing.T) {
	refused := func(code string) func(b *bench) {
		return func(b *bench) {
			b.send(0, carrier, kam, invite(a, "1", ""), 1)
			b.send(500, kam, carrier, reply("180 Ringing", a, "1 INVITE"), 1)
			b.send(3000, kam, carrier, reply(code, a, "1 INVITE")+"\nReason: Q.850;cause=17", 1)
			b.send(3010, carrier, kam, ack(a, "1"), 1)
		}
	}
	answered := func(by string) func(b *bench) {
		return func(b *bench) {
			b.send(0, carrier, kam, invite(a, "1", ""), 1)
			b.send(1000, kam, carrier, reply("200 OK", a, "1 INVITE"), 1)
			b.send(1010, carrier, kam, ack(a, "1"), 1)
			if by == "caller" {
				b.send(5000, carrier, kam, bye(a, "2", "caller"), 1)
				b.send(5010, kam, carrier, reply("200 OK", a, "2 BYE"), 1)
			} else {
				b.send(5000, kam, carrier, bye(a, "1", "callee"), 1)
				b.send(5010, carrier, kam, reply("200 OK", a, "1 BYE"), 1)
			}
		}
	}
	for _, tc := range []struct {
		name, outcome, hangup string
		status                int
		setup, talk           *int64
		complete              bool
		play                  func(b *bench)
	}{
		{"caller hangs up", "answered", "caller", 200, ptr(1000), ptr(4010), true, answered("caller")},
		{"callee hangs up", "answered", "callee", 200, ptr(1000), ptr(4010), true, answered("callee")},
		{"busy", "busy", "", 486, ptr(3000), nil, true, refused("486 Busy Here")},
		{"no answer", "no_answer", "", 480, ptr(3000), nil, true, refused("480 Temporarily Unavailable")},
		{"refused", "refused", "", 403, ptr(3000), nil, true, refused("403 Forbidden")},
		{"failed", "failed", "", 503, ptr(3000), nil, true, refused("503 Service Unavailable")},
		{"cancelled", "cancelled", "caller", 487, ptr(2020), nil, true, func(b *bench) {
			b.send(0, carrier, kam, invite(a, "1", ""), 1)
			b.send(500, kam, carrier, reply("180 Ringing", a, "1 INVITE"), 1)
			b.send(2000, carrier, kam, cancelMsg(a, "1"), 1)
			b.send(2010, kam, carrier, reply("200 OK", a, "1 CANCEL"), 1)
			b.send(2020, kam, carrier, reply("487 Request Terminated", a, "1 INVITE"), 1)
		}},
		{"challenged", "answered", "caller", 200, ptr(1000), ptr(59010), true, func(b *bench) {
			b.challenged("407 Proxy Authentication Required")
			b.send(1000, kam, carrier, reply("200 OK", a, "2 INVITE"), 1)
			b.send(1010, carrier, kam, ack(a, "2"), 1)
			b.send(60000, carrier, kam, bye(a, "3", "caller"), 1)
			b.send(60010, kam, carrier, reply("200 OK", a, "3 BYE"), 1)
		}},
		{"never answered", "no_answer", "", 0, nil, nil, false, func(b *bench) {
			b.send(0, carrier, kam, invite(a, "1", ""), 1)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, recs := recordBench(t)
			tc.play(b)
			b.sweep(300000)
			r := one(t, *recs)
			if r.Outcome != tc.outcome || r.Hangup != tc.hangup || r.SIPStatus != tc.status ||
				!eq(r.SetupMs, tc.setup) || !eq(r.TalkMs, tc.talk) || r.Complete != tc.complete ||
				len(r.Legs) != 1 || r.Legs[0].SIPStatus != tc.status || r.Failovers != 0 || r.Node != "" ||
				r.Peer != "" || r.FreeswitchCluster != "" || r.KamailioCluster != "proxy" {
				t.Errorf("record: %+v", r)
			}
			if tc.name == "busy" && r.Q850Cause != 17 {
				t.Errorf("Q.850 cause %d, want 17", r.Q850Cause)
			}
		})
	}
}

// A refusal by the B2BUA's leg shows on that leg while the caller got the edge's fallback.
func TestRecordLegStatus(t *testing.T) {
	b, recs := recordBench(t)
	b.send(0, carrier, kam, invite(a, "1", ""), 1)
	b.send(2, kam, fsIn, invite(a, "1", ""), 1, 2)
	b.send(10, fsOut, lk, invite(leg, "101", "\nX-CID: "+a), 2)
	b.send(20, lk, fsOut, reply("407 Proxy Authentication Required", leg, "101 INVITE"), 2)
	b.send(30, fsOut, lk, invite(leg, "102", "\nX-CID: "+a), 2)
	b.send(500, lk, fsOut, reply("486 Busy Here", leg, "102 INVITE"), 2)
	b.send(600, fsIn, kam, reply("200 OK", a, "1 INVITE"), 2, 1)
	b.send(602, kam, carrier, reply("200 OK", a, "1 INVITE"), 1)
	b.send(610, carrier, kam, ack(a, "1"), 1)
	b.send(5000, fsIn, kam, bye(a, "1", "callee"), 2, 1)
	b.send(5002, kam, carrier, bye(a, "1", "callee"), 1)
	b.send(5010, carrier, kam, reply("200 OK", a, "1 BYE"), 1)
	b.sweep(300000)
	r := one(t, *recs)
	if len(r.Legs) != 2 || r.Legs[0] != (Leg{a, 200}) || r.Legs[1] != (Leg{leg, 486}) || r.Hangup != "callee" ||
		r.Node != fsIn.String() || r.Failovers != 0 || r.FreeswitchCluster != "edge" {
		t.Errorf("record: %+v", r)
	}
}

func TestRecordJSONMatchesSchema(t *testing.T) {
	b, recs := recordBench(t)
	playCall(t, b)
	raw, err := json.Marshal(one(t, *recs))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	schema := loadSchema(t)
	props := schema["properties"].(map[string]any)
	for k := range got {
		if _, ok := props[k]; !ok {
			t.Errorf("field %s is not in docs/cdr.schema.json", k)
		}
	}
	for _, k := range schema["required"].([]any) {
		if _, ok := got[k.(string)]; !ok {
			t.Errorf("required field %s missing", k)
		}
	}
	for k := range props {
		if _, ok := got[k]; !ok {
			t.Errorf("schema field %s: the answered call's record doesn't have it", k)
		}
	}
	if v := props["version"].(map[string]any)["const"]; v != float64(CDRVersion) {
		t.Errorf("schema version %v, want %d", v, CDRVersion)
	}
}

func TestE164(t *testing.T) {
	for in, want := range map[string]string{
		"+15550199": "+15550199", "0044 20 7946 0958": "+442079460958", "+1 (555) 010-0199": "+15550100199",
		"5550199": "5550199", "07700900123": "07700900123", "alice": "alice", "+0123456789": "+0123456789",
		"+12": "+12", "": "",
	} {
		if got := e164(in); got != want {
			t.Errorf("e164(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestQ850Cause(t *testing.T) {
	for in, want := range map[string]int{
		`Q.850;cause=16;text="NORMAL_CLEARING"`: 16, `SIP;cause=200;text="x", Q.850 ;cause=31`: 31,
		`SIP;cause=486`: 0, ``: 0, `Q.850;cause=x`: 0,
	} {
		if got := q850Cause(in); got != want {
			t.Errorf("q850Cause(%q) = %d, want %d", in, got, want)
		}
	}
}

func loadSchema(t *testing.T) map[string]any {
	t.Helper()
	raw, err := os.ReadFile("../../docs/cdr.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var s map[string]any
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	return s
}
