package calltrace

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus/testutil"
	collectorlogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	"google.golang.org/protobuf/proto"
)

type fakeSink struct {
	mu    sync.Mutex
	fails int // writes to fail before one succeeds
	got   []Record
}

func (f *fakeSink) Name() string { return "fake" }

func (f *fakeSink) Write(_ context.Context, recs []Record) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fails > 0 {
		f.fails--
		return errors.New("down")
	}
	f.got = append(f.got, recs...)
	return nil
}

func testRecord(id string, complete bool) Record {
	start := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	tid := TraceIDFor(id)
	return Record{Version: CDRVersion, TraceID: hex.EncodeToString(tid[:]), CallIDs: []string{id},
		ConversationID: "conv-" + id, Caller: "+15550199", Callee: "+15550100", Start: start,
		End: start.Add(time.Minute), Outcome: "answered", SIPStatus: 200, Legs: []Leg{{id, 200}},
		Complete: complete, Closed: "ended"}
}

func TestCDRWriter(t *testing.T) {
	m := NewMetrics()
	flaky, down := &fakeSink{fails: 1}, &fakeSink{fails: 99}
	w := NewCDRWriter(slogDiscard(), m, flaky, down)
	w.retryWait = []time.Duration{time.Millisecond}
	w.Add(testRecord("a", true))
	w.Add(testRecord("b", false))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	w.Run(ctx) // writes what is queued, then stops
	if len(flaky.got) != 2 || len(down.got) != 0 {
		t.Errorf("flaky sink got %d, down sink %d", len(flaky.got), len(down.got))
	}
	if testutil.ToFloat64(m.CDRRecords) != 2 || testutil.ToFloat64(m.CDRIncomplete) != 1 ||
		testutil.ToFloat64(m.CDRWritten.WithLabelValues("fake")) != 2 ||
		testutil.ToFloat64(m.CDRFailures.WithLabelValues("fake")) != 2 {
		t.Error("metrics don't count two records, one incomplete, two written and two failed")
	}
	w.queue = make(chan Record) // full
	w.Add(testRecord("c", true))
	if testutil.ToFloat64(m.CDRFailures.WithLabelValues("queue")) != 1 {
		t.Error("a record dropped on a full queue isn't counted")
	}
}

func TestWebhookSink(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Header.Get("X-CDR-Timestamp") != "1764579600" ||
			r.Header.Get("X-CDR-Signature") != SignCDR([]byte("s3cret"), "1764579600", body) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		got = append(got, string(body))
	}))
	defer srv.Close()
	s := &WebhookSink{URL: srv.URL, Secret: []byte("s3cret"), Client: srv.Client(),
		Now: func() time.Time { return time.Unix(1764579600, 0) }}
	if err := s.Write(context.Background(), []Record{testRecord("a", true), testRecord("b", true)}); err != nil {
		t.Fatal(err)
	}
	var r Record
	if len(got) != 2 || json.Unmarshal([]byte(got[0]), &r) != nil || r.CallIDs[0] != "a" {
		t.Errorf("webhook got %v", got)
	}
	s.Secret = []byte("wrong")
	if err := s.Write(context.Background(), []Record{testRecord("a", true)}); err == nil {
		t.Error("a refused post is not an error")
	}
	// A known signature (printf '1764579600.{}' | openssl dgst -sha256 -hmac s3cret), for receivers checking theirs.
	if sig := SignCDR([]byte("s3cret"), "1764579600", []byte(`{}`)); sig !=
		"v1=920477f2ccd477c6b567e47a92f0a7535ee0fb354fe3dbd53b494aad726b9551" {
		t.Errorf("signature %s", sig)
	}
}

func TestOTLPLogSink(t *testing.T) {
	var req collectorlogspb.ExportLogsServiceRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Header.Get("Content-Type") != "application/x-protobuf" || proto.Unmarshal(body, &req) != nil {
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	rec := testRecord("a", true)
	if err := (&OTLPLogSink{URL: srv.URL, Client: srv.Client()}).Write(context.Background(), []Record{rec}); err != nil {
		t.Fatal(err)
	}
	lr := req.ResourceLogs[0].ScopeLogs[0].LogRecords[0]
	var body Record
	if lr.EventName != "call.cdr" || hex.EncodeToString(lr.TraceId) != rec.TraceID ||
		json.Unmarshal([]byte(lr.Body.GetStringValue()), &body) != nil || body.ConversationID != "conv-a" ||
		lr.TimeUnixNano != uint64(rec.End.UnixNano()) {
		t.Errorf("log record: %v", lr)
	}
}

// TestPostgresSink needs a PostgreSQL: CALL_TRACER_TEST_POSTGRES=postgres://user:pass@localhost:5432/db. It
// migrates twice, writes a record twice and an incomplete copy over it, and looks it up by conversation id.
func TestPostgresSink(t *testing.T) {
	dsn := os.Getenv("CALL_TRACER_TEST_POSTGRES")
	if dsn == "" {
		t.Skip("CALL_TRACER_TEST_POSTGRES is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	for _, q := range []string{`DROP TABLE IF EXISTS cdr`, `DROP TABLE IF EXISTS cdr_migrations`} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := MigrateCDR(ctx, pool); err != nil {
		t.Fatal(err)
	}
	s, err := NewPostgresSink(ctx, dsn, true) // its migration, at the first write, finds nothing to do
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rec, other := testRecord("pg-a", true), testRecord("pg-b", false)
	incomplete := rec
	incomplete.Complete, incomplete.Outcome = false, "no_answer"
	for _, batch := range [][]Record{{rec, other}, {rec}, {incomplete}} {
		if err := s.Write(ctx, batch); err != nil {
			t.Fatal(err)
		}
	}
	var n, migrations int
	var outcome string
	var raw []byte
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM cdr`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM cdr_migrations`).Scan(&migrations); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT outcome, record FROM cdr WHERE conversation_id = $1`, "conv-pg-a").
		Scan(&outcome, &raw); err != nil {
		t.Fatal(err)
	}
	var got Record
	if n != 2 || migrations != 1 || outcome != "answered" || json.Unmarshal(raw, &got) != nil || !got.Complete ||
		got.TraceID != rec.TraceID {
		t.Errorf("rows %d, migrations %d, outcome %s, record %s", n, migrations, outcome, raw)
	}
}
