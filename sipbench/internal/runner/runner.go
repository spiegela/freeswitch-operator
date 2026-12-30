// Package runner runs bench scenarios: it places calls into the edge as a carrier or PBX would, answers
// transfers as their target, and checks what every end saw.
package runner

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/emiago/diago"
	"github.com/emiago/diago/media"
	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
	"github.com/jackc/pgx/v5/pgxpool"
	"gopkg.in/yaml.v3"

	"github.com/spiegela/freeswitch-operator/sipbench/internal/esl"
	"github.com/spiegela/freeswitch-operator/sipbench/internal/fleet"
	"github.com/spiegela/freeswitch-operator/sipbench/internal/lkagent"
	"github.com/spiegela/freeswitch-operator/sipbench/internal/netem"
	"github.com/spiegela/freeswitch-operator/sipbench/internal/scenario"
	"github.com/spiegela/freeswitch-operator/sipbench/internal/script"
	"github.com/spiegela/freeswitch-operator/sipbench/internal/uas"
)

// Result statuses, as they appear in reports.
const (
	statusPass = "pass"
	statusFail = "fail"
	statusSkip = "skip"
)

// transportUDP is the SIP transport the bench uses unless a call or raw message names another.
const transportUDP = "udp"

// Standard bench tones. Each end plays a frequency only it uses, so hearing it proves the path from that end.
const (
	CallerHz   = 600.0  // the far end (runner caller)
	BackendHz  = 1000.0 // the backend (mock)
	FallbackHz = 1400.0 // the edge's fallback
	TargetHz   = 1800.0 // a transfer target
)

// StandardTones are always listened for.
var StandardTones = []float64{CallerHz, BackendHz, FallbackHz, TargetHz}

// Config says where the edge and its neighbours are.
type Config struct {
	// Edge is the far-end-facing SIP address of the edge, host:port.
	Edge string
	// MockURL is the mock backend's control API, e.g. http://mockbackend:8080. Empty when the backend isn't
	// the mock, in which case backend checks are skipped.
	MockURL string
	// MockSIP is the mock backend's SIP address, host:port, for calls and messages sent straight to it (at: mock).
	// Default: MockURL's host, port 5060.
	MockSIP string
	// LKAgentURL is the stand-in LiveKit agent's API (cmd/lkagent), e.g. http://lkagent.livekit:8080; with it, add
	// scenario.LiveKitCapability to Caps. Empty: no scenario checks what LiveKit saw.
	LKAgentURL string
	// CallTracer is a call tracer's HEP address, host:port: calls whose scenario checks their trace send it copies
	// of their SIP, and the tracer exports its spans to the runner at traceListen. With it, add
	// scenario.CallTraceCapability to Caps.
	CallTracer string
	// CDRDSN is the PostgreSQL the call tracer writes its call detail records to (a pgx connection string); with
	// it and CallTracer, add scenario.CDRCapability to Caps.
	CDRDSN string
	// ESL is FreeSWITCH's event socket, host:port, and its password. Empty disables setup/teardown commands.
	ESL         string
	ESLPassword string
	// TargetListen is where the runner answers transfers, host:port. The edge must route transfers here.
	TargetListen string
	// CallerBindHost is the address calls are placed from. Default 0.0.0.0 (diago advertises the host's IP).
	CallerBindHost string
	// TLSEdge is the edge's SIP over TLS, host:port, by the name its certificate holds. TLSDir holds tls.crt, tls.key
	// and ca.crt: the runner's certificate as a TLS peer, and the CA the edge's comes from. With them, add
	// scenario.TLSCapability to Caps.
	TLSEdge, TLSDir string
	// Caps are the capabilities this run provides; scenarios requiring others are skipped.
	Caps map[string]bool
	// Fleet is the FreeSWITCH fleet scenario actions act on; with it, add "fleet" to Caps.
	Fleet fleet.Fleet
	// PrometheusURL is the metrics backend the scenarios' metric checks query (Prometheus's HTTP API), e.g.
	// http://prometheus.monitoring.svc:9090. Empty: the checks are reported as not checked.
	PrometheusURL string
	// BlackoutImage is the image the blackoutNodeOf action runs on a node (sipbench's own); with it and Fleet,
	// add scenario.BlackoutCapability to Caps.
	BlackoutImage string
	// TCExec runs the tc and ip commands that impair the network; nil runs them for real (see netem.Shaper).
	TCExec func(ctx context.Context, args ...string) error
	Log    *slog.Logger
}

// Runner runs scenarios. Create one with New and call Start before Run. Run may be called concurrently: each call
// is its own run, with its own mock routes, transfer target and records (see uas.RunOf), though scenarios that
// change the edge itself (setup commands, fleet actions) will still disturb each other.
type Runner struct {
	cfg   Config
	log   *slog.Logger
	http  *http.Client
	runID string
	runs  atomic.Int64
	// targets holds each run's transfer target script, by run key.
	targets sync.Map
	tstore  *uas.Store
	// endpoints are the running scenario's peer destinations (scenarios with Peers run one at a time).
	endpoints endpoints
	seq       atomic.Int64
	// hep and traces are the call tracer's way in and out, with Config.CallTracer.
	hep    *netem.HEP
	traces *callTraces
	// cdr reads the call tracer's records, with Config.CDRDSN.
	cdr *pgxpool.Pool
	// ca signs the certificates of the TLS endpoints no other CA would, with Config.TLSEdge.
	ca *runnerCA
}

// New returns a runner for cfg. It confines the process's RTP to netem.RTPPortBase..RTPPortLast, so tc can tell
// the runner's media from its signalling.
func New(cfg Config) *Runner {
	media.RTPPortStart, media.RTPPortEnd = netem.RTPPortBase, netem.RTPPortLast+1
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	if u, err := url.Parse(cfg.MockURL); cfg.MockSIP == "" && cfg.MockURL != "" && err == nil {
		cfg.MockSIP = net.JoinHostPort(u.Hostname(), "5060")
	}
	return &Runner{
		cfg:    cfg,
		log:    log,
		http:   &http.Client{Timeout: 10 * time.Second},
		runID:  newRunID(),
		tstore: &uas.Store{},
	}
}

// callerRefer sends a REFER in the caller's call d, and records the far end's answer in cr and its NOTIFYs in log.
// The call stays up whatever they say: the steps after it, or the far end, end it.
func (r *Runner) callerRefer(ctx context.Context, d *diago.DialogClientSession, step *script.Refer, states map[string]*callState, log *referLog, cr *CallResult) error {
	contact, replaces := d.InviteResponse.Contact(), ""
	if step.Replaces != "" {
		var err error
		if replaces, contact, err = states[step.Replaces].dialog(ctx); err != nil {
			return err
		}
	}
	refer := *step
	if strings.Contains(refer.To, "{{target}}") {
		_, tport, err := net.SplitHostPort(r.cfg.TargetListen)
		if err != nil {
			return fmt.Errorf("no transfer target to refer to: %w", err)
		}
		refer.To = strings.ReplaceAll(refer.To, "{{target}}", net.JoinHostPort(d.InviteRequest.Contact().Address.Host, tport))
	}
	target, hs, err := uas.ReferHeaders(&refer, contact, replaces)
	if err != nil {
		return err
	}
	log.set(uas.NewReferResult(target))
	err = d.ReferOptions(ctx, uas.ReferURI, diago.ReferClientOptions{
		Headers:  hs,
		OnNotify: log.notified,
	})
	var dr sipgo.ErrDialogResponse
	switch {
	case err == nil:
		cr.ReferStatus = int(sip.StatusAccepted)
	case errors.As(err, &dr):
		cr.ReferStatus = dr.Res.StatusCode
	default:
		return err
	}
	return nil
}

// referLog is the REFER a caller sent last, which its NOTIFYs update from another goroutine.
type referLog struct {
	mu sync.Mutex
	r  *uas.ReferResult
}

func (l *referLog) set(r *uas.ReferResult) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.r = r
}

func (l *referLog) notified(code int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.r.Notified(code)
}

// snapshot is a copy, or nil when no REFER was sent.
func (l *referLog) snapshot() *uas.ReferResult {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.r == nil {
		return nil
	}
	r := *l.r
	r.Notify = slices.Clone(l.r.Notify)
	return &r
}

// newRunID returns 8 random hex digits: unlikely to meet another runner's on the same mock.
func newRunID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// DefaultTarget answers and plays the target tone until the caller hangs up.
var DefaultTarget = scenario.Target{Steps: []script.Step{
	{Answer: &script.Answer{}},
	{Tone: &script.Tone{Hz: TargetHz, Ms: 3000}},
	{Wait: &script.Wait{Ms: 30000}},
}}

// Start begins answering transfers on cfg.TargetListen, and taking the call tracer's spans with cfg.CallTracer.
func (r *Runner) Start(ctx context.Context) error {
	if err := r.startTracer(ctx); err != nil {
		return err
	}
	if err := r.startCDR(ctx); err != nil {
		return err
	}
	if r.cfg.TargetListen == "" {
		return nil
	}
	host, portS, err := net.SplitHostPort(r.cfg.TargetListen)
	if err != nil {
		return fmt.Errorf("target listen address: %w", err)
	}
	port, _ := strconv.Atoi(portS)
	ua, err := sipgo.NewUA(sipgo.WithUserAgent("sipbench-target"))
	if err != nil {
		return err
	}
	dg := diago.NewDiago(ua,
		diago.WithTransport(diago.Transport{Transport: transportUDP, BindHost: host, BindPort: port}),
		diago.WithMediaConfig(diago.MediaConfig{Codecs: []media.Codec{media.CodecAudioUlaw, media.CodecAudioAlaw, media.CodecTelephoneEvent8000}}),
		diago.WithLogger(r.log.With("end", "target")),
		diago.WithServerRequestMiddleware(uas.InfoMiddleware(r.tstore, r.log.With("end", "target"))),
	)
	if err := dg.ServeBackground(ctx, r.serveTarget); err != nil {
		return err
	}
	if r.cfg.TLSEdge == "" {
		return nil
	}
	if r.ca, err = newRunnerCA(); err != nil {
		return err
	}
	for name, port := range scenario.TLSEndpoints {
		dg, err := r.tlsTarget(name, host, port)
		if err != nil {
			return err
		}
		if err := dg.ServeBackground(ctx, r.serveTarget); err != nil {
			return fmt.Errorf("the %s target: %w", name, err)
		}
	}
	return nil
}

// serveTarget answers a call to the transfer target with its scenario's script.
func (r *Runner) serveTarget(d *diago.DialogServerSession) {
	steps, detect := DefaultTarget.Steps, slices.Clone(StandardTones)
	if h := d.InviteRequest.GetHeader(uas.BenchCallHeader); h != nil {
		if v, ok := r.targets.Load(uas.RunOf(h.Value())); ok {
			t := v.(*scenario.Target)
			detect = append(detect, t.DetectHz...)
			if rs, ok := t.Routes[d.InviteRequest.Recipient.User]; ok {
				steps = rs
			} else if len(t.Steps) > 0 {
				steps = t.Steps
			}
		}
	}
	uas.Handle(d, "target", steps, r.tstore, uas.Options{DetectHz: detect, Hold: 30 * time.Second, Log: r.log.With("end", "target")})
}

// Result is the outcome of one scenario.
type Result struct {
	Name     string        `json:"name"`
	File     string        `json:"file,omitempty"`
	Area     string        `json:"area,omitempty"`
	Status   string        `json:"status"` // pass, fail, skip
	Reason   string        `json:"reason,omitempty"`
	Failures []string      `json:"failures,omitempty"`
	Duration time.Duration `json:"durationNs"`
	Calls    []CallResult  `json:"calls,omitempty"`
	Raw      []RawResult   `json:"raw,omitempty"`
	// Timeline is what the scenario's actions did, when, as "+12.3s action: what happened".
	Timeline []string `json:"timeline,omitempty"`
	// Impairments are the network conditions the scenario ran under.
	Impairments []string `json:"impairments,omitempty"`
	// Metrics is what each metric check saw.
	Metrics []MetricResult `json:"metrics,omitempty"`
	// Phases breaks down the scenario's failover, if it waited for one (see failoverPhases).
	Phases []Phase `json:"phases,omitempty"`
}

// CallResult is what the runner saw of one call.
type CallResult struct {
	ID        string `json:"id"`
	BenchCall string `json:"benchCall"`
	// CallID is the Call-ID of the call's INVITE.
	CallID          string            `json:"callId,omitempty"`
	Status          int               `json:"status"`
	TLSRefused      bool              `json:"tlsRefused,omitempty"` // the edge refused the TLS handshake
	ResponseHeaders map[string]string `json:"responseHeaders,omitempty"`
	// ReferStatus is the response to the REFER the caller sent, if it sent one.
	ReferStatus int `json:"referStatus,omitempty"`
	// Refer is that REFER, with the NOTIFYs it got.
	Refer       *uas.ReferResult `json:"refer,omitempty"`
	Codec       string           `json:"codec,omitempty"`
	TonesHeard  []float64        `json:"tonesHeard"`
	AudioGapsMs map[string]int   `json:"audioGapsMs,omitempty"`
	// AudioBackAt is, per tone heard, when it came back after its longest gap (see tone.Detector.BackAfterLongestGap).
	AudioBackAt map[string]time.Time `json:"audioBackAt,omitempty"`
	Digits      string               `json:"digits"`
	EndedBy     string               `json:"endedBy,omitempty"`
	MediaFrames int64                `json:"mediaFrames"`
	// SetupMs is from sending the INVITE to its final response; DurationMs from answer to the call's end.
	SetupMs    int64 `json:"setupMs,omitempty"`
	DurationMs int64 `json:"durationMs,omitempty"`
	// ToneCoverage is, per tone heard, the share of its 20 ms frames that arrived (see tone.Detector.Coverage).
	ToneCoverage map[string]float64 `json:"toneCoverage,omitempty"`
	// EchoMs is, per tone the caller played and heard back, the time from playing it to hearing it.
	EchoMs map[string]int `json:"echoMs,omitempty"`
	// RTP is the stream the caller received, by sequence number.
	RTP *RTPStats `json:"rtp,omitempty"`
	// MediaAddress is where the edge's answer said to send media (its SDP's connection address), checked or not.
	MediaAddress string `json:"mediaAddress,omitempty"`
	// Answer is the audio sections of the edge's answer (uas.AudioProfiles).
	Answer string `json:"answer,omitempty"`
	// SignalingSource is the address the edge's answer came from.
	SignalingSource string `json:"signalingSource,omitempty"`
	// MediaSource is the address the last RTP packet the caller received came from.
	MediaSource string `json:"mediaSource,omitempty"`
	// SIP is every SIP message that crossed the caller's socket, when the scenario records them.
	SIP     []netem.TraceEntry `json:"sip,omitempty"`
	Error   string             `json:"error,omitempty"`
	Backend []uas.Call         `json:"backend,omitempty"`
	Target  []uas.Call         `json:"target,omitempty"`
	// LiveKit is what the stand-in LiveKit agent saw of the call: the participants it brought into the room.
	LiveKit []lkagent.Participant `json:"livekit,omitempty"`
	// CallTrace is what the call tracer's trace of the call said, when the scenario checks it.
	CallTrace *CallTrace `json:"callTrace,omitempty"`
	// CDR is the call tracer's record of the call, when the scenario checks it.
	CDR *CDR `json:"cdr,omitempty"`
}

// RTPStats is what the caller received of the edge's RTP.
type RTPStats struct {
	Packets  uint64  `json:"packets"`
	Expected uint64  `json:"expected"`
	Lost     int64   `json:"lost"` // negative when duplicates outnumber losses
	LossPct  float64 `json:"lossPct"`
}

func rtpStats(med *diago.DialogMedia) *RTPStats {
	sess := med.RTPSession()
	if sess == nil {
		return nil
	}
	st := sess.ReadStats()
	if st.PacketsCount == 0 {
		return &RTPStats{}
	}
	// Calls are far shorter than a sequence number cycle (65536 packets, 21 minutes at 20 ms).
	expected := uint64(st.LastSequenceNumber-st.FirstPktSequenceNumber) + 1
	lost := int64(expected) - int64(st.PacketsCount) //nolint:gosec // counts of one call's packets
	return &RTPStats{
		Packets: st.PacketsCount, Expected: expected, Lost: lost,
		LossPct: math.Round(float64(max(lost, 0))/float64(expected)*10000) / 100,
	}
}

// withoutEdge is s without its Peers and routes when the run has no Kamailio (no proxy), which leaves nothing to
// create them for: a scenario that runs either way (a transfer, which goes to TRANSFER_HOST without one) runs without.
func (r *Runner) withoutEdge(s *scenario.Scenario) *scenario.Scenario {
	if r.cfg.Caps["proxy"] || (len(s.Peers) == 0 && len(s.Routes) == 0) {
		return s
	}
	cp := *s
	cp.Peers, cp.Routes = nil, nil
	return &cp
}

// Run runs one scenario.
func (r *Runner) Run(ctx context.Context, s *scenario.Scenario) (res Result) {
	start := time.Now()
	res = Result{Name: s.Name, File: s.File, Area: s.Area}
	defer func() { res.Duration = time.Since(start) }()

	if missing := s.Missing(r.cfg.Caps); len(missing) > 0 {
		res.Status = statusSkip
		res.Reason = "needs " + strings.Join(missing, ", ")
		return res
	}
	s = r.withoutEdge(s)
	// Metric baselines before anything is sent, and outside the scenario's own deadline: settling one takes a
	// scrape interval or more. The checks themselves come last.
	if len(s.Metrics) > 0 {
		res.Metrics = r.metricBaselines(ctx, s.Metrics)
	}
	timeout := 60 * time.Second
	if s.TimeoutMs > 0 {
		timeout = time.Duration(s.TimeoutMs) * time.Millisecond
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	fail := func(format string, args ...any) {
		res.Failures = append(res.Failures, fmt.Sprintf(format, args...))
	}

	if s.NeedsFleet() && r.cfg.Fleet == nil {
		res.Status, res.Reason = statusFail, "the scenario needs the fleet, and the runner has none (-fleet)"
		return res
	}

	// Prepare the ends, for this run only: its key starts every bench call id it places.
	key := fmt.Sprintf("%s.%d", r.runID, r.runs.Add(1))
	if r.cfg.MockURL != "" {
		defer r.mockForget(key)
		if s.Backend != nil && len(s.Backend.Routes) > 0 {
			if err := r.mockRoutes(ctx, key, s.Backend.Routes); err != nil {
				res.Status, res.Reason = statusFail, "configuring mock backend: "+err.Error()
				return res
			}
		}
	}
	defer r.tstore.DeleteRun(key)
	if s.Target != nil {
		t := *s.Target
		r.targets.Store(key, &t)
		defer r.targets.Delete(key)
	}
	if len(s.Setup) > 0 {
		if err := r.eslRun(s.Setup); err != nil {
			res.Status, res.Reason = statusFail, "setup: "+err.Error()
			return res
		}
	}
	if len(s.Teardown) > 0 {
		defer func() {
			if err := r.eslRun(s.Teardown); err != nil {
				fail("teardown: %v", err)
				res.Status = statusFail
			}
		}()
	}

	// Network impairments, in place before the first message.
	for _, im := range s.Impaired {
		res.Impairments = append(res.Impairments, im.String())
	}
	imp, err := r.impair(ctx, s)
	if err != nil {
		res.Status, res.Reason = statusFail, "impairing the network: "+err.Error()
		return res
	}
	if imp != nil {
		defer imp.remove()
	}

	if s.Options != nil {
		code, err := r.options(ctx)
		switch {
		case err != nil:
			fail("OPTIONS: %v", err)
		case code != s.Options.ExpectStatus:
			fail("OPTIONS: got %d, want %d", code, s.Options.ExpectStatus)
		}
	}

	// Each call's state lets the timeline wait on it and hang it up.
	states := map[string]*callState{}
	for _, c := range s.Calls {
		states[c.ID] = newCallState(fmt.Sprintf("%s-%s-%s-%d", key, s.Name, c.ID, r.seq.Add(1)))
	}
	tl := newTimeline(r, s, key, states, start)
	defer func() {
		tl.cleanup()
		res.Timeline = tl.log
		if len(tl.failures) > 0 {
			res.Failures = append(res.Failures, tl.failures...)
			res.Status = statusFail
		}
	}()

	// The scenario's Peers and routes, loaded by every Kamailio before the first message.
	if err := r.startEdge(ctx, s, tl); err != nil {
		res.Status, res.Reason = statusFail, err.Error()
		return res
	}

	// Raw messages, one exchange at a time, before the calls.
	for _, x := range s.Raw {
		rr, fs := r.rawExchange(ctx, x, fmt.Sprintf("%s-%s-%s-%d", key, s.Name, x.ID, r.seq.Add(1)))
		res.Raw = append(res.Raw, rr)
		for _, f := range fs {
			fail("raw %s: %s", x.ID, f)
		}
	}
	if imp != nil && len(s.Calls) > 0 {
		imp.schedule(ctx, states[s.Calls[0].ID], tl)
	}
	results := r.placeCalls(ctx, s, states, tl)
	if imp != nil {
		imp.remove() // before reading the mock's records, which may cross the impaired link
	}

	// Give the ends a moment to finish recording after the last BYE.
	time.Sleep(500 * time.Millisecond)

	res.Failures = append(res.Failures, r.checkCalls(ctx, s, results)...)
	res.Failures = append(res.Failures, tl.audioBackChecks(s.Calls, results)...)
	res.Phases = tl.failoverPhases(s.Calls, results)
	// The scenario's own deadline may be near; the metrics backend gets its own minute.
	mctx, mcancel := context.WithTimeout(context.WithoutCancel(ctx), metricWait+5*time.Second)
	defer mcancel()
	res.Failures = append(res.Failures, r.metricChecks(mctx, res.Metrics)...)
	res.Calls = results
	if len(res.Failures) > 0 {
		res.Status = statusFail
	} else {
		res.Status = statusPass
	}
	return res
}

// legsEndWait is how long checkCalls waits, over all a scenario's calls, for legs that outlive the runner's: an
// attended transfer leaves the two far ends talking.
const legsEndWait = 10 * time.Second

// stillUp says the end's last leg, whose end the scenario checks, hasn't ended.
func stillUp(calls []uas.Call, e *scenario.EndExpect) bool {
	return e != nil && e.EndedBy != "" && len(calls) > 0 && calls[len(calls)-1].Answered && calls[len(calls)-1].EndedBy == ""
}

// checkCalls adds what the ends recorded to each call's result and returns every expectation that failed: each
// call's own, then those across calls and across repeats.
func (r *Runner) checkCalls(ctx context.Context, s *scenario.Scenario, results []CallResult) []string {
	var failures []string
	addrs := &fleetAddresses{fleet: r.cfg.Fleet}
	legs := time.Now().Add(legsEndWait)
	for i, c := range s.Calls {
		cr := &results[i]
		for {
			if r.cfg.MockURL != "" {
				calls, err := r.mockCalls(ctx, cr.BenchCall)
				if err != nil {
					failures = append(failures, fmt.Sprintf("call %s: reading backend records: %v", c.ID, err))
				}
				cr.Backend = calls
			}
			cr.Target = r.tstore.Calls(cr.BenchCall)
			if !stillUp(cr.Backend, c.Expect.Backend) && !stillUp(cr.Target, c.Expect.Target) ||
				time.Now().After(legs) || sleepCtx(ctx, 250*time.Millisecond) != nil {
				break
			}
		}
		if want := c.Expect.Destination; want != "" {
			if got := r.endpoints.reached(cr.BenchCall); !slices.Equal(got, []string{want}) {
				failures = append(failures, fmt.Sprintf("call %s: reached peer endpoints %v, want %s alone", c.ID, got, want))
			}
		}
		if c.Expect.LiveKit != nil && r.cfg.LKAgentURL != "" {
			if err := r.apiDo(ctx, r.cfg.LKAgentURL, http.MethodGet, "/calls?benchCall="+url.QueryEscape(cr.BenchCall), nil, &cr.LiveKit); err != nil {
				failures = append(failures, fmt.Sprintf("call %s: reading the LiveKit agent's records: %v", c.ID, err))
			}
		}
		fs := check(c, *cr, r.cfg.MockURL != "")
		if c.Expect.CallTrace != nil && r.traces != nil {
			cr.CallTrace = r.traces.wait(ctx, cr.CallID)
			fs = append(fs, callTraceCheck(cr.CallTrace, *c.Expect.CallTrace)...)
		}
		if c.Expect.CDR != nil && r.cdr != nil {
			var err error
			if cr.CDR, err = r.waitCDR(ctx, cr.BenchCall); err != nil {
				fs = append(fs, "cdr: reading the record: "+err.Error())
			} else {
				fs = append(fs, cdrCheck(cr.CDR, *c.Expect.CDR)...)
			}
		}
		fs = append(fs, addrs.check(ctx, c.Expect.MediaAddress, *cr)...)
		if c.Expect.Published {
			fs = append(fs, addrs.checkPublished(ctx, *cr)...)
		}
		for _, f := range fs {
			failures = append(failures, fmt.Sprintf("call %s: %s", c.ID, f))
		}
	}
	failures = append(failures, crossChecks(s.Calls, results)...)
	return append(failures, groupChecks(s.Calls, results)...)
}

// placeCalls places every call, each after its action and start delay, runs the timeline alongside, and waits for
// all of it.
func (r *Runner) placeCalls(ctx context.Context, s *scenario.Scenario, states map[string]*callState, tl *timeline) []CallResult {
	results := make([]CallResult, len(s.Calls))
	var wg sync.WaitGroup
	for i, c := range s.Calls {
		wg.Go(func() {
			st := states[c.ID]
			defer st.end()
			if c.StartAfter != "" {
				if err := tl.waitFor(ctx, c.StartAfter); err != nil {
					results[i] = CallResult{ID: c.ID, BenchCall: st.bench, Error: "not started: " + err.Error()}
					return
				}
			}
			if c.StartMs > 0 {
				select {
				case <-ctx.Done():
					results[i] = CallResult{ID: c.ID, BenchCall: st.bench, Error: "scenario timed out before start"}
					return
				case <-time.After(time.Duration(c.StartMs) * time.Millisecond):
				}
			}
			results[i] = r.call(ctx, s, c, states)
		})
	}
	if len(s.Actions) > 0 {
		wg.Go(func() { tl.run(ctx) })
	}
	wg.Wait()
	return results
}

// call places one call and returns what the runner saw.
func (r *Runner) call( //nolint:gocyclo // one call's linear lifecycle; splitting it scatters the steps
	ctx context.Context, s *scenario.Scenario, c scenario.Call, states map[string]*callState,
) (cr CallResult) {
	st := states[c.ID]
	bench := st.bench
	cr = CallResult{ID: c.ID, BenchCall: bench, TonesHeard: []float64{}}
	log := r.log.With("scenario", s.Name, "call", c.ID)
	var refers referLog
	defer func() { cr.Refer = refers.snapshot() }()

	codecs := []media.Codec{}
	if len(c.Codecs) == 0 {
		codecs = append(codecs, media.CodecAudioUlaw, media.CodecAudioAlaw)
	}
	for _, name := range c.Codecs {
		switch strings.ToLower(name) {
		case "pcmu":
			codecs = append(codecs, media.CodecAudioUlaw)
		case "pcma":
			codecs = append(codecs, media.CodecAudioAlaw)
		default:
			cr.Error = "the runner cannot offer " + name + " yet"
			return cr
		}
	}
	codecs = append(codecs, media.CodecTelephoneEvent8000)

	dest := r.dest(c.At)
	if c.At == scenario.AtBackend {
		m, err := r.activeMember(ctx, max(c.Member, 1))
		if err != nil {
			cr.Error = err.Error()
			return cr
		}
		dest = net.JoinHostPort(m.Address, strconv.Itoa(scenario.BackendPort))
	}
	transport := transportUDP
	if c.Transport == scenario.TransportTLS {
		transport, dest = scenario.TransportTLS, r.cfg.TLSEdge
	}
	host, portS, err := net.SplitHostPort(dest)
	if err != nil {
		cr.Error = "address: " + err.Error()
		return cr
	}
	port, _ := strconv.Atoi(portS)

	// callerDiago and tlsCaller close the socket and the UA when callCtx ends.
	callCtx, cancelCall := context.WithCancel(ctx)
	defer cancelCall()
	refuse := func(d *diago.DialogServerSession) {
		_ = d.Respond(sip.StatusForbidden, "Caller does not take calls", nil)
	}
	var trace *netem.Trace
	if s.NeedsTrace() {
		trace = netem.NewTrace()
		defer func() { cr.SIP = trace.Entries() }()
		// Through the edge, the edge's own capture makes the record (scenario.EdgeCaptureCapability).
		if c.Expect.CallTrace != nil || (c.Expect.CDR != nil && c.At == scenario.AtMock) {
			trace.Mirror(r.hep)
		}
	}
	var dg *diago.Diago
	if transport == scenario.TransportTLS {
		dg, err = r.tlsCaller(callCtx, c, codecs, log)
	} else {
		var ua *sipgo.UserAgent
		if ua, err = sipgo.NewUA(sipgo.WithUserAgent("sipbench")); err == nil {
			dg, err = r.callerDiago(callCtx, ua, codecs, log, netem.NewSIPRules(s.Impaired), trace)
		}
	}
	if err != nil {
		cr.Error = "listen: " + err.Error()
		return cr
	}
	dg.HandleFunc(refuse)

	recipient := sip.Uri{Scheme: "sip", User: c.To, Host: host, Port: port}
	if c.Domain != "" {
		recipient.Host, recipient.Port = c.Domain, 0
	}
	d, err := dg.NewDialog(recipient, diago.NewDialogOptions{Transport: transport})
	if err != nil {
		cr.Error = "new dialog: " + err.Error()
		return cr
	}
	defer func() { _ = d.Close() }()
	defer func() {
		if h := d.InviteRequest.CallID(); h != nil {
			cr.CallID = h.Value()
		}
	}()

	opts := diago.InviteClientOptions{Headers: []sip.Header{sip.NewHeader(uas.BenchCallHeader, bench)}}
	if c.Expect.CDR != nil {
		opts.Headers = append(opts.Headers, sip.NewHeader(conversationHeader, bench)) // what the record is looked up by
	}
	if c.Auth != nil {
		opts.Username, opts.Password = c.Auth.Username, c.Auth.Password
	}
	names := make([]string, 0, len(c.Headers))
	for k := range c.Headers {
		names = append(names, k)
	}
	slices.Sort(names)
	for _, k := range names {
		opts.Headers = append(opts.Headers, sip.NewHeader(k, c.Headers[k]))
	}
	if c.Replaces != "" {
		replaces, _, err := states[c.Replaces].dialog(ctx)
		if err != nil {
			cr.Error = err.Error()
			return cr
		}
		opts.Headers = append(opts.Headers, sip.NewHeader("Replaces", replaces))
	}
	if c.Domain != "" {
		// Still sent to At's address: a loose route there, which sipgo sends to ahead of the Request-URI.
		opts.Headers = append(opts.Headers, sip.NewHeader("Route", fmt.Sprintf("<sip:%s;lr>", net.JoinHostPort(host, portS))))
	}
	from, fromHost, _ := strings.Cut(c.From, "@")
	if from == "" {
		from = "sipbench"
	}
	if fromHost == "" {
		fromHost = host
	}
	opts.WithCaller(c.FromName, from, fromHost)

	var final atomic.Pointer[sip.Response]
	opts.OnResponse = func(res *sip.Response) error {
		if res.StatusCode >= 200 {
			final.Store(res)
		}
		return nil
	}

	inviteCtx := callCtx
	if c.CancelAfterMs > 0 {
		var cancel context.CancelFunc
		inviteCtx, cancel = context.WithTimeout(callCtx, time.Duration(c.CancelAfterMs)*time.Millisecond)
		defer cancel()
	}
	invited := time.Now()
	med, err := d.Invite(inviteCtx, opts)
	cr.SetupMs = time.Since(invited).Milliseconds()
	if err != nil {
		var dr sipgo.ErrDialogResponse
		switch {
		case errors.As(err, &dr):
			cr.Status = dr.Res.StatusCode
			cr.ResponseHeaders = responseHeaders(dr.Res)
		case final.Load() != nil:
			cr.Status = final.Load().StatusCode
			cr.ResponseHeaders = responseHeaders(final.Load())
		case c.CancelAfterMs > 0 && errors.Is(inviteCtx.Err(), context.DeadlineExceeded):
			// We cancelled; the 487 may not have been reported back through Invite.
			cr.Status = int(sip.StatusRequestTerminated)
		case c.Expect.TLSRefused && tlsRefused(err):
			cr.TLSRefused = true
		default:
			cr.Error = "invite: " + err.Error()
		}
		return cr
	}
	if err := d.Ack(callCtx); err != nil {
		cr.Error = "ack: " + err.Error()
		return cr
	}
	cr.Status = 200
	if res := d.InviteResponse; res != nil {
		cr.ResponseHeaders = responseHeaders(res)
		cr.MediaAddress = sdpConnectionAddress(res.Body())
		cr.Answer = uas.AudioProfiles(res.Body())
		cr.SignalingSource = hostOf(res.Source())
		st.contact = res.Contact()
		toTag, _ := res.To().Params.Get("tag")
		fromTag, _ := res.From().Params.Get("tag")
		st.replaces = fmt.Sprintf("%s;to-tag=%s;from-tag=%s", res.CallID().Value(), toTag, fromTag)
	}
	st.answer()
	answeredAt := time.Now()
	var endedAt time.Time

	detect := append(append([]float64{}, StandardTones...), c.DetectHz...)
	detect = append(detect, c.Expect.TonesHeard...)
	detect = append(detect, c.Expect.TonesNotHeard...)
	eng, err := script.Start(med, dedupe(detect))
	if err != nil {
		cr.Error = "media: " + err.Error()
		_ = uas.HangupClient(context.Background(), d)
		return cr
	}

	dialogDone := d.Context().Done()
	endedLocal := false
	hangup := func() error {
		endedLocal = true
		endedAt = time.Now()
		hctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return uas.HangupClient(hctx, d)
	}
	stepCtx, cancelSteps := context.WithCancel(callCtx)
	// An action may hang the call up (Action.Hangup): that ends the steps, and isn't the steps' error.
	var stopped atomic.Bool
	go func() {
		select {
		case <-dialogDone:
			cancelSteps()
		case <-st.stop:
			stopped.Store(true)
			cancelSteps()
		case <-stepCtx.Done():
		}
	}()
	for _, step := range c.Steps {
		if stepCtx.Err() != nil || endedLocal {
			break
		}
		if step.Refer != nil {
			if err := r.callerRefer(stepCtx, d, step.Refer, states, &refers, &cr); err != nil {
				cr.Error = "refer: " + err.Error()
				break
			}
			continue
		}
		if err := eng.RunMedia(stepCtx, step, hangup); err != nil {
			if stopped.Load() {
				break
			}
			log.Warn("step failed", "step", step.Kind(), "error", err)
			if cr.Error == "" {
				cr.Error = step.Kind() + ": " + err.Error()
			}
			break
		}
	}
	cancelSteps()
	if !endedLocal {
		max := 30 * time.Second
		if c.MaxDurationMs > 0 {
			max = time.Duration(c.MaxDurationMs) * time.Millisecond
		}
		select {
		case <-dialogDone:
		case <-st.stop:
			_ = hangup()
		case <-time.After(max):
			_ = hangup()
		case <-ctx.Done():
			_ = hangup()
		}
	}
	if endedLocal {
		cr.EndedBy = "local"
	} else {
		cr.EndedBy = "remote"
		endedAt = time.Now()
	}
	cr.DurationMs = endedAt.Sub(answeredAt).Milliseconds()
	// Let the last packets drain into the detector.
	time.Sleep(100 * time.Millisecond)
	cr.Codec = eng.Codec()
	cr.TonesHeard = eng.Heard(uas.MinToneFrames)
	cr.AudioGapsMs = eng.MaxGapsMs(endedAt)
	cr.AudioBackAt = eng.AudioBackAt(endedAt)
	cr.Digits = eng.Digits()
	cr.MediaFrames = eng.FramesReceived()
	cr.ToneCoverage = eng.ToneCoverage()
	cr.EchoMs = eng.EchoMs()
	cr.RTP = rtpStats(med)
	if ms := med.MediaSession(); ms != nil && ms.ReadRTPFromAddr != nil {
		cr.MediaSource = hostOf(ms.ReadRTPFromAddr.String())
	}
	return cr
}

// callerDiago serves the call's SIP on a socket of its own (netem.Conn), bound to the address toward the edge,
// so the SIP layer can drop and hold named messages and record them all. With a trace, every request the call
// sends leaves from that socket (pinnedClient); without one (no SIP-layer rules either), in-dialog requests may
// leave from another, as sipgo chooses. It returns once the socket is registered with sipgo: diago's
// ServeBackground reports ready before that, and a request sent in between makes sipgo try to bind the same
// address again.
func (r *Runner) callerDiago(
	ctx context.Context, ua *sipgo.UserAgent, codecs []media.Codec, log *slog.Logger, rules *netem.SIPRules,
	trace *netem.Trace,
) (*diago.Diago, error) {
	ip := net.ParseIP(r.cfg.CallerBindHost)
	if ip == nil || ip.IsUnspecified() {
		var err error
		if ip, err = netem.LocalIPToward(r.cfg.Edge); err != nil {
			return nil, err
		}
	}
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: ip})
	if err != nil {
		return nil, err
	}
	conn := netem.NewConn(pc, rules, trace)
	context.AfterFunc(ctx, func() { _ = conn.Close(); _ = ua.Close() })
	srv, err := sipgo.NewServer(ua, sipgo.WithServerLogger(log))
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	port := pc.LocalAddr().(*net.UDPAddr).Port
	opts := []diago.DiagoOption{
		diago.WithServer(srv),
		diago.WithTransport(diago.Transport{Transport: transportUDP, BindHost: ip.String(), BindPort: port}),
		diago.WithMediaConfig(diago.MediaConfig{Codecs: codecs}),
		diago.WithLogger(log),
	}
	if trace != nil {
		client, err := pinnedClient(ua, log, sip.Addr{IP: ip, Port: port})
		if err != nil {
			_ = conn.Close()
			return nil, err
		}
		opts = append(opts, diago.WithClient(client))
	}
	dg := diago.NewDiago(ua, opts...)
	go func() {
		if err := srv.ServeUDP(conn); err != nil && ctx.Err() == nil {
			log.Warn("caller socket stopped", "error", err)
		}
	}()
	select {
	case <-conn.Serving():
		return dg, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// pinnedClient is a sipgo client whose every request leaves from laddr, the call's own socket. sipgo sets the
// local address only on requests it builds itself; in-dialog requests (ACK, BYE) carry none, and go out on any
// socket already talking to their destination, or a new one. Through Kamailio that destination (its
// Record-Route) is an address the call's socket has not heard from, so without this the ACK and BYE would leave
// from another port, past the SIP layer's impairments and trace. Pinned, they need the edge address to be that
// node's own (netem.TraceCapability): sent through a Service VIP, the INVITE's NAT entry and the in-dialog
// requests' direct one collide in conntrack.
func pinnedClient(ua *sipgo.UserAgent, log *slog.Logger, laddr sip.Addr) (*sipgo.Client, error) {
	opts := []sipgo.ClientOption{
		sipgo.WithClientNAT(), sipgo.WithClientLogger(log), sipgo.WithClientConnectionAddr(laddr.String()),
	}
	inner, err := sipgo.NewClient(ua, opts...)
	if err != nil {
		return nil, err
	}
	outer, err := sipgo.NewClient(ua, opts...)
	if err != nil {
		return nil, err
	}
	outer.TxRequester = pinned{inner: inner, laddr: laddr}
	return outer, nil
}

// pinned sends requests through inner with their local address set; the outer client has built them already.
type pinned struct {
	inner *sipgo.Client
	laddr sip.Addr
}

func (p pinned) Request(ctx context.Context, req *sip.Request) (sip.ClientTransaction, error) {
	if req.Laddr.IP == nil {
		p.laddr.Copy(&req.Laddr)
	}
	built := func(*sipgo.Client, *sip.Request) error { return nil }
	if req.IsAck() {
		return nil, p.inner.WriteRequest(req, built)
	}
	return p.inner.TransactionRequest(ctx, req, built)
}

// dest is where a call or raw message with this at goes: the edge, or the mock's SIP address.
func (r *Runner) dest(at string) string {
	if at == scenario.AtMock {
		return r.cfg.MockSIP
	}
	return r.cfg.Edge
}

// options sends OPTIONS to the edge and returns the response code.
func (r *Runner) options(ctx context.Context) (int, error) {
	res, err := r.optionsResponse(ctx)
	if err != nil {
		return 0, err
	}
	return res.StatusCode, nil
}

// optionsResponse sends OPTIONS to the edge and returns its answer.
func (r *Runner) optionsResponse(ctx context.Context) (*sip.Response, error) {
	host, portS, err := net.SplitHostPort(r.cfg.Edge)
	if err != nil {
		return nil, err
	}
	port, _ := strconv.Atoi(portS)
	ua, err := sipgo.NewUA(sipgo.WithUserAgent("sipbench"))
	if err != nil {
		return nil, err
	}
	defer func() { _ = ua.Close() }()
	client, err := sipgo.NewClient(ua)
	if err != nil {
		return nil, err
	}
	req := sip.NewRequest(sip.OPTIONS, sip.Uri{Scheme: "sip", Host: host, Port: port})
	octx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return client.Do(octx, req)
}

func (r *Runner) eslRun(cmds []string) error {
	if r.cfg.ESL == "" {
		return fmt.Errorf("no event socket configured (-esl)")
	}
	c, err := esl.Dial(r.cfg.ESL, r.cfg.ESLPassword, 5*time.Second)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	for _, cmd := range cmds {
		out, err := c.API(cmd, 5*time.Second)
		if err != nil {
			return err
		}
		r.log.Debug("esl", "cmd", cmd, "out", out)
	}
	return nil
}

// mockForget has the mock drop one run's records and routes, once the run has read them.
func (r *Runner) mockForget(key string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := r.mockDo(ctx, http.MethodDelete, "/runs/"+url.PathEscape(key), nil, nil); err != nil {
		r.log.Warn("mock backend kept a finished run's records", "run", key, "error", err)
	}
}

func (r *Runner) mockRoutes(ctx context.Context, key string, routes map[string]scenario.Route) error {
	// A route that carries out REFERs (Require.ReferTo) sends them to the runner's transfer target.
	var via string
	if _, tport, err := net.SplitHostPort(r.cfg.TargetListen); err == nil {
		if host, err := localHostToward(r.cfg.Edge); err == nil {
			via = net.JoinHostPort(host, tport)
		}
	}
	out := make(map[string]scenario.Route, len(routes))
	for k, rt := range routes {
		if rt.Require != nil && rt.Require.ReferTo != "" && rt.Require.ReferVia == "" && via != "" {
			req := *rt.Require
			req.ReferVia = via
			rt.Require = &req
		}
		out[k] = rt
	}
	b, err := yaml.Marshal(out)
	if err != nil {
		return err
	}
	return r.mockDo(ctx, http.MethodPost, "/runs/"+url.PathEscape(key)+"/routes", b, nil)
}

func (r *Runner) mockCalls(ctx context.Context, benchCall string) ([]uas.Call, error) {
	var calls []uas.Call
	err := r.mockDo(ctx, http.MethodGet, "/calls?benchCall="+url.QueryEscape(benchCall), nil, &calls)
	return calls, err
}

func (r *Runner) mockDo(ctx context.Context, method, path string, body []byte, out any) error {
	return r.apiDo(ctx, r.cfg.MockURL, method, path, body, out)
}

// apiDo calls one of the bench's HTTP APIs (the mock backend's, the LiveKit agent's) and decodes its JSON answer.
func (r *Runner) apiDo(ctx context.Context, base, method, path string, body []byte, out any) error {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(base, "/")+path, rd)
	if err != nil {
		return err
	}
	res, err := r.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		return fmt.Errorf("%s %s: %s: %s", method, path, res.Status, strings.TrimSpace(string(b)))
	}
	if out != nil {
		return json.NewDecoder(res.Body).Decode(out)
	}
	return nil
}

// responseHeaders is a response's X- headers and its Reason (the Q.850 cause a refusal carries).
func responseHeaders(res *sip.Response) map[string]string {
	out := map[string]string{}
	for _, h := range res.Headers() {
		if n := strings.ToLower(h.Name()); strings.HasPrefix(n, "x-") || n == "reason" {
			out[n] = h.Value()
		}
	}
	return out
}

func dedupe(fs []float64) []float64 {
	seen := map[float64]bool{}
	var out []float64
	for _, f := range fs {
		if !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}
	return out
}

// WaitReady polls the edge with OPTIONS until it answers 200 or timeout passes.
func (r *Runner) WaitReady(ctx context.Context, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var last error
	for time.Now().Before(deadline) {
		code, err := r.options(ctx)
		if err == nil && code == 200 {
			return nil
		}
		if err == nil {
			err = fmt.Errorf("OPTIONS answered %d", code)
		}
		last = err
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return fmt.Errorf("edge %s not ready after %s: %v", r.cfg.Edge, timeout, last)
}
