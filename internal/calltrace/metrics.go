package calltrace

import "github.com/prometheus/client_golang/prometheus"

const resultLabel = "result"

// Metrics are the tracer's own counters, served at /metrics.
type Metrics struct {
	HEPPackets    *prometheus.CounterVec
	SIPMessages   *prometheus.CounterVec
	Webhooks      *prometheus.CounterVec
	Calls         *prometheus.CounterVec
	ActiveCalls   prometheus.Gauge
	AckMissing    prometheus.Counter
	SpansExported prometheus.Counter
	SpansDropped  prometheus.Counter
	ExportErrors  prometheus.Counter
	CDRRecords    prometheus.Counter
	CDRIncomplete prometheus.Counter
	CDRWritten    *prometheus.CounterVec
	CDRFailures   *prometheus.CounterVec
}

// NewMetrics creates the metrics; register them with Collectors.
func NewMetrics() *Metrics {
	return &Metrics{
		HEPPackets: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "call_tracer_hep_packets_total",
			Help: "HEP packets received, by result: sip (a SIP message), other (another payload type), bad (undecodable).",
		}, []string{resultLabel}),
		SIPMessages: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "call_tracer_sip_messages_total",
			Help: "SIP messages, by result: traced (part of a call), untraced (keepalives, registrations, unknown dialogs), bad (unparsable).",
		}, []string{resultLabel}),
		Webhooks: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "call_tracer_webhooks_total",
			Help: "LiveKit webhooks, by result: traced, untraced (no call to attach them to), ignored (an event not traced), rejected (bad signature or body).",
		}, []string{resultLabel}),
		Calls: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "call_tracer_calls_total",
			Help: "Calls traced, by how the trace ended: ended (the call finished), timeout (no final answer, or past the longest call), evicted (too many calls at once), shutdown (the tracer stopped).",
		}, []string{"end"}),
		ActiveCalls: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "call_tracer_active_calls",
			Help: "Calls being traced.",
		}),
		AckMissing: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "call_tracer_ack_missing_total",
			Help: "INVITEs answered with a 2xx that no ACK followed on that hop before the answerer stopped resending it (64*T1) or the call closed.",
		}),
		SpansExported: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "call_tracer_spans_exported_total",
			Help: "Spans the OTLP endpoint accepted.",
		}),
		SpansDropped: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "call_tracer_spans_dropped_total",
			Help: "Spans dropped: the export queue was full, or the endpoint refused them twice.",
		}),
		ExportErrors: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "call_tracer_export_errors_total",
			Help: "Batches the OTLP endpoint refused or didn't answer, after a retry.",
		}),
		CDRRecords: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "call_tracer_cdr_records_total",
			Help: "Call detail records made, one per call closed, when a CDR sink is set.",
		}),
		CDRIncomplete: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "call_tracer_cdr_incomplete_total",
			Help: "Call detail records made with complete false: the call closed on a timeout, eviction or shutdown, or its final response was never seen.",
		}),
		CDRWritten: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "call_tracer_cdr_written_total",
			Help: "Call detail records a sink took, by sink: postgres, webhook, otlp.",
		}, []string{"sink"}),
		CDRFailures: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "call_tracer_cdr_sink_failures_total",
			Help: "Call detail records a sink failed to take after retries, by sink; queue: dropped because the write queue was full.",
		}, []string{"sink"}),
	}
}

// Collectors returns the metrics to register.
func (m *Metrics) Collectors() []prometheus.Collector {
	return []prometheus.Collector{m.HEPPackets, m.SIPMessages, m.Webhooks, m.Calls, m.ActiveCalls, m.AckMissing,
		m.SpansExported, m.SpansDropped, m.ExportErrors, m.CDRRecords, m.CDRIncomplete, m.CDRWritten, m.CDRFailures}
}
