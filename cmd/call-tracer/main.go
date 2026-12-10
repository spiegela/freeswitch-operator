// Command call-tracer builds one OpenTelemetry trace per call out of the SIP messages the edge's components
// capture and LiveKit's webhooks, and sends the traces to an OTLP/HTTP endpoint (Jaeger, Tempo, VictoriaTraces, an
// OpenTelemetry Collector). See docs/call-tracing.md.
//
// It takes HEPv3 over UDP (a KamailioCluster's spec.capture, FreeSWITCH's sofia capture-server) and, optionally,
// LiveKit webhooks at /livekit, checked against the API keys in $LIVEKIT_KEYS ("key: secret" pairs). It serves
// its own metrics at /metrics.
//
// With a CDR sink set it also writes one call detail record per call (docs/cdr.md): to PostgreSQL
// ($CDR_POSTGRES_DSN), a signed webhook (-cdr-webhook-url, $CDR_WEBHOOK_SECRET) or OTLP logs (-cdr-otlp-endpoint).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/spiegela/freeswitch-operator/internal/calltrace"
)

// options are the tracer's flags; secrets come from the environment.
type options struct {
	hepListen, httpListen, otlp, names, header string
	grace, setup, maxAge                       time.Duration
	maxCalls                                   int
	clusters, conversationHeader               string
	cdrWebhook, cdrOTLP                        string
	cdrMigrate                                 bool
}

func main() {
	var o options
	flag.StringVar(&o.hepListen, "hep-listen", ":9060", "UDP address to take HEPv3 on")
	flag.StringVar(&o.httpListen, "http-listen", ":8080", "address to serve /livekit, /metrics and /healthz on")
	flag.StringVar(&o.otlp, "otlp-endpoint", os.Getenv("OTLP_TRACES_ENDPOINT"),
		"OTLP/HTTP traces URL, such as http://collector:4318/v1/traces (default $OTLP_TRACES_ENDPOINT); "+
			"without it, only call detail records")
	flag.StringVar(&o.names, "capture-names", "",
		"service name for each HEP capture ID, as id=name pairs: 1=kamailio,2=freeswitch")
	flag.StringVar(&o.header, "correlation-header", "X-CID",
		"header carrying the Call-ID a call arrived with onto the legs a B2BUA starts for it")
	flag.DurationVar(&o.grace, "grace", time.Minute, "how long after a call ends its trace waits for late events")
	flag.DurationVar(&o.setup, "setup-timeout", 3*time.Minute, "close a call without a final answer after this long idle")
	flag.DurationVar(&o.maxAge, "max-call-age", 4*time.Hour, "close any call this old")
	flag.IntVar(&o.maxCalls, "max-calls", 20000, "calls traced at once; past it the oldest is closed")
	flag.StringVar(&o.clusters, "capture-clusters", "", "the cluster each HEP capture ID belongs to, for the CDRs: "+
		"1=KamailioCluster/proxy,2=FreeswitchCluster/edge")
	flag.StringVar(&o.conversationHeader, "cdr-conversation-header", "",
		"header carrying the backend's own id for a call, kept in its CDR (X-Conversation-ID, say)")
	flag.StringVar(&o.cdrWebhook, "cdr-webhook-url", "",
		"URL to POST each CDR to as JSON, signed with $CDR_WEBHOOK_SECRET")
	flag.StringVar(&o.cdrOTLP, "cdr-otlp-endpoint", "",
		"OTLP/HTTP logs URL to send each CDR to as a log record, such as http://collector:4318/v1/logs")
	flag.BoolVar(&o.cdrMigrate, "cdr-postgres-migrate", true,
		"create or update the cdr table in $CDR_POSTGRES_DSN's database at start")
	flag.Parse()
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(log, o); err != nil {
		log.Error("call-tracer failed", "error", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger, o options) error {
	captureNames, err := parseNames(o.names)
	if err != nil {
		return fmt.Errorf("-capture-names: %w", err)
	}
	clusters, err := parseClusters(o.clusters)
	if err != nil {
		return err
	}
	var verifier *calltrace.LiveKitVerifier
	if s := os.Getenv("LIVEKIT_KEYS"); s != "" {
		keys, err := calltrace.ParseLiveKitKeys(s)
		if err != nil {
			return fmt.Errorf("$LIVEKIT_KEYS: %w", err)
		}
		verifier = &calltrace.LiveKitVerifier{Keys: keys}
	}

	m := calltrace.NewMetrics()
	reg := prometheus.NewRegistry()
	reg.MustRegister(m.Collectors()...)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	cdr, closeSinks, err := cdrWriter(ctx, log, m, o)
	if err != nil {
		return err
	}
	defer closeSinks()
	cfg := calltrace.Config{
		CaptureNames: captureNames, CorrelationHeader: o.header, Grace: o.grace, SetupTimeout: o.setup,
		MaxCallAge: o.maxAge, MaxCalls: o.maxCalls, Clusters: clusters, ConversationHeader: o.conversationHeader,
	}
	if cdr != nil {
		cfg.OnRecord = cdr.Add
	}
	tracker := calltrace.NewTracker(cfg, m, nil)
	var exporter *calltrace.Exporter // nil: traces off, records only
	switch {
	case o.otlp != "":
		exporter = calltrace.NewExporter(o.otlp, log, m)
	case cdr == nil:
		return errors.New("-otlp-endpoint (or $OTLP_TRACES_ENDPOINT) is required without a CDR sink")
	}

	exported := make(chan struct{})
	expCtx, expStop := context.WithCancel(context.Background())
	defer expStop()
	if exporter != nil {
		go func() { exporter.Run(expCtx); close(exported) }()
	} else {
		close(exported)
	}
	written := make(chan struct{})
	if cdr != nil {
		go func() { cdr.Run(expCtx); close(written) }()
	} else {
		close(written)
	}

	conn, err := net.ListenPacket("udp", o.hepListen)
	if err != nil {
		return err
	}
	go func() {
		buf := make([]byte, 65536)
		for {
			n, _, err := conn.ReadFrom(buf)
			if err != nil {
				if ctx.Err() == nil {
					log.Error("reading HEP", "error", err)
				}
				return
			}
			exporter.Export(tracker.HandleHEP(buf[:n]))
		}
	}()

	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	mux.HandleFunc("POST /livekit", func(w http.ResponseWriter, r *http.Request) {
		if verifier == nil {
			http.Error(w, "LiveKit webhooks are off: no $LIVEKIT_KEYS", http.StatusNotFound)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		ev, err := verifier.Verify(r.Header.Get("Authorization"), body)
		if err != nil {
			m.Webhooks.WithLabelValues("rejected").Inc()
			log.Warn("rejected a LiveKit webhook", "error", err, "remote", r.RemoteAddr)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		tracker.HandleLiveKit(ev)
	})
	srv := &http.Server{Addr: o.httpListen, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("HTTP server failed", "error", err)
			stop()
		}
	}()

	log.Info("tracing calls", "hep", o.hepListen, "http", o.httpListen, "otlp", o.otlp, "livekit", verifier != nil,
		"cdr", cdr != nil)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
loop:
	for {
		select {
		case <-tick.C:
			exporter.Export(tracker.Sweep())
		case <-ctx.Done():
			break loop
		}
	}
	_ = conn.Close()
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdown)
	exporter.Export(tracker.Flush())
	expStop()
	<-exported
	<-written
	return nil
}

// cdrWriter returns a writer to the CDR sinks the options and environment set, and a function closing them; no
// writer when none is set.
func cdrWriter(ctx context.Context, log *slog.Logger, m *calltrace.Metrics, o options) (*calltrace.CDRWriter, func(),
	error) {
	var sinks []calltrace.CDRSink
	closeSinks := func() {}
	if dsn := os.Getenv("CDR_POSTGRES_DSN"); dsn != "" {
		pg, err := calltrace.NewPostgresSink(ctx, dsn, o.cdrMigrate)
		if err != nil {
			return nil, nil, fmt.Errorf("CDR PostgreSQL: %w", err)
		}
		sinks, closeSinks = append(sinks, pg), pg.Close
	}
	client := &http.Client{Timeout: 10 * time.Second}
	if o.cdrWebhook != "" {
		secret := os.Getenv("CDR_WEBHOOK_SECRET")
		if secret == "" {
			closeSinks()
			return nil, nil, errors.New("-cdr-webhook-url needs $CDR_WEBHOOK_SECRET to sign the records")
		}
		sinks = append(sinks, &calltrace.WebhookSink{URL: o.cdrWebhook, Secret: []byte(secret), Client: client,
			Now: time.Now})
	}
	if o.cdrOTLP != "" {
		sinks = append(sinks, &calltrace.OTLPLogSink{URL: o.cdrOTLP, Client: client})
	}
	if len(sinks) == 0 {
		return nil, closeSinks, nil
	}
	return calltrace.NewCDRWriter(log, m, sinks...), closeSinks, nil
}

// parseClusters reads id=Kind/name pairs, Kind being KamailioCluster or FreeswitchCluster.
func parseClusters(s string) (map[uint32]calltrace.Cluster, error) {
	pairs, err := parseNames(s)
	if err != nil {
		return nil, fmt.Errorf("-capture-clusters: %w", err)
	}
	out := make(map[uint32]calltrace.Cluster, len(pairs))
	for id, v := range pairs {
		kind, name, ok := strings.Cut(v, "/")
		if !ok || name == "" || (kind != calltrace.KindKamailio && kind != calltrace.KindFreeswitch) {
			return nil, fmt.Errorf("-capture-clusters: want id=KamailioCluster/name or id=FreeswitchCluster/name, got %d=%s",
				id, v)
		}
		out[id] = calltrace.Cluster{Kind: kind, Name: name}
	}
	return out, nil
}

// parseNames reads id=name pairs.
func parseNames(s string) (map[uint32]string, error) {
	out := map[uint32]string{}
	for pair := range strings.SplitSeq(s, ",") {
		if pair = strings.TrimSpace(pair); pair == "" {
			continue
		}
		id, name, ok := strings.Cut(pair, "=")
		n, err := strconv.ParseUint(strings.TrimSpace(id), 10, 32)
		if !ok || err != nil || strings.TrimSpace(name) == "" {
			return nil, fmt.Errorf("want id=name, got %q", pair)
		}
		out[uint32(n)] = strings.TrimSpace(name)
	}
	return out, nil
}
