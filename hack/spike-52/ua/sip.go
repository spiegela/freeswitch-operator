//go:build spike

// THROWAWAY (#52 spike): a minimal SIP user agent over UDP, enough to play the caller, the backend, the transfer
// target and a peer against FreeSWITCH, with RTP so a check can tell who is bridged to whom.
package main

import (
	"fmt"
	"math/rand"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

type msg struct {
	first   string
	headers [][2]string
	body    string
	from    *net.UDPAddr
	at      time.Time
}

var compact = map[string]string{"i": "call-id", "f": "from", "t": "to", "v": "via", "m": "contact", "l": "content-length",
	"c": "content-type", "r": "refer-to", "b": "referred-by", "o": "event", "k": "supported"}

func canon(n string) string {
	n = strings.ToLower(strings.TrimSpace(n))
	if c, ok := compact[n]; ok {
		return c
	}
	return n
}

func parse(b []byte, from *net.UDPAddr) *msg {
	s := string(b)
	head, body, _ := strings.Cut(s, "\r\n\r\n")
	lines := strings.Split(head, "\r\n")
	m := &msg{first: lines[0], body: body, from: from, at: time.Now()}
	for _, l := range lines[1:] {
		if n, v, ok := strings.Cut(l, ":"); ok {
			m.headers = append(m.headers, [2]string{strings.TrimSpace(n), strings.TrimSpace(v)})
		}
	}
	return m
}

func (m *msg) get(name string) string {
	for _, h := range m.headers {
		if canon(h[0]) == canon(name) {
			return h[1]
		}
	}
	return ""
}

func (m *msg) all(name string) []string {
	var out []string
	for _, h := range m.headers {
		if canon(h[0]) == canon(name) {
			out = append(out, h[1])
		}
	}
	return out
}

func (m *msg) isRequest() bool { return !strings.HasPrefix(m.first, "SIP/2.0") }
func (m *msg) method() string  { return strings.Fields(m.first)[0] }
func (m *msg) status() int {
	f := strings.Fields(m.first)
	n, _ := strconv.Atoi(f[1])
	return n
}
func (m *msg) cseq() (int, string) {
	f := strings.Fields(m.get("cseq"))
	n, _ := strconv.Atoi(f[0])
	return n, f[1]
}

func tagOf(h string) string {
	for _, p := range strings.Split(h, ";")[1:] {
		if k, v, ok := strings.Cut(strings.TrimSpace(p), "="); ok && strings.EqualFold(k, "tag") {
			return v
		}
	}
	return ""
}

// uriOf returns the URI inside <...>, or the header up to its first ';'.
func uriOf(h string) string {
	if i := strings.Index(h, "<"); i >= 0 {
		if j := strings.Index(h[i:], ">"); j > 0 {
			return h[i+1 : i+j]
		}
	}
	u, _, _ := strings.Cut(h, ";")
	return strings.TrimSpace(u)
}

// hostport of a SIP URI.
func hostport(uri string) string {
	u := strings.TrimPrefix(strings.TrimPrefix(uri, "sip:"), "sips:")
	if i := strings.Index(u, "@"); i >= 0 {
		u = u[i+1:]
	}
	u, _, _ = strings.Cut(u, ";")
	u, _, _ = strings.Cut(u, "?")
	if !strings.Contains(u, ":") {
		u += ":5060"
	}
	return u
}

func rnd() string { return strconv.FormatInt(rand.Int63(), 36) }

type dialog struct {
	ua                  *ua
	callID              string
	localTag, remoteTag string
	localURI, remoteURI string
	remoteTarget        string
	cseq                int
	rtp                 *net.UDPConn
	remoteRTP           *net.UDPAddr
	mu                  sync.Mutex
	got                 map[byte]int // RTP packets received, by first payload byte
	notifies            chan *msg
	byes                chan *msg
	invites             chan *msg // INVITEs inside this dialog (re-INVITEs)
	ended               bool
	stopRTP             chan struct{}
}

func (d *dialog) count(b byte) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.got[b]
}

type ua struct {
	name  string
	ip    string
	port  int
	conn  *net.UDPConn
	mu    sync.Mutex
	dlgs  map[string]*dialog // by Call-ID
	waits map[string]chan *msg
	// onInvite decides how a new INVITE is answered: a final code (200 answers) and a delay before it.
	onInvite func(m *msg) (int, time.Duration)
	// onRefer decides how a REFER is answered, and the NOTIFY status to send after notifyDelay (0: none).
	onRefer func(m *msg) (code int, notify int, notifyDelay time.Duration)
	// referPhrase is the reason phrase of its answer to a REFER ("": Spike), byeAfterNotify has it hang up at once.
	referPhrase    string
	byeAfterNotify bool
	invites        chan *msg // new INVITEs, as they arrive (before answering)
	log            func(string, ...any)
}

func newUA(name, ip string, port int, log func(string, ...any)) *ua {
	c, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP(ip), Port: port})
	if err != nil {
		panic(err)
	}
	u := &ua{name: name, ip: ip, port: port, conn: c, dlgs: map[string]*dialog{}, waits: map[string]chan *msg{},
		invites: make(chan *msg, 16), log: log,
		onInvite: func(*msg) (int, time.Duration) { return 200, 0 },
		onRefer:  func(*msg) (int, int, time.Duration) { return 202, 200, 0 }}
	go u.read()
	return u
}

func (u *ua) addr() string { return fmt.Sprintf("%s:%d", u.ip, u.port) }

func (u *ua) send(to string, s string) {
	a, err := net.ResolveUDPAddr("udp", to)
	if err != nil {
		panic(err)
	}
	if _, err := u.conn.WriteToUDP([]byte(s), a); err != nil {
		panic(err)
	}
}

func (u *ua) read() {
	buf := make([]byte, 65535)
	for {
		n, from, err := u.conn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		m := parse(append([]byte(nil), buf[:n]...), from)
		if m.isRequest() {
			u.log("%s <- %s %s", u.name, m.first, from)
			go u.handle(m)
			continue
		}
		u.log("%s <- %s (%s)", u.name, m.first, m.get("cseq"))
		key := m.get("call-id") + " " + m.get("cseq")
		u.mu.Lock()
		w := u.waits[key]
		u.mu.Unlock()
		if w != nil {
			w <- m
		}
	}
}

func (u *ua) respond(req *msg, code int, reason string, extra string, body string) {
	var b strings.Builder
	fmt.Fprintf(&b, "SIP/2.0 %d %s\r\n", code, reason)
	for _, v := range req.all("via") {
		fmt.Fprintf(&b, "Via: %s\r\n", v)
	}
	to := req.get("to")
	if tagOf(to) == "" && code > 100 {
		d := u.dialogFor(req)
		if d != nil {
			to += ";tag=" + d.localTag
		} else {
			to += ";tag=" + rnd()
		}
	}
	fmt.Fprintf(&b, "From: %s\r\nTo: %s\r\nCall-ID: %s\r\nCSeq: %s\r\n", req.get("from"), to, req.get("call-id"), req.get("cseq"))
	fmt.Fprintf(&b, "Contact: <sip:%s@%s>\r\n", u.name, u.addr())
	b.WriteString(extra)
	if body != "" {
		b.WriteString("Content-Type: application/sdp\r\n")
	}
	fmt.Fprintf(&b, "Content-Length: %d\r\n\r\n%s", len(body), body)
	u.send(req.from.String(), b.String())
}

func (u *ua) dialogFor(m *msg) *dialog {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.dlgs[m.get("call-id")]
}

func (u *ua) newDialog(callID, localTag string) *dialog {
	r, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP(u.ip)})
	if err != nil {
		panic(err)
	}
	d := &dialog{ua: u, callID: callID, localTag: localTag, rtp: r, got: map[byte]int{}, notifies: make(chan *msg, 16),
		byes: make(chan *msg, 4), invites: make(chan *msg, 8), stopRTP: make(chan struct{})}
	go func() {
		buf := make([]byte, 2048)
		for {
			n, _, err := r.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if n > 12 {
				d.mu.Lock()
				d.got[buf[12]]++
				d.mu.Unlock()
			}
		}
	}()
	u.mu.Lock()
	u.dlgs[callID] = d
	u.mu.Unlock()
	return d
}

func (d *dialog) sdp() string {
	p := d.rtp.LocalAddr().(*net.UDPAddr).Port
	return fmt.Sprintf("v=0\r\no=spike 1 1 IN IP4 %s\r\ns=-\r\nc=IN IP4 %s\r\nt=0 0\r\nm=audio %d RTP/AVP 0\r\na=rtpmap:0 PCMU/8000\r\na=sendrecv\r\n",
		d.ua.ip, d.ua.ip, p)
}

func (d *dialog) takeSDP(body string) {
	var ip string
	var port int
	for _, l := range strings.Split(body, "\r\n") {
		if strings.HasPrefix(l, "c=IN IP4 ") {
			ip = strings.TrimPrefix(l, "c=IN IP4 ")
		}
		if strings.HasPrefix(l, "m=audio ") {
			port, _ = strconv.Atoi(strings.Fields(l)[1])
		}
	}
	if ip != "" && port > 0 {
		d.mu.Lock()
		d.remoteRTP = &net.UDPAddr{IP: net.ParseIP(ip), Port: port}
		d.mu.Unlock()
	}
}

// sendRTP sends 20 ms PCMU packets whose payload is all b, until the dialog ends or stop is called.
func (d *dialog) sendRTP(b byte) {
	go func() {
		seq, ts := uint16(rand.Intn(1000)), uint32(rand.Intn(100000))
		ssrc := rand.Uint32()
		pkt := make([]byte, 172)
		for i := 12; i < 172; i++ {
			pkt[i] = b
		}
		t := time.NewTicker(20 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-d.stopRTP:
				return
			case <-t.C:
			}
			d.mu.Lock()
			to, ended := d.remoteRTP, d.ended
			d.mu.Unlock()
			if ended {
				return
			}
			if to == nil {
				continue
			}
			pkt[0], pkt[1] = 0x80, 0
			pkt[2], pkt[3] = byte(seq>>8), byte(seq)
			pkt[4], pkt[5], pkt[6], pkt[7] = byte(ts>>24), byte(ts>>16), byte(ts>>8), byte(ts)
			pkt[8], pkt[9], pkt[10], pkt[11] = byte(ssrc>>24), byte(ssrc>>16), byte(ssrc>>8), byte(ssrc)
			d.rtp.WriteToUDP(pkt, to)
			seq++
			ts += 160
		}
	}()
}

func (u *ua) handle(m *msg) {
	switch m.method() {
	case "INVITE":
		if d := u.dialogFor(m); d != nil && tagOf(m.get("to")) != "" {
			d.remoteTarget = uriOf(m.get("contact"))
			d.takeSDP(m.body)
			u.respond(m, 200, "OK", "", d.sdp())
			d.invites <- m
			return
		}
		d := u.newDialog(m.get("call-id"), rnd())
		d.remoteTag = tagOf(m.get("from"))
		d.localURI, d.remoteURI = uriOf(m.get("to")), uriOf(m.get("from"))
		d.remoteTarget = uriOf(m.get("contact"))
		d.takeSDP(m.body)
		u.invites <- m
		u.respond(m, 100, "Trying", "", "")
		code, delay := u.onInvite(m)
		if code == 200 {
			u.respond(m, 180, "Ringing", "", "")
		}
		time.Sleep(delay)
		if code == 200 {
			u.respond(m, 200, "OK", "", d.sdp())
		} else {
			u.respond(m, code, "Spike", "", "")
		}
	case "ACK":
	case "BYE":
		u.respond(m, 200, "OK", "", "")
		if d := u.dialogFor(m); d != nil {
			d.mu.Lock()
			d.ended = true
			d.mu.Unlock()
			d.byes <- m
		}
	case "CANCEL":
		u.respond(m, 200, "OK", "", "")
	case "NOTIFY":
		u.respond(m, 200, "OK", "", "")
		if d := u.dialogFor(m); d != nil {
			d.notifies <- m
		}
	case "REFER":
		d := u.dialogFor(m)
		code, notify, delay := u.onRefer(m)
		phrase := "Spike"
		if u.referPhrase != "" {
			phrase = u.referPhrase
		}
		u.respond(m, code, phrase, "", "")
		if d != nil && code == 202 && notify > 0 {
			time.Sleep(delay)
			d.request("NOTIFY", fmt.Sprintf("Event: refer\r\nSubscription-State: terminated;reason=noresource\r\nContent-Type: message/sipfrag;version=2.0\r\n"),
				fmt.Sprintf("SIP/2.0 %d Spike\r\n", notify), false)
			if u.byeAfterNotify {
				d.request("BYE", "", "", false)
			}
		}
	default:
		u.respond(m, 200, "OK", "", "")
	}
}

// request sends an in-dialog request; with wait, it returns the final response.
func (d *dialog) request(method, extra, body string, wait bool) *msg {
	d.cseq++
	cseq := fmt.Sprintf("%d %s", d.cseq, method)
	var w chan *msg
	if wait {
		w = make(chan *msg, 8)
		d.ua.mu.Lock()
		d.ua.waits[d.callID+" "+cseq] = w
		d.ua.mu.Unlock()
	}
	s := fmt.Sprintf("%s %s SIP/2.0\r\nVia: SIP/2.0/UDP %s;branch=z9hG4bK%s;rport\r\nMax-Forwards: 70\r\n"+
		"From: <%s>;tag=%s\r\nTo: <%s>;tag=%s\r\nCall-ID: %s\r\nCSeq: %s\r\nContact: <sip:%s@%s>\r\n%sContent-Length: %d\r\n\r\n%s",
		method, d.remoteTarget, d.ua.addr(), rnd(), d.localURI, d.localTag, d.remoteURI, d.remoteTag, d.callID, cseq,
		d.ua.name, d.ua.addr(), extra, len(body), body)
	d.ua.log("%s -> %s %s", d.ua.name, method, d.remoteTarget)
	d.ua.send(hostport(d.remoteTarget), s)
	if !wait {
		return nil
	}
	for {
		select {
		case r := <-w:
			if r.status() >= 200 {
				return r
			}
		case <-time.After(10 * time.Second):
			return nil
		}
	}
}

// invite places a call; it returns the dialog (nil unless answered) and the final response.
func (u *ua) invite(ruri, extra string) (*dialog, *msg) {
	callID := rnd() + "@" + u.ip
	d := u.newDialog(callID, rnd())
	d.localURI, d.remoteURI = fmt.Sprintf("sip:%s@%s", u.name, u.addr()), ruri
	d.cseq = 1
	w := make(chan *msg, 8)
	u.mu.Lock()
	u.waits[callID+" 1 INVITE"] = w
	u.mu.Unlock()
	branch := rnd()
	sdp := d.sdp()
	s := fmt.Sprintf("INVITE %s SIP/2.0\r\nVia: SIP/2.0/UDP %s;branch=z9hG4bK%s;rport\r\nMax-Forwards: 70\r\n"+
		"From: <%s>;tag=%s\r\nTo: <%s>\r\nCall-ID: %s\r\nCSeq: 1 INVITE\r\nContact: <sip:%s@%s>\r\n%s"+
		"Content-Type: application/sdp\r\nContent-Length: %d\r\n\r\n%s",
		ruri, u.addr(), branch, d.localURI, d.localTag, ruri, callID, u.name, u.addr(), extra, len(sdp), sdp)
	u.log("%s -> INVITE %s", u.name, ruri)
	u.send(hostport(ruri), s)
	for {
		select {
		case r := <-w:
			if r.status() < 200 {
				continue
			}
			d.remoteTag = tagOf(r.get("to"))
			if r.status() >= 300 {
				// ACK a failure, outside the dialog's own CSeq.
				u.send(hostport(ruri), fmt.Sprintf("ACK %s SIP/2.0\r\nVia: SIP/2.0/UDP %s;branch=z9hG4bK%s;rport\r\nMax-Forwards: 70\r\n"+
					"From: <%s>;tag=%s\r\nTo: %s\r\nCall-ID: %s\r\nCSeq: 1 ACK\r\nContent-Length: 0\r\n\r\n",
					ruri, u.addr(), branch, d.localURI, d.localTag, r.get("to"), callID))
				return nil, r
			}
			d.remoteTarget = uriOf(r.get("contact"))
			d.takeSDP(r.body)
			ack := fmt.Sprintf("ACK %s SIP/2.0\r\nVia: SIP/2.0/UDP %s;branch=z9hG4bK%s;rport\r\nMax-Forwards: 70\r\n"+
				"From: <%s>;tag=%s\r\nTo: <%s>;tag=%s\r\nCall-ID: %s\r\nCSeq: 1 ACK\r\nContent-Length: 0\r\n\r\n",
				d.remoteTarget, u.addr(), rnd(), d.localURI, d.localTag, ruri, d.remoteTag, callID)
			u.send(hostport(d.remoteTarget), ack)
			return d, r
		case <-time.After(15 * time.Second):
			return nil, nil
		}
	}
}

func (d *dialog) bye() { d.request("BYE", "", "", true); d.mu.Lock(); d.ended = true; d.mu.Unlock() }
