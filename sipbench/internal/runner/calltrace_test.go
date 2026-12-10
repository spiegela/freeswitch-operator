package runner

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/spiegela/freeswitch-operator/sipbench/internal/scenario"
)

func TestCallTraces(t *testing.T) {
	ct := newCallTraces()
	srv := httptest.NewServer(ct)
	defer srv.Close()
	str := func(k, v string) *commonpb.KeyValue {
		return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v}}}
	}
	trace := []byte("0123456789abcdef")
	post := func(spans ...*tracepb.Span) {
		b, _ := proto.Marshal(&tracepb.TracesData{ResourceSpans: []*tracepb.ResourceSpans{
			{ScopeSpans: []*tracepb.ScopeSpans{{Spans: spans}}}}})
		res, err := http.Post(srv.URL+"/v1/traces", "application/x-protobuf", bytes.NewReader(b))
		if err != nil || res.StatusCode != http.StatusOK {
			t.Fatalf("export: %v %v", res, err)
		}
		_ = res.Body.Close()
	}
	// The INVITEs go out first, the call span last, in another export.
	post(&tracepb.Span{TraceId: trace, Name: "INVITE"}, &tracepb.Span{TraceId: trace, Name: "INVITE"},
		&tracepb.Span{TraceId: []byte("another trace..."), Name: "INVITE"})
	if ct.summary("c1") != nil {
		t.Fatal("a summary before the call span")
	}
	post(&tracepb.Span{TraceId: trace, Name: "call",
		Attributes: []*commonpb.KeyValue{str("sip.call_id", "c1"), str("call.outcome", "answered")}})
	got := ct.wait(context.Background(), "c1")
	if got == nil || *got != (CallTrace{Outcome: "answered", Invites: 2}) {
		t.Fatalf("summary: %+v", got)
	}
	if fs := callTraceCheck(got, scenario.CallTraceExpect{Outcome: "answered", Invites: 2}); len(fs) != 0 {
		t.Errorf("failures: %v", fs)
	}
	if fs := callTraceCheck(got, scenario.CallTraceExpect{Outcome: "answered", Failed: true, AckMissing: true}); len(fs) != 2 {
		t.Errorf("failures: %v", fs)
	}
	if fs := callTraceCheck(nil, scenario.CallTraceExpect{Outcome: "answered"}); len(fs) != 1 {
		t.Errorf("failures: %v", fs)
	}
}

func TestCDRCheck(t *testing.T) {
	ms := func(n int64) *int64 { return &n }
	got := &CDR{Outcome: "answered", Hangup: "callee", SIPStatus: 200, SetupMs: ms(5200), TalkMs: ms(1000),
		Complete: true, Legs: []struct {
			CallID    string `json:"call_id"`
			SIPStatus int    `json:"sip_status,omitempty"`
		}{{"a", 200}}}
	ok := scenario.CDRExpect{Outcome: "answered", Hangup: "callee", SIPStatus: 200, Legs: []int{200}, Talked: true,
		MinSetupMs: 5000}
	if fs := cdrCheck(got, ok); len(fs) != 0 {
		t.Errorf("a matching record fails: %v", fs)
	}
	one := 1
	bad := scenario.CDRExpect{Outcome: "busy", SIPStatus: 486, Legs: []int{486}, Incomplete: true, MinSetupMs: 6000,
		Failovers: &one}
	if fs := cdrCheck(got, bad); len(fs) != 8 {
		t.Errorf("findings %v, want one per field", fs)
	}
	if fs := cdrCheck(nil, ok); len(fs) != 1 {
		t.Errorf("no record: %v", fs)
	}
}
