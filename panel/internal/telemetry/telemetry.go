// Package telemetry holds the Prometheus metrics of the panel itself
// (ARCHITECTURE.md 2.4, listener "metrics"). They are registered in a private
// registry that is only served on the dedicated telemetry listener, never on
// the public mux. No label carries agent ids, user names or other request data:
// every label value comes from a fixed set defined in this package or in the
// protocol (action kinds).
package telemetry

import (
	"context"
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

// Label values of zenitdeck_jobs_finished_total{result}: the outcome of one
// attempt of a job handler.
const (
	JobSucceeded = "succeeded"
	JobFailed    = "failed"
	// JobRetried: the attempt failed with a retryable error and the job was
	// queued again.
	JobRetried  = "retried"
	JobCanceled = "canceled"
	// JobLeaseLost: the lease could not be renewed; the outcome was discarded.
	JobLeaseLost = "lease_lost"
	// JobReleased: interrupted by a panel shutdown and released to the queue
	// (lease policy requeue); LeaseFail kinds count as failed.
	JobReleased = "released"
)

// JobResults are all values of zenitdeck_jobs_finished_total{result}.
var JobResults = []string{JobSucceeded, JobFailed, JobRetried, JobCanceled, JobLeaseLost, JobReleased}

// Label values of zenitdeck_jobs_lease_expired_total{action}.
const (
	LeaseExpiredRequeued = "requeued"
	LeaseExpiredFailed   = "failed"
)

// Label values of zenitdeck_alert_notifications_total{result}.
const (
	NotifySent    = "sent"
	NotifyFailed  = "failed"
	NotifyDropped = "dropped"
)

// Label values of zenitdeck_alert_evaluations_total{result}.
const (
	EvalOK    = "ok"
	EvalError = "error"
)

// Label values of zenitdeck_data_stream_open_failures_total{reason}.
const (
	StreamOpenLimit        = "limit"
	StreamOpenTimeout      = "timeout"
	StreamOpenNotConnected = "not_connected"
	StreamOpenRejected     = "rejected"
)

// Rollout statuses of zenitdeck_rollouts_finished_total (final) and
// zenitdeck_rollouts_active (not final).
const (
	RolloutSucceeded       = "succeeded"
	RolloutFailed          = "failed"
	RolloutAborted         = "aborted"
	RolloutPending         = "pending"
	RolloutRunning         = "running"
	RolloutPaused          = "paused"
	RolloutPausedOnFailure = "paused_on_failure"
)

// RolloutFinalStatuses and RolloutActiveStatuses are the label values of the
// rollout metrics.
var (
	RolloutFinalStatuses  = []string{RolloutSucceeded, RolloutFailed, RolloutAborted}
	RolloutActiveStatuses = []string{RolloutPending, RolloutRunning, RolloutPaused, RolloutPausedOnFailure}
)

// Results of zenitdeck_drift_checks_total (one observation of an item on a
// server).
const (
	DriftClean = "clean"
	DriftDrift = "drift"
	DriftError = "error"
)

// Results of zenitdeck_update_refreshes_total and zenitdeck_service_control_total.
const (
	ResultOK    = "ok"
	ResultError = "error"
)

// Results of zenitdeck_update_installs_total (the last_upgrade status).
const (
	InstallSucceeded = "succeeded"
	InstallFailed    = "failed"
	InstallCanceled  = "canceled"
	InstallUnknown   = "unknown"
)

// InstallResults are the label values of zenitdeck_update_installs_total.
var InstallResults = []string{InstallSucceeded, InstallFailed, InstallCanceled, InstallUnknown}

// ServiceOps are the op label values of zenitdeck_service_control_total.
var ServiceOps = []string{"start", "stop", "restart", "reload", "enable", "disable"}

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

	// Job engine (panel/internal/jobs).
	JobsFinished     *prometheus.CounterVec   // kind, result
	JobDuration      *prometheus.HistogramVec // kind
	JobsRunning      prometheus.Gauge
	JobsLeaseExpired *prometheus.CounterVec // action=requeued|failed

	// Alerting (panel/internal/alerts).
	AlertNotifications      *prometheus.CounterVec // channel_kind, result
	AlertEvaluations        *prometheus.CounterVec // result=ok|error
	AlertEvaluationDuration prometheus.Histogram
	AlertLastEvalSuccess    prometheus.Gauge
	AlertsOpen              *prometheus.GaugeVec // state=pending|firing

	// Web terminal and data streams.
	TerminalSessions   *prometheus.CounterVec // reason
	StreamOpenFailures *prometheus.CounterVec // reason

	RolloutsFinished *prometheus.CounterVec // status=succeeded|failed|aborted
	DriftChecks      *prometheus.CounterVec // result=clean|drift|error
	UpdateRefreshes  *prometheus.CounterVec // result=ok|error
	UpdateInstalls   *prometheus.CounterVec // result=succeeded|failed|canceled|unknown
	ServiceControl   *prometheus.CounterVec // op, result=ok|error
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
		JobsFinished: f.counterVec("jobs_finished_total",
			"Finished attempts of job handlers by job kind and result.", "kind", "result"),
		JobDuration: f.histogramVec("job_duration_seconds",
			"Run time of one attempt of a job handler by job kind.",
			[]float64{.05, .1, .25, .5, 1, 2.5, 5, 10, 30, 60, 300, 900, 1800, 3600, 7200, 14400}, "kind"),
		JobsRunning: f.gauge("jobs_running",
			"Job handlers currently running in this panel instance."),
		JobsLeaseExpired: f.counterVec("jobs_lease_expired_total",
			"Running jobs whose lease expired (crashed instance) by recovery action.", "action"),
		AlertNotifications: f.counterVec("alert_notifications_total",
			"Alert notifications by channel kind and result.", "channel_kind", "result"),
		AlertEvaluations: f.counterVec("alert_evaluations_total",
			"Periodic alert rule evaluations by result.", "result"),
		AlertEvaluationDuration: f.histogram("alert_evaluation_duration_seconds",
			"Duration of one periodic alert rule evaluation.",
			[]float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30}),
		AlertLastEvalSuccess: f.gauge("alert_last_evaluation_success_timestamp_seconds",
			"Time (Unix) of the last successful periodic alert evaluation (0 before the first)."),
		AlertsOpen: f.gaugeVec("alerts_open",
			"Open alerts by state after the last evaluation.", "state"),
		TerminalSessions: f.counterVec("terminal_sessions_total",
			"Ended web terminal sessions by end reason.", "reason"),
		StreamOpenFailures: f.counterVec("data_stream_open_failures_total",
			"Data streams (log follow, terminal) that could not be opened by reason.", "reason"),
		RolloutsFinished: f.counterVec("rollouts_finished_total",
			"Rollouts that reached a final status (succeeded, failed, aborted) in this panel instance.", "status"),
		DriftChecks: f.counterVec("drift_checks_total",
			"Drift observations of one configuration item on one server by result.", "result"),
		UpdateRefreshes: f.counterVec("update_refreshes_total",
			"Attempts of updates.refresh jobs (package metadata and reboot status) by result.", "result"),
		UpdateInstalls: f.counterVec("update_installs_total",
			"Finished update installations (updates.install) by outcome.", "result"),
		ServiceControl: f.counterVec("service_control_total",
			"Systemd unit control actions (ControlUnit) by operation and result.", "op", "result"),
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
	for _, a := range []string{LeaseExpiredRequeued, LeaseExpiredFailed} {
		m.JobsLeaseExpired.WithLabelValues(a)
	}
	for _, r := range []string{EvalOK, EvalError} {
		m.AlertEvaluations.WithLabelValues(r)
	}
	for _, s := range []string{"pending", "firing"} {
		m.AlertsOpen.WithLabelValues(s)
	}
	for _, r := range []string{StreamOpenLimit, StreamOpenTimeout, StreamOpenNotConnected, StreamOpenRejected} {
		m.StreamOpenFailures.WithLabelValues(r)
	}
	for _, s := range RolloutFinalStatuses {
		m.RolloutsFinished.WithLabelValues(s)
	}
	for _, r := range []string{DriftClean, DriftDrift, DriftError} {
		m.DriftChecks.WithLabelValues(r)
	}
	for _, r := range []string{ResultOK, ResultError} {
		m.UpdateRefreshes.WithLabelValues(r)
		for _, op := range ServiceOps {
			m.ServiceControl.WithLabelValues(op, r)
		}
	}
	for _, r := range InstallResults {
		m.UpdateInstalls.WithLabelValues(r)
	}
	return m
}

// RegisterJobKinds pre-creates the job series of the registered kinds
// (zenitdeck_jobs_finished_total for every result, the duration histogram).
func (m *Metrics) RegisterJobKinds(kinds []string) {
	for _, k := range kinds {
		for _, r := range JobResults {
			m.JobsFinished.WithLabelValues(k, r)
		}
		m.JobDuration.WithLabelValues(k)
	}
}

// QueuedJobsFunc returns the number of queued jobs per kind. It is called
// once per scrape with a short timeout.
type QueuedJobsFunc func(ctx context.Context) (map[string]int64, error)

// RegisterJobQueue exports zenitdeck_jobs_queued{kind}, read once per scrape
// with timeout; kinds lists the label values always exported (0 when none is
// queued). A failed read exports nothing (and counts no error series).
func (m *Metrics) RegisterJobQueue(kinds []string, timeout time.Duration, fn QueuedJobsFunc) {
	m.registry.MustRegister(&queuedCollector{kinds: kinds, timeout: timeout, fn: fn,
		desc: prometheus.NewDesc(prometheus.BuildFQName(namespace, "", "jobs_queued"),
			"Queued jobs (all panel instances) by job kind, read once per scrape.", []string{"kind"}, nil)})
}

type queuedCollector struct {
	kinds   []string
	timeout time.Duration
	fn      QueuedJobsFunc
	desc    *prometheus.Desc
}

func (c *queuedCollector) Describe(ch chan<- *prometheus.Desc) { ch <- c.desc }

func (c *queuedCollector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()
	counts, err := c.fn(ctx)
	if err != nil {
		return
	}
	for _, k := range c.kinds {
		ch <- prometheus.MustNewConstMetric(c.desc, prometheus.GaugeValue, float64(counts[k]), k)
	}
}

// CountsFunc returns counts by label value (one database query per scrape).
type CountsFunc func(ctx context.Context) (map[string]int64, error)

// RegisterRolloutsActive exports zenitdeck_rollouts_active{status}: the
// workflows (all panel instances) in a non-final status, read once per scrape
// with timeout. Every status in RolloutActiveStatuses is exported (0 when
// absent); a failed query exports nothing for that scrape.
func (m *Metrics) RegisterRolloutsActive(timeout time.Duration, fn CountsFunc) {
	m.registry.MustRegister(&countsCollector{labels: RolloutActiveStatuses, timeout: timeout, fn: fn,
		desc: prometheus.NewDesc(prometheus.BuildFQName(namespace, "", "rollouts_active"),
			"Rollouts that are not final (all panel instances) by status, read once per scrape.", []string{"status"}, nil)})
}

// RegisterSecurityUpdatesPending exports
// zenitdeck_servers_security_updates_pending: the servers whose last update
// refresh reported at least one pending security update, read once per
// scrape with timeout.
func (m *Metrics) RegisterSecurityUpdatesPending(timeout time.Duration, fn func(ctx context.Context) (int64, error)) {
	m.registry.MustRegister(&countsCollector{timeout: timeout,
		fn: func(ctx context.Context) (map[string]int64, error) {
			n, err := fn(ctx)
			return map[string]int64{"": n}, err
		},
		desc: prometheus.NewDesc(prometheus.BuildFQName(namespace, "", "servers_security_updates_pending"),
			"Servers with at least one pending security update (last refresh), read once per scrape.", nil, nil)})
}

// RegisterServersRegistered exports zenitdeck_servers_registered: the number
// of registered servers (all panel instances), read once per scrape with
// timeout. A failed query exports nothing for that scrape.
func (m *Metrics) RegisterServersRegistered(timeout time.Duration, fn func(ctx context.Context) (int64, error)) {
	m.registerCount("servers_registered",
		"Registered servers (all panel instances), read once per scrape.", timeout, fn)
}

// RegisterK8sClustersRegistered exports zenitdeck_k8s_clusters_registered:
// the number of registered Kubernetes clusters (all panel instances), read
// once per scrape with timeout. A failed query exports nothing for that
// scrape.
func (m *Metrics) RegisterK8sClustersRegistered(timeout time.Duration, fn func(ctx context.Context) (int64, error)) {
	m.registerCount("k8s_clusters_registered",
		"Registered Kubernetes clusters (all panel instances), read once per scrape.", timeout, fn)
}

// RegisterRegisteredCounts exports zenitdeck_servers_registered and
// zenitdeck_k8s_clusters_registered from pool, each read once per scrape with
// timeout. A failed query exports nothing for that scrape instead of reporting 0.
func (m *Metrics) RegisterRegisteredCounts(timeout time.Duration, pool *pgxpool.Pool) {
	if pool == nil {
		return
	}
	queryCount := func(query string) func(context.Context) (int64, error) {
		return func(ctx context.Context) (int64, error) {
			var n int64
			if err := pool.QueryRow(ctx, query).Scan(&n); err != nil {
				return 0, err
			}
			return n, nil
		}
	}
	m.RegisterServersRegistered(timeout, queryCount("SELECT count(*)::bigint FROM servers"))
	m.RegisterK8sClustersRegistered(timeout, queryCount("SELECT count(*)::bigint FROM k8s_clusters"))
}

func (m *Metrics) registerCount(name, help string, timeout time.Duration, fn func(ctx context.Context) (int64, error)) {
	m.registry.MustRegister(&countsCollector{timeout: timeout,
		fn: func(ctx context.Context) (map[string]int64, error) {
			n, err := fn(ctx)
			return map[string]int64{"": n}, err
		},
		desc: prometheus.NewDesc(prometheus.BuildFQName(namespace, "", name), help, nil, nil)})
}

// countsCollector exports a gauge per label value (labels nil: one unlabeled
// gauge from the "" entry).
type countsCollector struct {
	labels  []string
	timeout time.Duration
	fn      CountsFunc
	desc    *prometheus.Desc
}

func (c *countsCollector) Describe(ch chan<- *prometheus.Desc) { ch <- c.desc }

func (c *countsCollector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()
	counts, err := c.fn(ctx)
	if err != nil {
		return
	}
	if c.labels == nil {
		ch <- prometheus.MustNewConstMetric(c.desc, prometheus.GaugeValue, float64(counts[""]))
		return
	}
	for _, l := range c.labels {
		ch <- prometheus.MustNewConstMetric(c.desc, prometheus.GaugeValue, float64(counts[l]), l)
	}
}

// RegisterAlertNotifyQueue exports zenitdeck_alert_notify_queue_length.
func (m *Metrics) RegisterAlertNotifyQueue(length func() int) {
	m.registry.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{Namespace: namespace, Name: "alert_notify_queue_length",
		Help: "Alert notifications waiting in the delivery queue."}, func() float64 { return float64(length()) }))
}

// RegisterTerminal exports zenitdeck_terminal_sessions_active and
// zenitdeck_terminal_tickets_outstanding.
func (m *Metrics) RegisterTerminal(active, tickets func() int) {
	m.registry.MustRegister(
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{Namespace: namespace, Name: "terminal_sessions_active",
			Help: "Open web terminal sessions."}, func() float64 { return float64(active()) }),
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{Namespace: namespace, Name: "terminal_tickets_outstanding",
			Help: "Issued web terminal tickets not yet redeemed or expired."}, func() float64 { return float64(tickets()) }),
	)
}

// RegisterStreams exports zenitdeck_data_streams{state=pending|active}.
func (m *Metrics) RegisterStreams(counts func() (pending, active int)) {
	m.registry.MustRegister(&streamsCollector{counts: counts,
		desc: prometheus.NewDesc(prometheus.BuildFQName(namespace, "", "data_streams"),
			"Agent data streams (log follow, terminal) by state.", []string{"state"}, nil)})
}

type streamsCollector struct {
	counts func() (int, int)
	desc   *prometheus.Desc
}

func (c *streamsCollector) Describe(ch chan<- *prometheus.Desc) { ch <- c.desc }

func (c *streamsCollector) Collect(ch chan<- prometheus.Metric) {
	p, a := c.counts()
	ch <- prometheus.MustNewConstMetric(c.desc, prometheus.GaugeValue, float64(p), "pending")
	ch <- prometheus.MustNewConstMetric(c.desc, prometheus.GaugeValue, float64(a), "active")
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
