package calltrace

import (
	"encoding/json"
	"net/netip"
	"reflect"
	"testing"
)

const xleg = "xfer-leg-1"

var pbx = netip.MustParseAddrPort("203.0.113.9:5060")

// inDialog is a request in the dialog callID, with more headers (and a body after a blank line).
func inDialog(method, callID, cseq, fromTag, extra string) string {
	return method + " sip:x SIP/2.0\nFrom: <sip:a@b>;tag=" + fromTag + "\nTo: <sip:c@d>;tag=other\nCall-ID: " + callID +
		"\nCSeq: " + cseq + " " + method + extra
}

func notify(callID, cseq, status string) string {
	return inDialog("NOTIFY", callID, cseq, "caller",
		"\nEvent: refer\nContent-Type: message/sipfrag;version=2.0\n\nSIP/2.0 "+status)
}

// answered plays a call up to its answer by the backend: the caller's dialog a, and the backend's, leg.
func (b *bench) answered() {
	b.send(0, carrier, kam, invite(a, "1", ""), 1)
	b.send(2, kam, fsIn, invite(a, "1", "\nX-Edge-Peer: carrier-a"), 1, 2)
	b.send(10, fsOut, lk, invite(leg, "101", "\nX-CID: "+a), 2)
	b.send(500, lk, fsOut, reply("200 OK", leg, "101 INVITE"), 2)
	b.send(600, fsIn, kam, reply("200 OK", a, "1 INVITE"), 2, 1)
	b.send(602, kam, carrier, reply("200 OK", a, "1 INVITE"), 1)
}

// refer has the backend ask for a transfer, and FreeSWITCH take it.
func (b *bench) refer(to string) {
	b.send(1000, lk, fsOut, inDialog("REFER", leg, "1", "callee", "\nRefer-To: <"+to+">"), 2)
	b.send(1010, fsOut, lk, reply("202 Accepted", leg, "1 REFER"), 2)
}

func (b *bench) notify(ms int, status string) {
	b.send(ms, fsOut, lk, notify(leg, "102", "100 Trying"), 2)
	b.send(ms, fsOut, lk, notify(leg, "103", status), 2)
}

// hangs has the dialog callID end at ms.
func (b *bench) hangs(ms int, callID, fromTag string, from, to netip.AddrPort, capture uint32) {
	b.send(ms, from, to, bye(callID, "9", fromTag), capture)
	b.send(ms+10, to, from, reply("200 OK", callID, "9 BYE"), capture)
}

// place has FreeSWITCH place the transfer leg through Kamailio. A peer answers it status, unless peer is empty:
// then the edge does.
func (b *bench) place(peer, status, headers string) {
	inv := func(extra string) string { return invite(xleg, "1", "\nX-CID: "+a+headers+extra) }
	b.send(1020, fsOut, kam, inv("\nX-Edge-Transfer: edge"), 2, 1)
	if peer != "" {
		b.send(1022, kam, pbx, inv("\nRecord-Route: <sip:10.0.1.5;lr;ep="+peer+">"), 1)
		b.send(3000, pbx, kam, reply(status, xleg, "1 INVITE"), 1)
	}
	b.send(3002, kam, fsOut, reply(status, xleg, "1 INVITE"), 1, 2)
}

func TestRecordTransfers(t *testing.T) {
	const to = "sip:+15550177@edge?User-to-User=abc"
	const target = "+15550177"
	// passed plays the REFER FreeSWITCH sends on to the Peer, on the caller's dialog, and its answer.
	passed := func(b *bench, status string) {
		r := inDialog("REFER", a, "5", "callee", "\nRoute: <sip:10.0.1.5;lr;ep=carrier-a>\nRefer-To: <"+to+">")
		b.send(1020, fsIn, kam, r, 2, 1)
		b.send(1022, kam, carrier, r, 1)
		b.send(1030, carrier, kam, reply(status, a, "5 REFER"), 1)
		b.send(1032, kam, fsIn, reply(status, a, "5 REFER"), 1, 2)
	}
	for _, tc := range []struct {
		name   string
		play   func(b *bench)
		want   []Transfer
		end    int // when the call ends
		hangup string
	}{
		{"answered", func(b *bench) {
			b.refer(to)
			b.place("carrier-b", "200 OK", "")
			b.notify(3010, "200 OK")
			b.hangs(4000, leg, "callee", lk, fsOut, 2) // the backend's part is over, not the call
			b.hangs(60000, a, "caller", carrier, kam, 1)
		}, []Transfer{{Mode: "edge", Kind: "blind", Target: target, Peer: "carrier-b", Outcome: "completed",
			SIPStatus: 200, CallID: xleg}}, 60010, "caller"},
		{"busy, then the backend again", func(b *bench) {
			b.refer(to)
			b.place("carrier-b", "486 Busy Here\nReason: Q.850;cause=17", "")
			b.notify(3010, "486 Busy Here")
			b.hangs(9000, a, "callee", kam, carrier, 1)
		}, []Transfer{{Mode: "edge", Kind: "blind", Target: target, Peer: "carrier-b", Outcome: "busy",
			SIPStatus: 486, Q850Cause: 17, Fallback: true, CallID: xleg}}, 9010, "callee"},
		{"no rule", func(b *bench) {
			b.refer(to)
			b.place("", "403 No Route", "")
			b.notify(3010, "403 No Route")
			b.hangs(9000, a, "caller", carrier, kam, 1)
		}, []Transfer{{Mode: "edge", Kind: "blind", Target: target, Outcome: "unroutable", SIPStatus: 403,
			Fallback: true, CallID: xleg}}, 9010, "caller"},
		{"over the fleet's limit", func(b *bench) {
			b.refer(to)
			b.place("", "503 Outbound Limit", "")
			b.notify(3010, "503 Outbound Limit")
			b.hangs(9000, a, "caller", carrier, kam, 1)
		}, []Transfer{{Mode: "edge", Kind: "blind", Target: target, Outcome: "limited", SIPStatus: 503,
			Fallback: true, CallID: xleg}}, 9010, "caller"},
		{"a host that isn't the edge's", func(b *bench) {
			b.refer("sip:bob@elsewhere.example")
			b.notify(1100, "404 Not Found")
			b.hangs(9000, a, "caller", carrier, kam, 1)
		}, []Transfer{{Mode: "edge", Kind: "blind", Target: "bob", Outcome: "unroutable", SIPStatus: 404,
			Fallback: true}}, 9010, "caller"},
		{"the caller hangs up while it rings", func(b *bench) {
			b.refer(to)
			b.hangs(2000, a, "caller", carrier, kam, 1)
			b.place("carrier-b", "487 Request Terminated", "")
			b.notify(3010, "487 Request Terminated")
		}, []Transfer{{Mode: "edge", Kind: "blind", Target: target, Peer: "carrier-b", Outcome: "cancelled",
			SIPStatus: 487, CallID: xleg}}, 2010, "caller"},
		{"the backend doesn't wait", func(b *bench) {
			b.refer(to)
			b.hangs(1500, leg, "callee", lk, fsOut, 2)
			b.place("carrier-b", "486 Busy Here", "")
			b.hangs(9000, a, "callee", kam, carrier, 1)
		}, []Transfer{{Mode: "edge", Kind: "blind", Target: target, Peer: "carrier-b", Outcome: "busy",
			SIPStatus: 486, CallID: xleg}}, 9010, "callee"},
		{"passed", func(b *bench) {
			b.refer(to)
			passed(b, "202 Accepted")
			b.send(2000, carrier, kam, notify(a, "7", "200 OK"), 1)
			b.notify(2010, "200 OK")
			b.hangs(2500, a, "caller", carrier, kam, 1)
		}, []Transfer{{Mode: "pass", Kind: "blind", Target: target, Peer: "carrier-a", Outcome: "completed",
			SIPStatus: 200}}, 2510, "caller"},
		{"passed, then no NOTIFY", func(b *bench) {
			b.refer(to)
			passed(b, "202 Accepted")
			b.notify(6000, "408 Request Timeout")
			b.hangs(9000, a, "caller", carrier, kam, 1)
		}, []Transfer{{Mode: "pass", Kind: "blind", Target: target, Peer: "carrier-a", Outcome: "no_notify",
			SIPStatus: 408, Fallback: true}}, 9010, "caller"},
		{"passed and refused", func(b *bench) {
			b.refer(to)
			passed(b, "405 Method Not Allowed")
			b.notify(1100, "405 Method Not Allowed")
			b.hangs(9000, a, "caller", carrier, kam, 1)
		}, []Transfer{{Mode: "pass", Kind: "blind", Target: target, Peer: "carrier-a", Outcome: "rejected",
			SIPStatus: 405, Fallback: true}}, 9010, "caller"},
		{"a target the Peer has the edge place", func(b *bench) {
			b.refer(to)
			r := inDialog("REFER", a, "5", "callee", "\nRoute: <sip:10.0.1.5;lr;ep=carrier-a>\nRefer-To: <"+to+">")
			b.send(1012, fsIn, kam, r, 2, 1)
			b.send(1014, kam, fsIn, reply("403 Transfer At Edge", a, "5 REFER"), 1, 2)
			b.place("carrier-b", "200 OK", "")
			b.notify(3010, "200 OK")
			b.hangs(60000, a, "caller", carrier, kam, 1)
		}, []Transfer{{Mode: "edge", Kind: "blind", Target: target, Peer: "carrier-b", Outcome: "completed",
			SIPStatus: 200, CallID: xleg}}, 60010, "caller"},
		{"attended", func(b *bench) {
			b.refer("sip:+15550177@edge?Replaces=consult%3Bto-tag%3Dx%3Bfrom-tag%3Dy")
			b.notify(1100, "200 OK")
			b.hangs(1200, leg, "callee", lk, fsOut, 2)
			b.hangs(60000, a, "caller", carrier, kam, 1)
		}, []Transfer{{Mode: "edge", Kind: "attended", Target: target, Outcome: "completed", SIPStatus: 200}},
			60010, "caller"},
		{"from the Peer", func(b *bench) {
			r := func(h string) string {
				return inDialog("REFER", a, "5", "caller", "\nRefer-To: <sip:+15550177@edge>"+h)
			}
			b.send(1000, carrier, kam, r(""), 1)
			b.send(1002, kam, fsIn, r("\nX-Edge-Transfer: peer\nX-Edge-Peer: carrier-a"), 1, 2)
			inv := invite(xleg, "1", "\nX-CID: "+a+"\nX-Edge-Transfer: peer\nX-Edge-Peer: carrier-a")
			b.send(1020, fsOut, kam, inv, 2, 1)
			b.send(1022, kam, fs0In, inv, 1)
			b.send(3000, fs0In, kam, reply("200 OK", xleg, "1 INVITE"), 1)
			b.send(3002, kam, fsOut, reply("200 OK", xleg, "1 INVITE"), 1, 2)
			b.send(3010, fsIn, carrier, notify(a, "8", "200 OK"), 2)
			b.hangs(3500, a, "caller", carrier, kam, 1)   // the Peer's part is over
			b.hangs(60000, xleg, "callee", kam, fsOut, 1) // the target hangs up
		}, []Transfer{{Mode: "peer", Kind: "blind", Target: target, Peer: "carrier-a", Outcome: "completed",
			SIPStatus: 200, CallID: xleg}}, 60010, "callee"},
		{"replaced by the Peer", func(b *bench) {
			inv := func(h string) string {
				return "INVITE sip:edge SIP/2.0\nFrom: <sip:+15550188@carrier>;tag=third\nTo: <sip:+15550100@edge>\nCall-ID: " +
					xleg + "\nCSeq: 1 INVITE\nReplaces: " + a + ";to-tag=callee;from-tag=caller" + h
			}
			b.send(1000, carrier, kam, inv(""), 1)
			b.send(1002, kam, fsIn, inv("\nX-Edge-Peer: carrier-a"), 1, 2)
			b.send(1010, fsIn, kam, reply("200 OK", xleg, "1 INVITE"), 2, 1)
			b.send(1012, kam, carrier, reply("200 OK", xleg, "1 INVITE"), 1)
			b.hangs(1100, a, "callee", kam, carrier, 1)
			b.hangs(60000, xleg, "third", carrier, kam, 1)
		}, []Transfer{{Mode: "replaces", Kind: "attended", Target: "+15550188", Peer: "carrier-a",
			Outcome: "completed", SIPStatus: 200, CallID: xleg}}, 60010, "caller"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, recs := recordBench(t)
			b.answered()
			tc.play(b)
			b.sweep(300000)
			r := one(t, *recs)
			if !reflect.DeepEqual(r.Transfers, tc.want) {
				t.Errorf("transfers\n%+v\nwant\n%+v", r.Transfers, tc.want)
			}
			if !r.End.Equal(b.at(tc.end)) || r.Hangup != tc.hangup || r.Outcome != "answered" || r.SIPStatus != 200 ||
				r.Peer != "carrier-a" || r.Caller != "+15550199" {
				t.Errorf("record: %+v", r)
			}
			checkTransferSchema(t, r)
		})
	}
}

// A transfer leg's INVITE can reach the tracer before the REFER that asked for it: the copies come from two
// components. The signs are read in time order, so nothing changes.
func TestRecordTransferOutOfOrder(t *testing.T) {
	b, recs := recordBench(t)
	b.answered()
	b.place("carrier-b", "200 OK", "")
	b.refer("sip:+15550177@edge")
	b.notify(3010, "200 OK")
	b.hangs(60000, a, "caller", carrier, kam, 1)
	b.sweep(300000)
	if x := one(t, *recs).Transfers; len(x) != 1 || x[0].Outcome != "completed" || x[0].CallID != xleg {
		t.Errorf("transfers: %+v", x)
	}
}

func checkTransferSchema(t *testing.T, r Record) {
	t.Helper()
	item := loadSchema(t)["properties"].(map[string]any)["transfers"].(map[string]any)["items"].(map[string]any)
	props := item["properties"].(map[string]any)
	for _, x := range r.Transfers {
		raw, _ := json.Marshal(x)
		var got map[string]any
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		for k, v := range got {
			p, ok := props[k].(map[string]any)
			if !ok {
				t.Errorf("field %s is not in docs/cdr.schema.json", k)
				continue
			}
			if e, ok := p["enum"].([]any); ok {
				found := false
				for _, want := range e {
					found = found || want == v
				}
				if !found {
					t.Errorf("%s %v is not in the schema's enum", k, v)
				}
			}
		}
		for _, k := range item["required"].([]any) {
			if _, ok := got[k.(string)]; !ok {
				t.Errorf("required field %s missing", k)
			}
		}
	}
}
