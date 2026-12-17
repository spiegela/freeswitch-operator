package mock

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/emiago/diago"
	"github.com/emiago/sipgo/sip"
	"github.com/icholy/digest"

	"github.com/spiegela/freeswitch-operator/sipbench/internal/rawsip"
	"github.com/spiegela/freeswitch-operator/sipbench/internal/script"
	"github.com/spiegela/freeswitch-operator/sipbench/internal/uas"
)

// A route can stand in for a peer (a carrier, a PBX) rather than a backend: it can insist on the Request-URI it is
// sent, challenge every request for credentials, and keep registrations and send calls to them. The peer features
// at the edge are tested against these.

// Require is what a peer insists on in a call's Request-URI, To and From, and in a REFER's Refer-To.
type Require struct {
	// Host the Request-URI must name (its termination hostname); 404 otherwise.
	Host string `yaml:"host,omitempty" json:"host,omitempty"`
	// E164: the Request-URI user must be a number in E.164 (+ then up to 15 digits); 484 otherwise.
	E164 bool `yaml:"e164,omitempty" json:"e164,omitempty"`
	// ToHost: the To URI must name Host too, as Zoom insists; 404 otherwise.
	ToHost bool `yaml:"toHost,omitempty" json:"toHost,omitempty"`
	// FromName: the From host must be a name, not an IP address, as TeamUp insists; 403 otherwise.
	FromName bool `yaml:"fromName,omitempty" json:"fromName,omitempty"`
	// FromHost is the name the From host must be, when set; 403 otherwise.
	FromHost string `yaml:"fromHost,omitempty" json:"fromHost,omitempty"`
	// ReferTo is the prefix a REFER's Refer-To user must start with ("+1" for Zoom); 403 otherwise. A REFER
	// that passes is carried out: the mock calls the Refer-To and reports it in NOTIFYs.
	ReferTo string `yaml:"referTo,omitempty" json:"referTo,omitempty"`
	// ReferVia, host:port, is where a REFER the mock carries out is sent, whatever the Refer-To's host: a peer
	// routes the number itself, and the edge writes the peer's own host there (hosts.requestURI). The runner sets
	// it to its transfer target.
	ReferVia string `yaml:"referVia,omitempty" json:"referVia,omitempty"`
}

var e164 = regexp.MustCompile(`^\+[1-9][0-9]{1,14}$`)

// check returns the code and reason to refuse uri with, or 0.
func (r *Require) check(uri sip.Uri) (int, string) {
	if r == nil {
		return 0, ""
	}
	if r.Host != "" && !strings.EqualFold(uri.Host, r.Host) {
		return int(sip.StatusNotFound), "Not Found: not a domain served here"
	}
	if r.E164 && !e164.MatchString(uri.User) {
		return int(sip.StatusAddressIncomplete), "Address Incomplete: not an E.164 number"
	}
	return 0, ""
}

// refuse returns the code and reason to refuse the INVITE req with, or 0.
func (r *Require) refuse(req *sip.Request) (int, string) {
	if code, reason := r.check(req.Recipient); code != 0 || r == nil {
		return code, reason
	}
	if r.ToHost && !strings.EqualFold(req.To().Address.Host, r.Host) {
		return int(sip.StatusNotFound), "Not Found: To is not a domain served here"
	}
	if r.FromName && net.ParseIP(strings.Trim(req.From().Address.Host, "[]")) != nil {
		return int(sip.StatusForbidden), "Forbidden: From host must be a name"
	}
	if r.FromHost != "" && !strings.EqualFold(req.From().Address.Host, r.FromHost) {
		return int(sip.StatusForbidden), "Forbidden: From host must be " + r.FromHost
	}
	return 0, ""
}

// refuseRefer returns the code and reason to refuse a REFER to referTo with, or 0.
func (r *Require) refuseRefer(referTo sip.Uri) (int, string) {
	if r == nil || r.ReferTo == "" || strings.HasPrefix(referTo.User, r.ReferTo) {
		return 0, ""
	}
	return int(sip.StatusForbidden), "Forbidden: Refer-To must start with " + r.ReferTo
}

// Refer is how a peer answers a REFER when the mock doesn't carry it out: the answers a transfer can fail with.
type Refer struct {
	// Status answers the REFER: 202 (the default), or a refusal.
	Status int `yaml:"status,omitempty" json:"status,omitempty"`
	// Notify is the final status sent in a NOTIFY AfterMs later; after a 200 the mock hangs up. 0: none ever comes.
	Notify  int `yaml:"notify,omitempty" json:"notify,omitempty"`
	AfterMs int `yaml:"afterMs,omitempty" json:"afterMs,omitempty"`
}

func (r *Refer) validate() error {
	if r.Status != 0 && r.Status != 202 && (r.Status < 300 || r.Status > 699) {
		return fmt.Errorf("refer.status must be 202 or a failure")
	}
	if r.Notify != 0 && (r.Notify < 200 || r.Notify > 699 || r.Status >= 300) {
		return fmt.Errorf("refer.notify must be a final status, for a REFER that isn't refused")
	}
	return nil
}

// answer answers the REFER req, sent in d, and sends the NOTIFY, if any, in the background.
func (r *Refer) answer(d *diago.DialogServerSession, req *sip.Request, tx sip.ServerTransaction, store *uas.Store, log *slog.Logger) {
	code := cmp.Or(r.Status, sip.StatusAccepted)
	reason := "Accepted"
	if code != sip.StatusAccepted {
		reason = script.Reason(code)
	}
	_ = tx.Respond(sip.NewResponseFromRequest(req, code, reason, nil))
	contact := req.Contact()
	if r.Notify == 0 || contact == nil {
		return
	}
	go func() {
		select {
		case <-d.Context().Done():
			return
		case <-time.After(time.Duration(r.AfterMs) * time.Millisecond):
		}
		n := sip.NewRequest(sip.NOTIFY, contact.Address)
		n.AppendHeader(sip.NewHeader("Event", "refer"))
		n.AppendHeader(sip.NewHeader("Subscription-State", "terminated;reason=noresource"))
		n.AppendHeader(sip.NewHeader("Content-Type", "message/sipfrag;version=2.0"))
		n.SetBody(fmt.Appendf(nil, "SIP/2.0 %d %s", r.Notify, script.Reason(r.Notify)))
		if _, err := d.Do(d.Context(), n); err != nil {
			log.Warn("NOTIFY not sent", "call", d.ID, "error", err)
		}
		if r.Notify == sip.StatusOK { // the peer carried it out, so it lets this leg go
			store.HangsUp(d.ID)
			_ = d.Hangup(d.Context())
		}
	}()
}

// Challenge makes a route ask for digest credentials on every request (INVITE or REGISTER) that doesn't carry
// valid ones.
type Challenge struct {
	// Code is 401 (WWW-Authenticate, as a user agent asks) or 407 (Proxy-Authenticate, as a proxy does).
	// Default 401.
	Code     int    `yaml:"code,omitempty" json:"code,omitempty"`
	Realm    string `yaml:"realm" json:"realm"`
	Username string `yaml:"username" json:"username"`
	Password string `yaml:"password" json:"password"`
}

func (c *Challenge) validate() error {
	switch {
	case c.Code != 0 && c.Code != 401 && c.Code != 407:
		return fmt.Errorf("challenge code must be 401 or 407")
	case c.Realm == "" || c.Username == "" || c.Password == "":
		return fmt.Errorf("challenge needs realm, username and password")
	}
	return nil
}

func (c *Challenge) code() int {
	if c.Code == 0 {
		return 401
	}
	return c.Code
}

// ask returns the challenge response's code, reason and header.
func (c *Challenge) ask() (int, string, sip.Header) {
	ch := digest.Challenge{Realm: c.Realm, Nonce: rawsip.Token(16), Algorithm: "MD5"}
	if c.code() == 407 {
		return 407, "Proxy Authentication Required", sip.NewHeader("Proxy-Authenticate", ch.String())
	}
	return 401, "Unauthorized", sip.NewHeader("WWW-Authenticate", ch.String())
}

// authorized reports whether req carries valid credentials for c, in the header its code asks for.
// shortcut: any nonce is taken, not only ones this mock issued; check them if a peer feature ever depends on it.
func (c *Challenge) authorized(req *sip.Request) bool {
	name := "Authorization"
	if c.code() == 407 {
		name = "Proxy-Authorization"
	}
	h := req.GetHeader(name)
	if h == nil {
		return false
	}
	cred, err := digest.ParseCredentials(h.Value())
	if err != nil || cred.Username != c.Username || cred.Realm != c.Realm {
		return false
	}
	want, err := digest.Digest(&digest.Challenge{Realm: c.Realm, Nonce: cred.Nonce, Opaque: cred.Opaque,
		Algorithm: cred.Algorithm}, digest.Options{
		Method: string(req.Method), URI: cred.URI, Username: c.Username, Password: c.Password,
	})
	return err == nil && want.Response == cred.Response
}

// Registrar makes a route a registrar for its user: it keeps the contacts registered for it, and sends a call to
// that user on to them.
type Registrar struct {
	// Mode is how several contacts for the user are treated, as carriers differ:
	//   - all: every contact is kept, and a call tries each in the order they registered until one answers;
	//   - latest: a new contact replaces the ones before it;
	//   - single: a second contact is refused (403) while the first is registered.
	Mode string `yaml:"mode" json:"mode"`
	// RingMs is how long a call rings at one contact before the next is tried. Default 10000.
	RingMs int `yaml:"ringMs,omitempty" json:"ringMs,omitempty"`
}

// Registrar modes.
const (
	RegistrarAll    = "all"
	RegistrarLatest = "latest"
	RegistrarSingle = "single"
)

func (r *Registrar) validate() error {
	switch r.Mode {
	case RegistrarAll, RegistrarLatest, RegistrarSingle:
		return nil
	}
	return fmt.Errorf("registrar mode must be %s, %s or %s", RegistrarAll, RegistrarLatest, RegistrarSingle)
}

// defaultExpires is a registration's lifetime when the REGISTER doesn't say (RFC 3261 10.2.1.1 leaves it to the
// registrar).
const defaultExpires = 3600

type binding struct {
	contact sip.Uri
	expires time.Time
}

// HandleRegister answers a REGISTER for a registrar route. Pass it to the SIP server's OnRegister.
func (s *Server) HandleRegister(req *sip.Request, tx sip.ServerTransaction) {
	respond := func(code int, reason string, hs ...sip.Header) {
		res := sip.NewResponseFromRequest(req, code, reason, nil)
		for _, h := range hs {
			res.AppendHeader(h)
		}
		_ = tx.Respond(res)
	}
	run := ""
	if h := req.GetHeader(uas.BenchCallHeader); h != nil {
		run = uas.RunOf(h.Value())
	}
	user := req.To().Address.User
	_, route, ok := s.route(run, user)
	if !ok || route.Registrar == nil {
		respond(int(sip.StatusNotFound), "Not Found: no registrar for "+user)
		return
	}
	if ch := route.Challenge; ch != nil && !ch.authorized(req) {
		respond(ch.ask())
		return
	}
	expires := defaultExpires
	if h := req.GetHeader("Expires"); h != nil {
		if n, err := strconv.Atoi(strings.TrimSpace(h.Value())); err == nil {
			expires = n
		}
	}
	var adds []binding
	removeAll := false
	now := time.Now()
	for _, h := range req.GetHeaders("Contact") {
		c, ok := h.(*sip.ContactHeader)
		if !ok {
			continue
		}
		if c.Address.Wildcard {
			removeAll = true
			continue
		}
		e := expires
		if v, ok := c.Params.Get("expires"); ok {
			if n, err := strconv.Atoi(v); err == nil {
				e = n
			}
		}
		adds = append(adds, binding{contact: c.Address, expires: now.Add(time.Duration(e) * time.Second)})
	}

	s.mu.Lock()
	if s.bindings[run] == nil {
		s.bindings[run] = map[string][]binding{}
	}
	cur := slices.DeleteFunc(s.bindings[run][user], func(b binding) bool { return !b.expires.After(now) })
	next, refused := register(route.Registrar.Mode, cur, adds, removeAll, now)
	if !refused {
		s.bindings[run][user] = next
		cur = next
	}
	s.mu.Unlock()
	if refused {
		respond(int(sip.StatusForbidden), "Forbidden: another contact is registered")
		return
	}
	hs := make([]sip.Header, 0, len(cur))
	for _, b := range cur {
		hs = append(hs, sip.NewHeader("Contact",
			fmt.Sprintf("<%s>;expires=%d", b.contact.String(), int(b.expires.Sub(now).Round(time.Second).Seconds()))))
	}
	respond(int(sip.StatusOK), "OK", hs...)
}

// register applies one REGISTER's contacts (adds; expired ones remove) to the bindings cur, as mode says, and
// returns the bindings after it, or refused when mode is single and a second contact would be kept.
func register(mode string, cur, adds []binding, removeAll bool, now time.Time) (next []binding, refused bool) {
	if removeAll {
		return nil, false
	}
	next = slices.Clone(cur)
	for _, a := range adds {
		i := slices.IndexFunc(next, func(b binding) bool { return b.contact.String() == a.contact.String() })
		switch {
		case !a.expires.After(now):
			if i >= 0 {
				next = slices.Delete(next, i, i+1)
			}
		case i >= 0:
			next[i].expires = a.expires
		case mode == RegistrarLatest:
			next = append(next[:0], a)
		case mode == RegistrarSingle && len(next) > 0:
			return cur, true
		default:
			next = append(next, a)
		}
	}
	return next, false
}

// deliver sends a call to user on to the contacts registered for it, as the route's registrar says: each in turn
// until one answers. It returns the leg that answered, or nil.
func (s *Server) deliver(d *diago.DialogServerSession, run, user string, reg *Registrar) *diago.DialogClientSession {
	s.mu.RLock()
	contacts := make([]sip.Uri, 0)
	for _, b := range s.bindings[run][user] {
		if b.expires.After(time.Now()) {
			contacts = append(contacts, b.contact)
		}
	}
	s.mu.RUnlock()
	if s.Diago == nil {
		s.log.Warn("registrar route without a SIP client to deliver calls", "user", user)
		return nil
	}
	var hs []sip.Header
	if h := d.InviteRequest.GetHeader(uas.BenchCallHeader); h != nil {
		hs = append(hs, sip.NewHeader(uas.BenchCallHeader, h.Value()))
	}
	ring := time.Duration(reg.RingMs) * time.Millisecond
	if ring <= 0 {
		ring = 10 * time.Second
	}
	type invited struct {
		leg *diago.DialogClientSession
		err error
	}
	for _, c := range contacts {
		ctx, cancel := context.WithTimeout(d.Context(), ring)
		done := make(chan invited, 1)
		go func() {
			leg, _, err := s.Diago.Invite(ctx, c, diago.InviteOptions{Headers: hs})
			done <- invited{leg, err}
		}()
		select {
		case r := <-done:
			cancel()
			if r.err == nil {
				return r.leg
			}
			s.log.Info("contact did not take the call", "user", user, "contact", c.String(), "error", r.err)
		case <-ctx.Done():
			cancel()
			// Rung out: move on, as a carrier would. A contact that never replied can't be cancelled until it
			// does (RFC 3261 9.1), so the INVITE finishes in the background; a late answer is hung up.
			s.log.Info("contact rang out", "user", user, "contact", c.String())
			go func() {
				if r := <-done; r.leg != nil {
					hctx, hcancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer hcancel()
					_ = uas.HangupClient(hctx, r.leg)
					_ = r.leg.Close()
				}
			}()
		}
	}
	return nil
}
