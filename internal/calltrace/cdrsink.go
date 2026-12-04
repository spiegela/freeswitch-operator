package calltrace

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	collectorlogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	"google.golang.org/protobuf/proto"
)

// CDRSink takes call detail records. Writing a record again must leave one copy of it: sinks are keyed by trace_id.
type CDRSink interface {
	Name() string
	Write(ctx context.Context, recs []Record) error
}

// CDRWriter queues records off the tracker's lock and writes them to every sink.
type CDRWriter struct {
	sinks   []CDRSink
	log     *slog.Logger
	metrics *Metrics
	queue   chan Record
	// retryWait is the wait before each retry of a failed write; its length is how many retries there are.
	retryWait []time.Duration
}

// NewCDRWriter returns a writer for these sinks; Run writes what Add queues.
func NewCDRWriter(log *slog.Logger, m *Metrics, sinks ...CDRSink) *CDRWriter {
	return &CDRWriter{sinks: sinks, log: log, metrics: m, queue: make(chan Record, 10000),
		retryWait: []time.Duration{time.Second, 4 * time.Second}}
}

// Add queues a record. It never blocks: when the queue is full the record is dropped and counted.
func (w *CDRWriter) Add(r Record) {
	w.metrics.CDRRecords.Inc()
	if !r.Complete {
		w.metrics.CDRIncomplete.Inc()
	}
	select {
	case w.queue <- r:
	default:
		w.metrics.CDRFailures.WithLabelValues("queue").Inc()
	}
}

// Run writes queued records in batches of up to 100, until ctx ends; then writes what is left.
func (w *CDRWriter) Run(ctx context.Context) {
	for {
		select {
		case r := <-w.queue:
			w.write(w.drain([]Record{r}, 100))
		case <-ctx.Done():
			for batch := w.drain(nil, 100); len(batch) > 0; batch = w.drain(nil, 100) {
				w.write(batch)
			}
			return
		}
	}
}

// drain adds queued records to batch, up to n, without waiting.
func (w *CDRWriter) drain(batch []Record, n int) []Record {
	for len(batch) < n {
		select {
		case r := <-w.queue:
			batch = append(batch, r)
		default:
			return batch
		}
	}
	return batch
}

func (w *CDRWriter) write(batch []Record) {
	for _, s := range w.sinks {
		var err error
		for i := 0; ; i++ {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			err = s.Write(ctx, batch)
			cancel()
			if err == nil || i == len(w.retryWait) {
				break
			}
			time.Sleep(w.retryWait[i])
		}
		if err != nil {
			w.log.Warn("writing call detail records", "sink", s.Name(), "records", len(batch), "error", err)
			w.metrics.CDRFailures.WithLabelValues(s.Name()).Add(float64(len(batch)))
			continue
		}
		w.metrics.CDRWritten.WithLabelValues(s.Name()).Add(float64(len(batch)))
	}
}

//go:embed migrations/*.sql
var migrations embed.FS

// PostgresSink writes records to the cdr table (migrations/0001_cdr.sql), one row per trace_id.
type PostgresSink struct {
	pool *pgxpool.Pool
	// migrate: bring the table up to date before the next write. Write is only called from one goroutine.
	migrate bool
}

// NewPostgresSink returns a sink writing to dsn's database; with migrate, it brings the cdr table up to date before
// its first write. It doesn't connect yet: a database that is down fails writes, not the tracer.
func NewPostgresSink(ctx context.Context, dsn string, migrate bool) (*PostgresSink, error) {
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, err
	}
	return &PostgresSink{pool: pool, migrate: migrate}, nil
}

// MigrateCDR applies the migrations not yet in cdr_migrations, under a lock, so tracers starting together apply
// each once.
func MigrateCDR(ctx context.Context, pool *pgxpool.Pool) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('cdr_migrations'))`); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS cdr_migrations (
		version integer PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return err
	}
	files, err := fs.ReadDir(migrations, "migrations") // in name order
	if err != nil {
		return err
	}
	for _, f := range files {
		num, _, _ := strings.Cut(f.Name(), "_")
		v, err := strconv.Atoi(num)
		if err != nil {
			return fmt.Errorf("migration %s: no version", f.Name())
		}
		var done bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM cdr_migrations WHERE version = $1)`, v).Scan(&done); err != nil {
			return err
		}
		if done {
			continue
		}
		sql, err := migrations.ReadFile("migrations/" + f.Name())
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, string(sql)); err != nil {
			return fmt.Errorf("migration %s: %w", f.Name(), err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO cdr_migrations (version) VALUES ($1)`, v); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// upsertCDR writes a record by trace_id. A complete record already there is not replaced by an incomplete one
// (the same call closed again after a late message, say).
const upsertCDR = `INSERT INTO cdr (trace_id, schema_version, conversation_id, start_time, end_time, caller, callee,
	peer, outcome, sip_status, complete, record)
VALUES ($1, $2, NULLIF($3, ''), $4, $5, $6, $7, NULLIF($8, ''), $9, NULLIF($10, 0), $11, $12)
ON CONFLICT (trace_id) DO UPDATE SET schema_version = EXCLUDED.schema_version,
	conversation_id = EXCLUDED.conversation_id, start_time = EXCLUDED.start_time, end_time = EXCLUDED.end_time,
	caller = EXCLUDED.caller, callee = EXCLUDED.callee, peer = EXCLUDED.peer, outcome = EXCLUDED.outcome,
	sip_status = EXCLUDED.sip_status, complete = EXCLUDED.complete, record = EXCLUDED.record, written_at = now()
WHERE EXCLUDED.complete OR NOT cdr.complete`

// Name is the sink's metrics label.
func (p *PostgresSink) Name() string { return "postgres" }

// Write upserts the records in one round trip.
func (p *PostgresSink) Write(ctx context.Context, recs []Record) error {
	if p.migrate {
		if err := MigrateCDR(ctx, p.pool); err != nil {
			return fmt.Errorf("migrating the cdr table: %w", err)
		}
		p.migrate = false
	}
	var b pgx.Batch
	for _, r := range recs {
		js, err := json.Marshal(r)
		if err != nil {
			return err
		}
		b.Queue(upsertCDR, r.TraceID, r.Version, r.ConversationID, r.Start, r.End, r.Caller, r.Callee, r.Peer,
			r.Outcome, r.SIPStatus, r.Complete, js)
	}
	return p.pool.SendBatch(ctx, &b).Close()
}

// Close closes the pool.
func (p *PostgresSink) Close() { p.pool.Close() }

// WebhookSink posts each record as JSON, signed with HMAC-SHA256 (SignCDR).
type WebhookSink struct {
	URL    string
	Secret []byte
	Client *http.Client
	Now    func() time.Time
}

// SignCDR is the X-CDR-Signature of a webhook body sent at timestamp (Unix seconds, X-CDR-Timestamp): v1= and the
// hex HMAC-SHA256, under the shared secret, of the timestamp, a dot and the body.
func SignCDR(secret []byte, timestamp string, body []byte) string {
	h := hmac.New(sha256.New, secret)
	h.Write([]byte(timestamp + "."))
	h.Write(body)
	return "v1=" + hex.EncodeToString(h.Sum(nil))
}

// Name is the sink's metrics label.
func (s *WebhookSink) Name() string { return "webhook" }

// Write posts the records one at a time; a retry sends them all again, and the receiver keeps one per trace_id.
func (s *WebhookSink) Write(_ context.Context, recs []Record) error {
	var errs []error
	for _, r := range recs {
		body, err := json.Marshal(r)
		if err != nil {
			return err
		}
		ts := strconv.FormatInt(s.Now().Unix(), 10)
		errs = append(errs, post(s.Client, s.URL, body, http.Header{
			"Content-Type": {"application/json"}, "X-CDR-Timestamp": {ts}, "X-CDR-Signature": {SignCDR(s.Secret, ts, body)},
		}))
	}
	return errors.Join(errs...)
}

// OTLPLogSink sends each record as an OTLP log record (event call.cdr, the record's JSON as its body) to an
// OTLP/HTTP logs endpoint.
type OTLPLogSink struct {
	URL    string
	Client *http.Client
}

// Name is the sink's metrics label.
func (s *OTLPLogSink) Name() string { return "otlp" }

// Write sends the records in one request.
func (s *OTLPLogSink) Write(_ context.Context, recs []Record) error {
	body, err := proto.Marshal(CDRLogRequest(recs, time.Now()))
	if err != nil {
		return err
	}
	return post(s.Client, s.URL, body, http.Header{"Content-Type": {"application/x-protobuf"}})
}

// CDRLogRequest builds the OTLP logs request for records, observed at now.
func CDRLogRequest(recs []Record, now time.Time) *collectorlogspb.ExportLogsServiceRequest {
	logs := make([]*logspb.LogRecord, 0, len(recs))
	for _, r := range recs {
		js, _ := json.Marshal(r) // a Record always encodes
		trace, _ := hex.DecodeString(r.TraceID)
		logs = append(logs, &logspb.LogRecord{
			TimeUnixNano: uint64(r.End.UnixNano()), ObservedTimeUnixNano: uint64(now.UnixNano()),
			SeverityNumber: logspb.SeverityNumber_SEVERITY_NUMBER_INFO, SeverityText: "INFO", EventName: "call.cdr",
			TraceId: trace,
			Body:    &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: string(js)}},
			Attributes: attrs([]Attr{{"cdr.version", r.Version}, {"call.outcome", r.Outcome},
				{"cdr.complete", r.Complete}, {"cdr.conversation_id", r.ConversationID}}),
		})
	}
	return &collectorlogspb.ExportLogsServiceRequest{ResourceLogs: []*logspb.ResourceLogs{{
		Resource: &resourcepb.Resource{Attributes: attrs([]Attr{{"service.name", "call-tracer"}})},
		ScopeLogs: []*logspb.ScopeLogs{{
			Scope:      &commonpb.InstrumentationScope{Name: "github.com/spiegela/freeswitch-operator/call-tracer"},
			LogRecords: logs,
		}},
	}}}
}
