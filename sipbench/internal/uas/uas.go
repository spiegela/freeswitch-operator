// Package uas answers bench calls by running a script, and records what each call received. The mock backend
// and the runner's transfer targets both use it.
package uas

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/emiago/diago"
	"github.com/emiago/sipgo/sip"

	"github.com/spiegela/freeswitch-operator/sipbench/internal/script"
)

// BenchCallHeader carries the runner's id for a call through the edge, so each end's records can be matched
// to the call that caused them. The edge must pass X- headers through, which is itself under test.
const BenchCallHeader = "X-Sipbench-Call"

// RunOf returns the run part of a bench call id: everything before the first "-". The runner gives each scenario
// run its own, so an end can keep one run's records and routes apart from another's.
func RunOf(benchCall string) string {
	run, _, _ := strings.Cut(benchCall, "-")
	return run
}

// MinToneFrames is how many 20 ms frames a tone must be present for to count as heard (200 ms).
const MinToneFrames = 10

// Call is what one end saw of one call.
type Call struct {
	ID         string `json:"id"`
	BenchCall  string `json:"benchCall,omitempty"`
	Route      string `json:"route"`
	From       string `json:"from"`
	FromName   string `json:"fromName,omitempty"`
	To         string `json:"to"`
	RequestURI string `json:"requestUri"`
	// Headers are the INVITE's X- headers, and those a peer's call is checked for (peerHeaders).
	Headers map[string]string `json:"headers"`

	StartedAt  time.Time  `json:"startedAt"`
	AnsweredAt *time.Time `json:"answeredAt,omitempty"`
	EndedAt    *time.Time `json:"endedAt,omitempty"`
	// Answered is true once 200 OK was sent; Rejected is the final failure code sent, if any.
	Answered bool `json:"answered"`
	Rejected int  `json:"rejected,omitempty"`
	// EndedBy is "local" (this end hung up), "remote" (the other end did), or "" while the call is up.
	EndedBy string `json:"endedBy,omitempty"`

	// Challenged is how many times this end challenged the call for credentials before it got through.
	Challenged int `json:"challenged,omitempty"`

	// Source is where the INVITE came from (host:port): the edge node that sent the call here.
	Source string `json:"source,omitempty"`

	// Offer is the INVITE's audio sections (AudioProfiles).
	Offer string `json:"offer,omitempty"`

	Codec      string    `json:"codec,omitempty"`
	TonesHeard []float64 `json:"tonesHeard"`
	// AudioGapsMs is, for each tone heard, the longest it went missing once it had started, up to the call's end
	// (see tone.Detector.MaxGapsUntil).
	AudioGapsMs map[string]int `json:"audioGapsMs,omitempty"`
	// AudioBackAt is, for each tone heard, when it came back after its longest gap.
	AudioBackAt map[string]time.Time `json:"audioBackAt,omitempty"`
	Digits      string               `json:"digits"`
	MediaFrames int64                `json:"mediaFrames"`

	Refer *ReferResult `json:"refer,omitempty"`
	// Refers are the REFER requests this end received in the call, refused ones too.
	Refers []ReferRequest `json:"refers,omitempty"`
	// Infos are the INFO requests received in the call's dialog, other than keypad tones, in arrival order.
	Infos  []Info   `json:"infos,omitempty"`
	Errors []string `json:"errors,omitempty"`
}

// ReferResult is the outcome of a REFER this end sent.
type ReferResult struct {
	To       string `json:"to"`
	Accepted bool   `json:"accepted"`
	Notify   []int  `json:"notify,omitempty"`
	Error    string `json:"error,omitempty"`
	// FinalMs is from sending the REFER to its final NOTIFY.
	FinalMs int64 `json:"finalMs,omitempty"`
	sent    time.Time
}

// NewReferResult is the result of a REFER to to, about to be sent.
func NewReferResult(to string) *ReferResult { return &ReferResult{To: to, sent: time.Now()} }

// Notified records a NOTIFY with the status code.
func (r *ReferResult) Notified(code int) {
	r.Notify = append(r.Notify, code)
	if code >= 200 && r.FinalMs == 0 {
		r.FinalMs = time.Since(r.sent).Milliseconds()
	}
}

// Final is the status of the final NOTIFY, or 0 while none has come.
func (r *ReferResult) Final() int {
	if r == nil || len(r.Notify) == 0 || r.Notify[len(r.Notify)-1] < 200 {
		return 0
	}
	return r.Notify[len(r.Notify)-1]
}

// ReferURI stands in for the Refer-To in diago's REFER calls: the header ReferHeaders makes replaces the one diago
// makes from it.
var ReferURI = sip.Uri{Scheme: "sip", Host: "replaced"}

// ReferHeaders are the Refer-To (a step's To, with a bare user at the far end's contact, and {{edge}} that address)
// and the step's own headers. replaces, when set, goes in the Refer-To's Replaces.
func ReferHeaders(s *script.Refer, contact *sip.ContactHeader, replaces string) (string, []sip.Header, error) {
	to := s.To
	if l := strings.ToLower(to); !strings.HasPrefix(l, "sip:") && !strings.HasPrefix(l, "sips:") && !strings.HasPrefix(l, "tel:") {
		to = "sip:" + to + "@{{edge}}"
	}
	if strings.Contains(to, "{{edge}}") {
		if contact == nil {
			return "", nil, fmt.Errorf("no remote contact to build the Refer-To from")
		}
		hp := contact.Address.Host
		if contact.Address.Port > 0 {
			hp = fmt.Sprintf("%s:%d", hp, contact.Address.Port)
		}
		to = strings.ReplaceAll(to, "{{edge}}", hp)
	}
	if replaces != "" {
		to += "?Replaces=" + url.QueryEscape(replaces)
	}
	hs := []sip.Header{sip.NewHeader("Refer-To", "<"+to+">")}
	for _, k := range SortedHeaderNames(s.Headers) {
		hs = append(hs, sip.NewHeader(k, s.Headers[k]))
	}
	return to, hs, nil
}

// Store keeps calls in arrival order. It is safe for concurrent use.
type Store struct {
	mu    sync.Mutex
	calls []*live
}

type live struct {
	mu   sync.Mutex
	call Call
}

func (l *live) update(f func(c *Call)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	f(&l.call)
}

func (l *live) snapshot() Call {
	l.mu.Lock()
	defer l.mu.Unlock()
	c := l.call
	c.Headers = make(map[string]string, len(l.call.Headers))
	maps.Copy(c.Headers, l.call.Headers)
	c.TonesHeard = append([]float64{}, l.call.TonesHeard...)
	c.AudioGapsMs = maps.Clone(l.call.AudioGapsMs)
	c.AudioBackAt = maps.Clone(l.call.AudioBackAt)
	c.Errors = append([]string(nil), l.call.Errors...)
	c.Infos = append([]Info(nil), l.call.Infos...)
	if l.call.Refer != nil {
		r := *l.call.Refer
		r.Notify = append([]int(nil), l.call.Refer.Notify...)
		c.Refer = &r
	}
	c.Refers = append([]ReferRequest(nil), l.call.Refers...)
	return c
}

func (s *Store) add(c Call) *live {
	l := &live{call: c}
	s.mu.Lock()
	s.calls = append(s.calls, l)
	s.mu.Unlock()
	return l
}

// Calls returns a snapshot of every call, or of those whose bench call id equals benchCall when it is set.
func (s *Store) Calls(benchCall string) []Call {
	s.mu.Lock()
	ls := append([]*live(nil), s.calls...)
	s.mu.Unlock()
	out := []Call{}
	for _, l := range ls {
		c := l.snapshot()
		if benchCall == "" || c.BenchCall == benchCall {
			out = append(out, c)
		}
	}
	return out
}

// Reset forgets every call.
func (s *Store) Reset() {
	s.mu.Lock()
	s.calls = nil
	s.mu.Unlock()
}

// DeleteRun forgets the calls of one run (see RunOf).
func (s *Store) DeleteRun(run string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := s.calls[:0]
	for _, l := range s.calls {
		if RunOf(l.snapshot().BenchCall) != run {
			kept = append(kept, l)
		}
	}
	clear(s.calls[len(kept):])
	s.calls = kept
}

// Options tune Handle.
type Options struct {
	// DetectHz are the tone frequencies to listen for.
	DetectHz []float64
	// Hold is how long to keep an answered call up after the script ends, waiting for the other end to hang up.
	Hold time.Duration
	Log  *slog.Logger
	// Challenged is recorded as the call's Challenged.
	Challenged int
	// OnRefer carries out a REFER the far end sends (see diago.AnswerOptions); nil refuses every REFER (406).
	OnRefer func(*diago.DialogClientSession) error
}

// Handle answers d by running steps, recording everything into store. It returns when the call has ended.
func Handle( //nolint:gocyclo // one dispatch over every script step; splitting it scatters the call flow
	d *diago.DialogServerSession, route string, steps []script.Step, store *Store, opts Options,
) {
	if opts.Hold <= 0 {
		opts.Hold = 60 * time.Second
	}
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}
	req := d.InviteRequest
	headers := recorded(req)
	l := store.add(Call{
		ID:         d.ID,
		BenchCall:  headers[BenchCallHeader],
		Route:      route,
		From:       req.From().Address.User,
		FromName:   req.From().DisplayName,
		To:         req.To().Address.User,
		RequestURI: req.Recipient.String(),
		Headers:    headers,
		Source:     req.Source(),
		Challenged: opts.Challenged,
		Offer:      AudioProfiles(req.Body()),
		StartedAt:  time.Now(),
		TonesHeard: []float64{},
	})
	fail := func(err error) {
		log.Warn("call step failed", "call", d.ID, "error", err)
		l.update(func(c *Call) { c.Errors = append(c.Errors, err.Error()) })
	}

	ctx := d.Context()
	var med *diago.DialogMedia
	var eng *script.Engine
	answered, finished := false, false
	hangup := func() error {
		hctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		l.update(func(c *Call) { c.EndedBy = "local" })
		finished = true
		return hangupServer(hctx, d)
	}
	startMedia := func() error {
		if eng != nil {
			return nil
		}
		var err error
		eng, err = script.Start(med, opts.DetectHz)
		return err
	}

	_ = d.Trying()
	for _, s := range steps {
		if ctx.Err() != nil || finished {
			break
		}
		var err error
		switch {
		case s.Ring != nil:
			if err = d.Ringing(); err != nil {
				break
			}
			if s.Ring.Ms <= 0 {
				<-ctx.Done()
			} else {
				sleep(ctx, time.Duration(s.Ring.Ms)*time.Millisecond)
			}
		case s.Reject != nil:
			reason := s.Reject.Reason
			if reason == "" {
				reason = script.Reason(s.Reject.Code)
			}
			var hdrs []sip.Header
			if s.Reject.Q850 > 0 {
				hdrs = append(hdrs, sip.NewHeader("Reason", fmt.Sprintf("Q.850;cause=%d", s.Reject.Q850)))
			}
			err = d.Respond(s.Reject.Code, reason, nil, hdrs...)
			l.update(func(c *Call) { c.Rejected = s.Reject.Code })
			finished = true
		case s.EarlyMedia != nil:
			if med, err = d.ProgressMedia(diago.ProgressMediaOptions{}); err == nil {
				if err = startMedia(); err == nil {
					err = eng.PlayTone(ctx, s.EarlyMedia.Hz, time.Duration(s.EarlyMedia.Ms)*time.Millisecond)
				}
			}
		case s.Answer != nil:
			if med != nil {
				err = d.AnswerEarlyMedia(med, diago.AnswerOptions{OnRefer: opts.OnRefer})
			} else {
				med, err = d.Answer(diago.AnswerOptions{OnRefer: opts.OnRefer})
			}
			if err == nil {
				answered = true
				now := time.Now()
				l.update(func(c *Call) { c.Answered = true; c.AnsweredAt = &now })
				err = startMedia()
			}
		case s.Refer != nil:
			err = refer(ctx, d, s.Refer, l)
		default:
			if eng == nil {
				err = fmt.Errorf("%s before the call was answered", s.Kind())
				break
			}
			err = eng.RunMedia(ctx, s, hangup)
		}
		if err != nil {
			// A step cut short because the other end hung up is how calls end, not a failure. The media
			// socket can close a moment before the dialog context does, so give it a moment to catch up.
			select {
			case <-ctx.Done():
			case <-time.After(300 * time.Millisecond):
				fail(fmt.Errorf("%s: %w", s.Kind(), err))
			}
			break
		}
	}

	switch {
	case finished:
	case !answered && ctx.Err() == nil:
		// The script never answered or rejected: refuse rather than leave the caller hanging.
		_ = d.Respond(sip.StatusTemporarilyUnavailable, "Script ended without answering", nil)
		l.update(func(c *Call) { c.Rejected = int(sip.StatusTemporarilyUnavailable) })
	case answered:
		select {
		case <-ctx.Done():
		case <-time.After(opts.Hold):
			_ = hangup()
		}
	}
	if ctx.Err() != nil && !finished {
		l.update(func(c *Call) {
			if c.EndedBy == "" {
				c.EndedBy = "remote"
			}
		})
	}
	now := time.Now()
	l.update(func(c *Call) {
		c.EndedAt = &now
		if eng != nil {
			c.Codec = eng.Codec()
			c.TonesHeard = eng.Heard(MinToneFrames)
			c.AudioGapsMs = eng.MaxGapsMs(now)
			c.AudioBackAt = eng.AudioBackAt(now)
			c.Digits = eng.Digits()
			c.MediaFrames = eng.FramesReceived()
		}
		if c.EndedBy == "" && c.Answered {
			c.EndedBy = "remote"
		}
	})
	snap := l.snapshot()
	log.Info("call ended", "call", d.ID, "route", route, "bench", snap.BenchCall, "answered", snap.Answered,
		"rejected", snap.Rejected, "endedBy", snap.EndedBy, "codec", snap.Codec, "tones", snap.TonesHeard,
		"digits", snap.Digits)
}

func refer(ctx context.Context, d *diago.DialogServerSession, step *script.Refer, l *live) error {
	target, hs, err := ReferHeaders(step, d.RemoteContact(), "")
	if err != nil {
		return err
	}
	l.update(func(c *Call) { c.Refer = NewReferResult(target) })
	err = d.ReferOptions(ctx, ReferURI, diago.ReferServerOptions{
		Headers:  hs,
		OnNotify: func(code int) { l.update(func(c *Call) { c.Refer.Notified(code) }) },
	})
	l.update(func(c *Call) {
		c.Refer.Accepted = err == nil
		if err != nil {
			c.Refer.Error = err.Error()
		}
	})
	return err
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// peerHeaders are the headers, other than X- ones, that a call's end records: those saying who sent it, which the
// edge sets or removes toward a peer, and a carrier's redirection signalling, which must reach the backend.
var peerHeaders = []string{"user-agent", "server", "organization", "warning", "diversion", "history-info",
	"user-to-user", "p-asserted-identity"}

// recorded are the headers of a request that a call's end records.
func recorded(req *sip.Request) map[string]string {
	headers := map[string]string{}
	for _, h := range req.Headers() {
		if n := strings.ToLower(h.Name()); strings.HasPrefix(n, "x-") || slices.Contains(peerHeaders, n) {
			headers[canonical(h.Name())] = h.Value()
		}
	}
	return headers
}

// canonical writes a header name as X-Foo-Bar, so lookups don't depend on the sender's casing.
func canonical(name string) string {
	parts := strings.Split(strings.ToLower(name), "-")
	for i, p := range parts {
		if p != "" {
			parts[i] = strings.ToUpper(p[:1]) + p[1:]
		}
	}
	return strings.Join(parts, "-")
}

// SortedHeaderNames is a helper for stable output.
func SortedHeaderNames(h map[string]string) []string {
	out := make([]string, 0, len(h))
	for k := range h {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
