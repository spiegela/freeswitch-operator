//go:build spike

// THROWAWAY (#52 spike): checks, against FreeSWITCH 1.11.4 (freeswitch:dev), what docs/transfers.md took from
// reading its source. Run by hack/spike-52/run.sh inside the spike's network; prints PASS/FAIL lines with evidence.
package main

import (
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"
)

var (
	fs1, fs2, me string
	pass, fail   int
	verbose      = os.Getenv("SPIKE_VERBOSE") != ""
	t0           = time.Now()
)

func logf(f string, a ...any) {
	if verbose {
		fmt.Printf("      %6.2fs "+f+"\n", append([]any{time.Since(t0).Seconds()}, a...)...)
	}
}

func check(name string, ok bool, evidence string, a ...any) {
	if ok {
		pass++
		fmt.Println("PASS  " + name)
	} else {
		fail++
		fmt.Println("FAIL  " + name)
	}
	if evidence != "" {
		fmt.Printf("      "+evidence+"\n", a...)
	}
}

func wait(ch chan *msg, d time.Duration) *msg {
	select {
	case m := <-ch:
		return m
	case <-time.After(d):
		return nil
	}
}

func drain(ch chan *msg) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

// flows: how many packets with payload b dialog d received over the next window.
func flows(d *dialog, b byte, window time.Duration) int {
	c := d.count(b)
	time.Sleep(window)
	return d.count(b) - c
}

func sipfrag(m *msg) string {
	if m == nil {
		return "(none)"
	}
	return strings.TrimSpace(strings.Split(m.body, "\r\n")[0])
}

const (
	callerB, backendB, targetB, target2B = 0x22, 0x44, 0x33, 0x55
)

var caller, backend, target *ua

// setup: the caller calls fs1's trunks profile; the backend answers. Returns both dialogs, with RTP running.
func setup(fs, ctx string, confirm bool, extra string) (*dialog, *dialog) {
	drain(backend.invites)
	cd, r := caller.invite("sip:agent@"+fs+":5060", fmt.Sprintf("X-Spike-Context: %s\r\nX-Spike-Confirm: %t\r\n%s", ctx, confirm, extra))
	if cd == nil {
		fmt.Printf("      setup failed: %v\n", r)
		os.Exit(2)
	}
	bi := wait(backend.invites, 3*time.Second)
	bd := backend.dialogFor(bi)
	cd.sendRTP(callerB)
	bd.sendRTP(backendB)
	time.Sleep(500 * time.Millisecond)
	return cd, bd
}

func refer(bd *dialog, referTo string) (*msg, time.Time) {
	at := time.Now()
	r := bd.request("REFER", fmt.Sprintf("Refer-To: <%s>\r\nReferred-By: <sip:backend@%s:5070>\r\n"+
		"X-Conversation-Id: from-the-refer\r\nUser-to-User: 0a0b0c;encoding=hex\r\n", referTo, me), "", true)
	return r, at
}

func end(ds ...*dialog) {
	for _, d := range ds {
		if d != nil && !d.ended {
			d.bye()
		}
	}
	time.Sleep(700 * time.Millisecond)
}

func main() {
	fs1, fs2, me = os.Args[1], os.Args[2], os.Args[3]
	caller = newUA("caller", me, 5062, logf)
	backend = newUA("backend", me, 5070, logf)
	target = newUA("target", me, 5090, logf)

	// The edge's own transfers context (sipbench's, as edge-transfers.xml) as well as the spike's.
	for _, ctx := range strings.Fields(envOr("SPIKE_EDGE_CONTEXTS", "spike-edge transfers")) {
		edge(ctx)
	}
	deflect()
	waitLoop()
	transfereeGone()
	passedBack()
	attended()
	attendedGone()
	replacesFromPeer()
	farEnd()

	fmt.Printf("\n%d passed, %d failed\n", pass, fail)
	if fail > 0 {
		os.Exit(1)
	}
}

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

// 1. Bridged at the edge, with and without confirm_blind_transfer; the REFER's headers on the target's INVITE.
// ctx is the context the caller is transferred into: the spike's, or the edge's own (which sets its own phrase).
func edge(ctx string) {
	fmt.Println("\n== 1. confirm_blind_transfer: the backend's NOTIFY waits for the outcome; fallback re-bridges (" + ctx + ")")
	spike := ctx == "spike-edge"
	if spike {
		edgeControl()
	}

	// Answered, with confirm.
	target.onInvite = func(*msg) (int, time.Duration) { return 200, 2 * time.Second }
	cd, bd := setup(fs1, ctx, true, "")
	drain(target.invites)
	r, at := refer(bd, "sip:target@"+fs1)
	n := wait(bd.notifies, 6*time.Second)
	for n != nil && strings.Contains(n.body, " 100 ") {
		n = wait(bd.notifies, 6*time.Second)
	}
	ti := wait(target.invites, time.Second)
	check("confirm: NOTIFY 200 only once the target answers", r != nil && r.status() == 202 && n != nil &&
		strings.Contains(n.body, " 200") && n.at.Sub(at) >= 1900*time.Millisecond,
		"REFER %v; NOTIFY %q %.2fs after the REFER (the target answers after 2 s)", status(r), sipfrag(n), since(n, at))
	if td := target.dialogFor(ti); td != nil {
		td.sendRTP(targetB)
		got := flows(cd, targetB, time.Second)
		bye := wait(bd.byes, 2*time.Second)
		check("confirm, answered: caller and target talk; the backend's leg", got > 20,
			"caller got %d target packets in 1 s; the backend %s", got, byeOrNot(bye, "got a BYE", "got no BYE (it hangs up itself after NOTIFY 200)"))
		end(td)
	}
	end(bd, cd)

	// Busy, then no answer, with confirm: fallback.
	for _, c := range []struct {
		name  string
		code  int
		delay time.Duration
		want  string
	}{{"busy (486)", 486, 300 * time.Millisecond, " 486"}, {"declined (603)", 603, 300 * time.Millisecond, " 603"},
		{"no answer (call_timeout 4 s)", 200, 8 * time.Second, " 480"}} {
		target.onInvite = func(*msg) (int, time.Duration) { return c.code, c.delay }
		cd, bd = setup(fs1, ctx, true, "")
		r, at = refer(bd, "sip:target@"+fs1)
		n = wait(bd.notifies, 8*time.Second)
		for n != nil && strings.Contains(n.body, " 100 ") {
			n = wait(bd.notifies, 8*time.Second)
		}
		back := flows(cd, backendB, 1500*time.Millisecond)
		backB := flows(bd, callerB, time.Second)
		cbye, bbye := wait(cd.byes, 10*time.Millisecond), wait(bd.byes, 10*time.Millisecond)
		check("confirm, "+c.name+": the backend gets the status, and caller and backend talk again",
			n != nil && (sipfrag(n) == "SIP/2.0"+c.want+" Spike Phrase" || !spike && strings.HasPrefix(sipfrag(n), "SIP/2.0"+c.want+" ")) && back > 30 && backB > 20 && cbye == nil && bbye == nil,
			"NOTIFY %q %.2fs after the REFER; caller got %d backend packets in 1.5 s, backend got %d caller packets in 1 s; BYEs: caller %v, backend %v",
			sipfrag(n), since(n, at), back, backB, cbye != nil, bbye != nil)
		// The backend says its goodbye and hangs up: the caller must not be left on a parked, silent leg.
		bd.bye()
		cbye = wait(cd.byes, 3*time.Second)
		check("confirm, "+c.name+", then the backend hangs up: the caller gets a BYE", cbye != nil, "")
		end(cd)
	}
	target.onInvite = func(*msg) (int, time.Duration) { return 200, 0 }
}

// The control: FreeSWITCH as it is today, without confirm_blind_transfer; and the REFER's headers on the target.
func edgeControl() {
	target.onInvite = func(*msg) (int, time.Duration) { return 200, 2 * time.Second }
	cd, bd := setup(fs1, "spike-edge", false, "X-Conversation-Id: from-the-invite\r\nX-Other: from-the-invite\r\n")
	drain(target.invites)
	r, at := refer(bd, "sip:target@"+fs1)
	n := wait(bd.notifies, 5*time.Second)
	for n != nil && strings.Contains(n.body, " 100 ") {
		n = wait(bd.notifies, 5*time.Second)
	}
	ti := wait(target.invites, 5*time.Second)
	check("without confirm: 202, then NOTIFY 200 before the target answers", r != nil && r.status() == 202 && n != nil &&
		strings.Contains(n.body, " 200") && n.at.Sub(at) < 1500*time.Millisecond,
		"REFER %v; NOTIFY %q %.2fs after the REFER (the target answers after 2 s)", status(r), sipfrag(n), since(n, at))
	if ti != nil {
		check("the REFER's X- and User-to-User headers reach the target, over the INVITE's (decision 1's patch)",
			ti.get("X-Conversation-Id") == "from-the-refer" && ti.get("User-to-User") == "0a0b0c;encoding=hex" &&
				ti.get("X-Other") == "from-the-invite",
			"target's INVITE: X-Conversation-Id=%q User-to-User=%q X-Other=%q", ti.get("X-Conversation-Id"),
			ti.get("User-to-User"), ti.get("X-Other"))
	}
	time.Sleep(2500 * time.Millisecond)
	td := target.dialogFor(ti)
	if td != nil {
		td.sendRTP(targetB)
		check("without confirm: caller and target talk", flows(cd, targetB, time.Second) > 20, "")
		end(td)
	}
	end(cd)

}

// 2. deflect as FreeSWITCH ships it: waits up to 10 s for a final NOTIFY, then hangs our leg up.
func deflect() {
	fmt.Println("\n== 2. deflect, as shipped")
	for _, c := range []struct {
		name   string
		notify int
	}{{"peer NOTIFY 486 after 1 s", 486}, {"no NOTIFY", 0}} {
		caller.onRefer = func(*msg) (int, int, time.Duration) { return 202, c.notify, time.Second }
		cd, bd := setup(fs1, "spike-deflect", true, "")
		_, at := refer(bd, "sip:elsewhere@"+fs1)
		bye := wait(cd.byes, 14*time.Second)
		n := wait(bd.notifies, 500*time.Millisecond)
		for n != nil && strings.Contains(n.body, " 100 ") {
			n = wait(bd.notifies, 500*time.Millisecond)
		}
		check("deflect, "+c.name+": FreeSWITCH hangs up the peer's leg", bye != nil,
			"BYE to the peer %.2fs after the REFER; the backend's NOTIFY %q", since(bye, at), sipfrag(n))
		end(bd, cd)
	}
	caller.onRefer = func(*msg) (int, int, time.Duration) { return 202, 200, 0 }
}

// 3. The wait loop: deflect with sip_refer_continue_after_reply, reading sip_refer_target_status_code.
func waitLoop() {
	fmt.Println("\n== 3. the NOTIFY wait loop (sip_refer_continue_after_reply, sched_transfer as the timeout)")
	for _, c := range []struct {
		name         string
		code, notify int
		want         string
	}{{"peer NOTIFY 486 after 1 s", 202, 486, " 486"}, {"no NOTIFY (timeout 4 s)", 202, 0, " 408"},
		{"peer refuses the REFER (403)", 403, 0, " 403"}, {"peer NOTIFY 200 after 1 s", 202, 200, " 200"}} {
		caller.onRefer = func(*msg) (int, int, time.Duration) { return c.code, c.notify, time.Second }
		cd, bd := setup(fs1, "spike-wait", true, "")
		drain(cd.invites)
		_, at := refer(bd, "sip:elsewhere@"+fs1)
		n := wait(bd.notifies, 7*time.Second)
		for n != nil && strings.Contains(n.body, " 100 ") {
			n = wait(bd.notifies, 7*time.Second)
		}
		if c.notify == 200 {
			bbye := wait(bd.byes, time.Second)
			cbye := wait(cd.byes, 2*time.Second)
			check("wait loop, "+c.name+": the backend gets NOTIFY 200; the peer then ends our leg itself",
				n != nil && strings.Contains(n.body, c.want) && cbye == nil,
				"NOTIFY %q %.2fs after the REFER; BYE from FreeSWITCH: to the backend %v, to the peer %v",
				sipfrag(n), since(n, at), bbye != nil, cbye != nil)
			end(cd, bd)
			continue
		}
		back := flows(cd, backendB, 1500*time.Millisecond)
		backB := flows(bd, callerB, time.Second)
		later := flows(cd, backendB, 3*time.Second) // past the scheduled transfer: still bridged?
		cbye, bbye := wait(cd.byes, 10*time.Millisecond), wait(bd.byes, 10*time.Millisecond)
		check("wait loop, "+c.name+": the backend gets the status, and caller and backend talk again",
			n != nil && strings.Contains(n.body, c.want) && back > 30 && backB > 20 && later > 100 && cbye == nil && bbye == nil,
			"NOTIFY %q %.2fs after the REFER; caller got %d backend packets in 1.5 s and %d over the next 3 s, backend got %d; BYEs: peer %v, backend %v",
			sipfrag(n), since(n, at), back, later, backB, cbye != nil, bbye != nil)
		end(bd, cd)
	}
	caller.onRefer = func(*msg) (int, int, time.Duration) { return 202, 200, 0 }
}

// gone checks the backend's final NOTIFY holds want and its leg then gets a BYE.
func gone(name string, bd *dialog, at time.Time, want string) {
	n := final(bd, 5*time.Second)
	bye := wait(bd.byes, 2*time.Second)
	check(name, n != nil && strings.Contains(n.body, want) && bye != nil,
		"NOTIFY %q %.2fs after the REFER; the backend's leg %s", sipfrag(n), since(n, at), byeOrNot(bye, "got a BYE", "got no BYE"))
	end(bd)
}

// 3b. The transferee ends before its dialplan could confirm (patch 0002): the backend still hears, and its leg ends.
func transfereeGone() {
	fmt.Println("\n== 3b. the transferee ends before the transfer is confirmed")
	target.onInvite = func(*msg) (int, time.Duration) { return 200, 8 * time.Second }
	cd, bd := setup(fs1, "transfers", true, "")
	_, at := refer(bd, "sip:target@"+fs1)
	time.Sleep(time.Second)
	cd.bye()
	gone("the caller hangs up while the target rings: the backend gets NOTIFY 487", bd, at, " 487")
	target.onInvite = func(*msg) (int, time.Duration) { return 200, 0 }

	caller.onRefer = func(*msg) (int, int, time.Duration) { return 202, 200, time.Second }
	caller.byeAfterNotify = true
	_, bd = setup(fs1, "transfers", true, "X-Edge-Refer: pass\r\n")
	_, at = refer(bd, "sip:elsewhere@"+fs1)
	gone("the peer's NOTIFY 200 and BYE come together: the backend gets NOTIFY 200", bd, at, " 200")
	caller.byeAfterNotify = false
	caller.onRefer = func(*msg) (int, int, time.Duration) { return 202, 200, 0 }
}

// 3c. Kamailio refuses a passed REFER to a number the Peer's referAtEdge lists: the edge places it (patch 0002).
func passedBack() {
	fmt.Println("\n== 3c. a passed REFER refused 403 Transfer At Edge is placed at the edge")
	caller.onRefer = func(*msg) (int, int, time.Duration) { return 403, 0, 0 }
	caller.referPhrase = "Transfer At Edge"
	cd, bd := setup(fs1, "transfers", true, "X-Edge-Refer: pass\r\n")
	drain(target.invites)
	_, at := refer(bd, "sip:target@"+fs1)
	n := final(bd, 5*time.Second)
	td := target.dialogFor(wait(target.invites, time.Second))
	got := 0
	if td != nil {
		td.sendRTP(targetB)
		got = flows(cd, targetB, time.Second)
	}
	check("refused with Transfer At Edge: the target is called, and caller and target talk",
		n != nil && strings.Contains(n.body, " 200") && got > 20,
		"NOTIFY %q %.2fs after the REFER; caller got %d target packets in 1 s", sipfrag(n), since(n, at), got)
	end(td, bd, cd)
	caller.referPhrase = ""
	caller.onRefer = func(*msg) (int, int, time.Duration) { return 202, 200, 0 }
}

// 4. Attended transfers: Replaces for a consultation call on the same node, and on another node.
func attended() {
	fmt.Println("\n== 4. attended transfers (Refer-To with Replaces)")
	for _, c := range []struct{ name, consultFS string }{{"same node", fs1}, {"across nodes (nightmare transfer)", fs2}} {
		target.onInvite = func(*msg) (int, time.Duration) { return 200, 0 }
		cd, bd := setup(fs1, "spike-edge", true, "")
		drain(target.invites)
		kd, r := backend.invite("sip:target@"+c.consultFS+":5080", "")
		if kd == nil {
			check("attended, "+c.name+": consultation call", false, "consultation call: %v", status(r))
			end(bd, cd)
			continue
		}
		kd.sendRTP(target2B)
		ti := wait(target.invites, 2*time.Second)
		td := target.dialogFor(ti)
		td.sendRTP(targetB)
		time.Sleep(500 * time.Millisecond)
		replaces := url.QueryEscape(fmt.Sprintf("%s;to-tag=%s;from-tag=%s", kd.callID, kd.remoteTag, kd.localTag))
		rr, at := refer(bd, fmt.Sprintf("sip:target@%s:5080?Replaces=%s", c.consultFS, replaces))
		n := wait(bd.notifies, 6*time.Second)
		for n != nil && strings.Contains(n.body, " 100 ") {
			n = wait(bd.notifies, 6*time.Second)
		}
		time.Sleep(time.Second)
		got := flows(cd, targetB, 1500*time.Millisecond)
		gotT := flows(td, callerB, time.Second)
		kbye := wait(kd.byes, 2*time.Second)
		check("attended, "+c.name+": the caller ends up with the target; the consultation leg ends",
			got > 30 && gotT > 20 && kbye != nil,
			"REFER %v; NOTIFY %q %.2fs after; caller got %d target packets in 1.5 s, target got %d caller packets in 1 s; consultation leg BYE %v; target re-INVITEs %d",
			status(rr), sipfrag(n), since(n, at), got, gotT, kbye != nil, len(td.invites))
		end(td, kd, bd, cd)
	}
}

// 5. An attended REFER whose Replaces names no call: the backend hears of it and keeps its call.
func attendedGone() {
	fmt.Println("\n== 5. attended, the consultation call gone")
	for _, c := range []struct{ name, fs string }{{"same node", fs1}, {"across nodes", fs2}} {
		cd, bd := setup(fs1, "transfers", true, "")
		rr, at := refer(bd, fmt.Sprintf("sip:target@%s:5080?Replaces=%s", c.fs, url.QueryEscape("gone-"+rnd()+";to-tag=a;from-tag=b")))
		n := final(bd, 8*time.Second)
		time.Sleep(500 * time.Millisecond)
		back, backB := flows(cd, backendB, 1500*time.Millisecond), flows(bd, callerB, time.Second)
		check("attended, "+c.name+", the Replaces matches nothing: the backend gets a failure and keeps its call",
			n != nil && !strings.Contains(n.body, " 200") && back > 30 && backB > 20,
			"REFER %v; NOTIFY %q %.2fs after; caller got %d backend packets in 1.5 s, backend got %d; BYEs: caller %d, backend %d",
			status(rr), sipfrag(n), since(n, at), back, backB, len(cd.byes), len(bd.byes))
		end(bd, cd)
	}
}

// final waits for a NOTIFY with a final status on d.
func final(d *dialog, t time.Duration) *msg {
	n := wait(d.notifies, t)
	for n != nil && strings.Contains(n.body, " 100 ") {
		n = wait(d.notifies, t)
	}
	return n
}

// 6. An INVITE with Replaces from the peer's side takes the caller's place with the backend.
func replacesFromPeer() {
	fmt.Println("\n== 6. an INVITE with Replaces from a peer")
	cd, bd := setup(fs1, "transfers", true, "")
	nd, r := target.invite("sip:agent@"+fs1+":5060", fmt.Sprintf("Replaces: %s;to-tag=%s;from-tag=%s\r\n", cd.callID, cd.remoteTag, cd.localTag))
	if nd == nil {
		check("an INVITE with Replaces takes the old leg's place", false, "INVITE: %v", status(r))
	} else {
		nd.sendRTP(targetB)
		time.Sleep(500 * time.Millisecond)
		got, gotB := flows(nd, backendB, 1500*time.Millisecond), flows(bd, targetB, time.Second)
		bye := wait(cd.byes, 2*time.Second)
		check("an INVITE with Replaces takes the old leg's place", got > 30 && gotB > 20 && bye != nil,
			"INVITE %v; the new leg got %d backend packets in 1.5 s, the backend got %d of its; the old leg's BYE %v; backend re-INVITEs %d, new backend INVITEs %d",
			status(r), got, gotB, bye != nil, len(bd.invites), len(backend.invites))
	}
	end(nd, bd, cd)
}

// 7. A REFER from the far end (the caller): the backend's leg goes to the new target, the caller gets the outcome.
func farEnd() {
	fmt.Println("\n== 7. a REFER from the far end")
	for _, c := range []struct {
		name string
		code int
	}{{"answered", 200}, {"refused (403)", 403}} {
		target.onInvite = func(*msg) (int, time.Duration) { return c.code, time.Second }
		cd, bd := setup(fs1, "transfers", true, "X-Edge-Refer: pass\r\n")
		drain(target.invites)
		rr := cd.request("REFER", fmt.Sprintf("Refer-To: <sip:target@%s>\r\nReferred-By: <sip:caller@%s>\r\nX-Edge-Transfer: peer\r\nX-Edge-Peer: pbx\r\n", fs1, me), "", true)
		n := final(cd, 8*time.Second)
		ti := wait(target.invites, time.Second)
		if ti == nil {
			check("far end, "+c.name, false, "REFER %v; NOTIFY %q; no INVITE reached the target", status(rr), sipfrag(n))
			end(bd, cd)
			continue
		}
		ev := fmt.Sprintf("REFER %v; NOTIFY %q; target's INVITE: From %s, X-Edge-Transfer %q, X-Edge-Peer %q, X-Edge-Refer %q", status(rr), sipfrag(n),
			ti.get("From"), ti.get("X-Edge-Transfer"), ti.get("X-Edge-Peer"), ti.get("X-Edge-Refer"))
		if c.code == 200 {
			td := target.dialogFor(ti)
			td.sendRTP(targetB)
			time.Sleep(500 * time.Millisecond)
			got, gotB := flows(td, backendB, time.Second), flows(bd, targetB, time.Second)
			check("far end, "+c.name+": the backend and the target talk", n != nil && strings.Contains(n.body, " 200") && got > 20 && gotB > 20 && ti.get("X-Edge-Transfer") == "peer" && ti.get("X-Edge-Peer") == "pbx",
				ev+"; target got %d backend packets, backend got %d; caller BYEs %d", got, gotB, len(cd.byes))
			end(td)
		} else {
			back, backB := flows(cd, backendB, 1500*time.Millisecond), flows(bd, callerB, time.Second)
			check("far end, "+c.name+": the caller and the backend talk again", n != nil && strings.Contains(n.body, " 403") && back > 30 && backB > 20,
				ev+"; caller got %d, backend got %d", back, backB)
		}
		end(bd, cd)
	}
	target.onInvite = func(*msg) (int, time.Duration) { return 200, 0 }
}

func status(m *msg) string {
	if m == nil {
		return "no answer"
	}
	return strings.TrimPrefix(m.first, "SIP/2.0 ")
}

func since(m *msg, at time.Time) float64 {
	if m == nil {
		return -1
	}
	return m.at.Sub(at).Seconds()
}

func byeOrNot(m *msg, yes, no string) string {
	if m != nil {
		return yes
	}
	return no
}
