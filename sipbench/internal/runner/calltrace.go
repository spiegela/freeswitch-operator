package runner

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/spiegela/freeswitch-operator/sipbench/internal/netem"
	"github.com/spiegela/freeswitch-operator/sipbench/internal/scenario"
)

// traceListen is where the runner takes the spans the call tracer exports (OTLP/HTTP, protobuf).
// shortcut: fixed, as the tracer runs beside the runner (a sidecar, -otlp-endpoint=http://127.0.0.1:4318/v1/traces);
// make it a flag if the tracer ever runs elsewhere.
const traceListen = "127.0.0.1:4318"

// traceWait is how long after a call the runner waits for its call span: the tracer's -grace, its sweep and its
// export batch, each about a second on the bench.
const traceWait = 20 * time.Second

// CallTrace is what the call tracer's trace of a call said.
type CallTrace struct {
	Outcome    string `json:"outcome"`
	Failed     bool   `json:"failed"`
	Status     string `json:"status,omitempty"`
	AckMissing bool   `json:"ackMissing,omitempty"`
	Invites    int    `json:"invites"`
}

// callTraces keeps the spans the call tracer exported, by trace, and each call span's trace by its Call-ID.
type callTraces struct {
	mu    sync.Mutex
	spans map[string][]*tracepb.Span
	roots map[string]string
}

func newCallTraces() *callTraces {
	return &callTraces{spans: map[string][]*tracepb.Span{}, roots: map[string]string{}}
}

// ServeHTTP takes an OTLP export. ExportTraceServiceRequest and TracesData are the same message on the wire.
func (t *callTraces) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	var td tracepb.TracesData
	if err == nil {
		err = proto.Unmarshal(body, &td)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, rs := range td.ResourceSpans {
		for _, ss := range rs.ScopeSpans {
			for _, s := range ss.Spans {
				id := string(s.TraceId)
				t.spans[id] = append(t.spans[id], s)
				if v := attr(s, "sip.call_id"); s.Name == "call" && v != nil {
					t.roots[v.GetStringValue()] = id
				}
			}
		}
	}
	w.Header().Set("Content-Type", "application/x-protobuf")
}

func attr(s *tracepb.Span, key string) *commonpb.AnyValue {
	for _, a := range s.Attributes {
		if a.Key == key {
			return a.Value
		}
	}
	return nil
}

// summary returns what the trace of the call with this Call-ID says, once its call span is in; nil before.
func (t *callTraces) summary(callID string) *CallTrace {
	t.mu.Lock()
	defer t.mu.Unlock()
	id, ok := t.roots[callID]
	if !ok {
		return nil
	}
	ct := &CallTrace{}
	for _, s := range t.spans[id] {
		switch s.Name {
		case "call":
			ct.Outcome = attr(s, "call.outcome").GetStringValue()
			ct.AckMissing = attr(s, "call.ack_missing").GetBoolValue()
			ct.Failed = s.Status.GetCode() == tracepb.Status_STATUS_CODE_ERROR
			ct.Status = s.Status.GetMessage()
		case "INVITE":
			ct.Invites++
		}
	}
	return ct
}

// wait returns the call's trace once its call span is in, or nil after traceWait.
func (t *callTraces) wait(ctx context.Context, callID string) *CallTrace {
	ctx, cancel := context.WithTimeout(ctx, traceWait)
	defer cancel()
	for {
		if ct := t.summary(callID); ct != nil {
			return ct
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// startTracer dials the call tracer and takes its spans at traceListen, until ctx ends.
func (r *Runner) startTracer(ctx context.Context) error {
	if r.cfg.CallTracer == "" {
		return nil
	}
	hep, err := netem.DialHEP(r.cfg.CallTracer)
	if err != nil {
		return fmt.Errorf("call tracer: %w", err)
	}
	ln, err := net.Listen("tcp", traceListen)
	if err != nil {
		_ = hep.Close()
		return fmt.Errorf("call tracer's spans: %w", err)
	}
	r.hep, r.traces = hep, newCallTraces()
	srv := &http.Server{Handler: r.traces, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	context.AfterFunc(ctx, func() { _ = srv.Close(); _ = hep.Close() })
	return nil
}

// callTraceCheck compares a call's trace with what the scenario expects of it.
func callTraceCheck(got *CallTrace, x scenario.CallTraceExpect) []string {
	if got == nil {
		return []string{"call trace: the call tracer exported no call span for the call"}
	}
	var fs []string
	if got.Outcome != x.Outcome {
		fs = append(fs, fmt.Sprintf("call trace: outcome %q, want %q", got.Outcome, x.Outcome))
	}
	if got.Failed != x.Failed {
		fs = append(fs, fmt.Sprintf("call trace: failed %v (%q), want %v", got.Failed, got.Status, x.Failed))
	}
	if got.AckMissing != x.AckMissing {
		fs = append(fs, fmt.Sprintf("call trace: ack missing %v, want %v", got.AckMissing, x.AckMissing))
	}
	if x.Invites > 0 && got.Invites != x.Invites {
		fs = append(fs, fmt.Sprintf("call trace: %d INVITE spans, want %d", got.Invites, x.Invites))
	}
	return fs
}
