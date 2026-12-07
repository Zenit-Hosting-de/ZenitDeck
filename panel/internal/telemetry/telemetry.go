// Package telemetry holds the Prometheus metrics of the panel itself
// (ARCHITECTURE.md 2.4, listener "metrics"). They are registered in a private
// registry that is only served on the dedicated telemetry listener, never on
// the public mux. No label carries agent ids, user names or other request data:
// every label value comes from a fixed set defined in this package or in the
// protocol (action kinds).
package telemetry

import (
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const namespace = "zenitdeck"

// Label values of zenitdeck_agent_disconnects_total{reason}.
const (
	DisconnectHeartbeatTimeout = "heartbeat_timeout"
	DisconnectReplaced         = "replaced"
	DisconnectStreamClosed     = "stream_closed"
	DisconnectShutdown         = "shutdown"
	DisconnectRevoked          = "revoked"
	DisconnectPanic            = "panic"
	// DisconnectCertExpired: the client certificate of the stream passed
	// its NotAfter while connected.
	DisconnectCertExpired = "cert_expired"
)

// Label values of zenitdeck_agent_connections_rejected_total{reason}.
const (
	RejectCertificate     = "certificate"
	RejectUnsupportedKind = "unsupported_kind"
	RejectNoHello         = "no_hello"
	RejectInvalidHello    = "invalid_hello"
	RejectServerDeleted   = "server_deleted"
	RejectShutdown        = "shutdown"
	RejectInternal        = "internal"
)

// Label values of zenitdeck_metrics_batches_rejected_total{reason} and
// zenitdeck_metrics_batches_total{result}.
const (
	BatchAccepted    = "accepted"
	BatchTooLarge    = "too_large"
	BatchRateLimited = "rate_limited"
	BatchDBError     = "db_error"
	// BatchError is the zenitdeck_metrics_batches_total result for db_error.
	BatchError = "error"
)

// Label values of zenitdeck_enroll_registrations_total{result}.
const (
	EnrollOK           = "ok"
	EnrollInvalidToken = "invalid_token"
	EnrollInvalidCSR   = "invalid_csr"
	EnrollRateLimited  = "rate_limited"
	EnrollError        = "error"
)

// Label values of zenitdeck_agent_cert_renewals_total{result}.
const (
	RenewalIssued      = "issued"
	RenewalNotDue      = "not_due"
	RenewalKeyMismatch = "key_mismatch"
	RenewalTooFrequent = "too_frequent"
	RenewalInvalidCSR  = "invalid_csr"
	RenewalError       = "error"
)

// Label values of zenitdeck_agent_db_errors_total{op}: failed database calls
// of the agent gateway.
const (
	DBOpOnline    = "online"
	DBOpOffline   = "offline"
	DBOpTouch     = "touch"
	DBOpInventory = "inventory"
	DBOpRetire    = "retire"
	DBOpEvent     = "event"
)

// Label values of zenitdeck_agent_messages_dropped_total{kind}: agent
// messages the gateway dropped without touching the database because they
// arrived faster than allowed (agent.*_min_interval, agent event budget).
const (
	DropInventory          = "inventory"
	DropCertificateRequest = "certificate_request"
	DropEvent              = "event"
)

// Label values of zenitdeck_certificate_not_after_timestamp_seconds{cert}.
const (
	CertPublicTLS    = "public_tls"
	CertInternalCA   = "internal_ca"
	CertAgentGateway = "agent_gateway"
)

// Metrics are the panel's own metrics.
type Metrics struct {
	registry *prometheus.Registry

	AgentsConnected          prometheus.Gauge
	AgentConnections         *prometheus.CounterVec // result=accepted|rejected
	AgentConnectionsRejected *prometheus.CounterVec // reason
	AgentDisconnects         *prometheus.CounterVec // reason
	AgentHeartbeatTimeouts   prometheus.Counter
	AgentCertRenewals        *prometheus.CounterVec // result
	Actions                  *prometheus.CounterVec // kind, result

	MetricsSamples         *prometheus.CounterVec // result=accepted|rejected
	MetricSamplesRejected  prometheus.Counter
	MetricsBatches         *prometheus.CounterVec // result=accepted|rate_limited|too_large|error
	MetricsBatchesRejected *prometheus.CounterVec // reason=too_large|rate_limited|db_error
	IngestDuration         prometheus.Histogram

	EnrollRegistrations *prometheus.CounterVec // result

	AgentDBErrors        *prometheus.CounterVec // op
	AgentMessagesDropped *prometheus.CounterVec // kind
	AgentConnectionsOpen prometheus.Gauge
	AuditWriteFailures   prometheus.Counter
	TLSReloadErrors      prometheus.Counter
	CertificateNotAfter  *prometheus.GaugeVec // cert

	RPCRequests *prometheus.CounterVec   // procedure, code
	RPCDuration *prometheus.HistogramVec // procedure
}

// ProcedureOther is the procedure label of requests to unknown procedures
// (the label set stays bounded whatever clients send).
const ProcedureOther = "other"

// New creates the metrics in a fresh registry that also contains the Go
// runtime and process collectors.
func New() *Metrics {
	r := prometheus.NewRegistry()
	r.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	f := factory{r}
	m := &Metrics{
		registry: r,
		AgentsConnected: f.gauge("agents_connected",
			"Number of agents with an open control stream."),
		AgentConnections: f.counterVec("agent_connections_total",
			"Agent control stream attempts by result.", "result"),
		AgentConnectionsRejected: f.counterVec("agent_connections_rejected_total",
			"Rejected agent control streams by reason.", "reason"),
		AgentDisconnects: f.counterVec("agent_disconnects_total",
			"Closed agent control streams by reason.", "reason"),
		AgentHeartbeatTimeouts: f.counter("agent_heartbeat_timeouts_total",
			"Agent control streams closed because heartbeats were missed."),
		AgentCertRenewals: f.counterVec("agent_cert_renewals_total",
			"Agent certificate renewal requests by result.", "result"),
		Actions: f.counterVec("actions_total",
			"Signed actions sent to agents by action kind and result.", "kind", "result"),
		MetricsSamples: f.counterVec("metrics_samples_total",
			"Metric samples received from agents by result.", "result"),
		MetricSamplesRejected: f.counter("metric_samples_rejected_total",
			"Metric samples received from agents that were not stored."),
		MetricsBatches: f.counterVec("metrics_batches_total",
			"Metric batches received from agents by result.", "result"),
		MetricsBatchesRejected: f.counterVec("metrics_batches_rejected_total",
			"Metric batches rejected as a whole by reason.", "reason"),
		IngestDuration: f.histogram("metrics_ingest_duration_seconds",
			"Time to validate and store one metric batch.",
			[]float64{.001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10}),
		EnrollRegistrations: f.counterVec("enroll_registrations_total",
			"Agent registration attempts by result.", "result"),
		AgentDBErrors: f.counterVec("agent_db_errors_total",
			"Failed database calls of the agent gateway by operation.", "op"),
		AgentMessagesDropped: f.counterVec("agent_messages_dropped_total",
			"Agent messages dropped by the gateway without a database call because they arrived too often.", "kind"),
		AgentConnectionsOpen: f.gauge("agent_tcp_connections",
			"Open TCP connections on the agent listener (handshakes included)."),
		AuditWriteFailures: f.counter("audit_write_failures_total",
			"Audit entries that could not be written."),
		TLSReloadErrors: f.counter("tls_reload_errors_total",
			"Failed reloads of the configured public TLS certificate (the previous certificate stays in use)."),
		CertificateNotAfter: f.gaugeVec("certificate_not_after_timestamp_seconds",
			"Expiry (Unix time) of the certificates the panel serves or signs with.", "cert"),
		RPCRequests: f.counterVec("rpc_requests_total",
			"Connect API requests (unary calls and streams) by procedure and status code.", "procedure", "code"),
		RPCDuration: f.histogramVec("rpc_duration_seconds",
			"Duration of Connect API requests (streams: until they end) by procedure.",
			[]float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30, 60, 300, 3600}, "procedure"),
	}
	// Pre-create the documented label values so that they are exported as 0
	// before the first event (rate() and alerts need the series to exist).
	for _, r := range []string{"accepted", "rejected"} {
		m.AgentConnections.WithLabelValues(r)
		m.MetricsSamples.WithLabelValues(r)
	}
	for _, r := range []string{DisconnectHeartbeatTimeout, DisconnectReplaced, DisconnectStreamClosed, DisconnectShutdown, DisconnectCertExpired} {
		m.AgentDisconnects.WithLabelValues(r)
	}
	for _, r := range []string{BatchTooLarge, BatchRateLimited, BatchDBError} {
		m.MetricsBatchesRejected.WithLabelValues(r)
	}
	for _, r := range []string{BatchAccepted, BatchRateLimited, BatchTooLarge, BatchError} {
		m.MetricsBatches.WithLabelValues(r)
	}
	for _, r := range []string{EnrollOK, EnrollInvalidToken, EnrollInvalidCSR, EnrollRateLimited, EnrollError} {
		m.EnrollRegistrations.WithLabelValues(r)
	}
	for _, r := range []string{RenewalIssued, RenewalNotDue, RenewalKeyMismatch, RenewalTooFrequent, RenewalInvalidCSR, RenewalError} {
		m.AgentCertRenewals.WithLabelValues(r)
	}
	for _, op := range []string{DBOpOnline, DBOpOffline, DBOpTouch, DBOpInventory, DBOpRetire, DBOpEvent} {
		m.AgentDBErrors.WithLabelValues(op)
	}
	for _, k := range []string{DropInventory, DropCertificateRequest, DropEvent} {
		m.AgentMessagesDropped.WithLabelValues(k)
	}
	return m
}

// SetCertificateExpiry exports the expiry of a certificate
// (zenitdeck_certificate_not_after_timestamp_seconds{cert}).
func (m *Metrics) SetCertificateExpiry(cert string, notAfter time.Time) {
	m.CertificateNotAfter.WithLabelValues(cert).Set(float64(notAfter.Unix()))
}

// SetBuildInfo exports zenitdeck_build_info{version,commit} = 1.
func (m *Metrics) SetBuildInfo(version, commit string) {
	g := prometheus.NewGaugeVec(prometheus.GaugeOpts{Namespace: namespace, Name: "build_info",
		Help: "Version and commit of the running panel (always 1)."}, []string{"version", "commit"})
	m.registry.MustRegister(g)
	g.WithLabelValues(version, commit).Set(1)
}

// RegisterDBPool exports the statistics of the database pool, read once per
// scrape.
func (m *Metrics) RegisterDBPool(stat func() *pgxpool.Stat) {
	m.registry.MustRegister(newPoolCollector(stat))
}

// Discard returns m, or a fresh unexported set when m is nil, so that
// components can record unconditionally.
func Discard(m *Metrics) *Metrics {
	if m == nil {
		return New()
	}
	return m
}

// Registry returns the private registry (tests and additional collectors).
func (m *Metrics) Registry() *prometheus.Registry { return m.registry }

// WatchSource is implemented by *metrics.Hub.
type WatchSource interface {
	Subscribers() int
	DroppedTotal() uint64
}

// RegisterWatch exports the live metric subscriptions of hub as
// zenitdeck_metrics_watch_subscribers and zenitdeck_metrics_watch_dropped_total.
func (m *Metrics) RegisterWatch(hub WatchSource) {
	m.registry.MustRegister(
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{Namespace: namespace, Name: "metrics_watch_subscribers",
			Help: "Open live metric subscriptions (WatchLatest streams)."},
			func() float64 { return float64(hub.Subscribers()) }),
		prometheus.NewCounterFunc(prometheus.CounterOpts{Namespace: namespace, Name: "metrics_watch_dropped_total",
			Help: "Live metric updates dropped because a subscriber could not keep up."},
			func() float64 { return float64(hub.DroppedTotal()) }),
	)
}

// Handler serves the registry in the Prometheus exposition format. Only GET
// /metrics is answered.
func (m *Metrics) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{
		Registry:          m.registry,
		Timeout:           10 * time.Second,
		EnableOpenMetrics: false,
	}))
	return mux
}

// ObserveDuration records the time since start in h.
func ObserveDuration(h prometheus.Observer, start time.Time) {
	h.Observe(time.Since(start).Seconds())
}

type factory struct{ r *prometheus.Registry }

func (f factory) gauge(name, help string) prometheus.Gauge {
	g := prometheus.NewGauge(prometheus.GaugeOpts{Namespace: namespace, Name: name, Help: help})
	f.r.MustRegister(g)
	return g
}

func (f factory) gaugeVec(name, help string, labels ...string) *prometheus.GaugeVec {
	g := prometheus.NewGaugeVec(prometheus.GaugeOpts{Namespace: namespace, Name: name, Help: help}, labels)
	f.r.MustRegister(g)
	return g
}

func (f factory) counter(name, help string) prometheus.Counter {
	c := prometheus.NewCounter(prometheus.CounterOpts{Namespace: namespace, Name: name, Help: help})
	f.r.MustRegister(c)
	return c
}

func (f factory) counterVec(name, help string, labels ...string) *prometheus.CounterVec {
	c := prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: namespace, Name: name, Help: help}, labels)
	f.r.MustRegister(c)
	return c
}

func (f factory) histogramVec(name, help string, buckets []float64, labels ...string) *prometheus.HistogramVec {
	h := prometheus.NewHistogramVec(prometheus.HistogramOpts{Namespace: namespace, Name: name, Help: help, Buckets: buckets}, labels)
	f.r.MustRegister(h)
	return h
}

func (f factory) histogram(name, help string, buckets []float64) prometheus.Histogram {
	h := prometheus.NewHistogram(prometheus.HistogramOpts{Namespace: namespace, Name: name, Help: help, Buckets: buckets})
	f.r.MustRegister(h)
	return h
}
