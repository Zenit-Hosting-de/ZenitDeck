package backups

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
)

// Prometheus series of the backup subsystem (served on the telemetry
// listener, ARCHITECTURE.md 2.4). Label values are fixed and every series is
// pre-initialized to 0, so alert expressions like increase(...[1h]) > 0 work
// from the first scrape:
//
//	zenitdeck_backup_runs_finished_total{kind,result}
//	  kind backup|restore|restore_test, result succeeded|failed|canceled
//	zenitdeck_backup_scheduled_skipped_total{kind}
//	  a scheduled activation queued nothing on a server (a run of the same
//	  kind is still active there, or the job's servers could not be resolved)
//	zenitdeck_backup_scheduler_ticks_total{result}       result ok|error
//	zenitdeck_backup_scheduler_job_errors_total{kind}    a single job failed in a tick
//	zenitdeck_backup_scheduler_last_success_timestamp_seconds
//	zenitdeck_backup_jobs_overdue                        (read at scrape time)
//
// zenitdeck_backup_events_dropped_total is exported by the server from
// alerts.BackupEventSource.Dropped.

const metricsNamespace = "zenitdeck"

// Metric label values.
const (
	TickOK    = "ok"
	TickError = "error"
)

var (
	runKinds    = []string{RunBackup, RunRestore, RunRestoreTest}
	runStatuses = []string{StatusSucceeded, StatusFailed, StatusCanceled}
)

// Metrics holds the counters updated by the Service. A nil *Metrics is
// valid and records nothing.
type Metrics struct {
	runsFinished     *prometheus.CounterVec
	scheduledSkipped *prometheus.CounterVec
	ticks            *prometheus.CounterVec
	jobErrors        *prometheus.CounterVec
	lastSuccess      prometheus.Gauge
}

// NewMetrics creates the metrics (not registered; see Collectors).
func NewMetrics() *Metrics {
	m := &Metrics{
		runsFinished: prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: metricsNamespace, Name: "backup_runs_finished_total",
			Help: "Finished backup runs by kind (backup, restore, restore_test) and result (succeeded, failed, canceled)."}, []string{"kind", "result"}),
		scheduledSkipped: prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: metricsNamespace, Name: "backup_scheduled_skipped_total",
			Help: "Scheduled backup activations that queued no run on a server (previous run still active or servers unresolvable), by kind."}, []string{"kind"}),
		ticks: prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: metricsNamespace, Name: "backup_scheduler_ticks_total",
			Help: "Backup scheduler ticks by result (ok, error)."}, []string{"result"}),
		jobErrors: prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: metricsNamespace, Name: "backup_scheduler_job_errors_total",
			Help: "Scheduled activations of a single backup job that failed in a scheduler tick (the job's next time is still advanced), by kind."}, []string{"kind"}),
		lastSuccess: prometheus.NewGauge(prometheus.GaugeOpts{Namespace: metricsNamespace, Name: "backup_scheduler_last_success_timestamp_seconds",
			Help: "Unix time of the last backup scheduler tick that completed without error."}),
	}
	for _, k := range runKinds {
		for _, st := range runStatuses {
			m.runsFinished.WithLabelValues(k, st)
		}
		m.jobErrors.WithLabelValues(k)
	}
	for _, k := range []string{RunBackup, RunRestoreTest} {
		m.scheduledSkipped.WithLabelValues(k)
	}
	m.ticks.WithLabelValues(TickOK)
	m.ticks.WithLabelValues(TickError)
	return m
}

// Collectors returns the collectors to register.
func (m *Metrics) Collectors() []prometheus.Collector {
	return []prometheus.Collector{m.runsFinished, m.scheduledSkipped, m.ticks, m.jobErrors, m.lastSuccess}
}

func (m *Metrics) runFinished(kind, status string) {
	if m == nil {
		return
	}
	m.runsFinished.WithLabelValues(kind, status).Inc()
}

func (m *Metrics) skipped(kind string) {
	if m == nil {
		return
	}
	m.scheduledSkipped.WithLabelValues(kind).Inc()
}

func (m *Metrics) jobError(kind string) {
	if m == nil {
		return
	}
	m.jobErrors.WithLabelValues(kind).Inc()
}

func (m *Metrics) tick(err error, now time.Time) {
	if m == nil {
		return
	}
	if err != nil {
		m.ticks.WithLabelValues(TickError).Inc()
		return
	}
	m.ticks.WithLabelValues(TickOK).Inc()
	m.lastSuccess.Set(float64(now.Unix()))
}

// OverdueCollector returns the gauge zenitdeck_backup_jobs_overdue: the
// enabled scheduled jobs whose last successful backup (or, without one, their
// creation) is older than backups.overdue_factor times their schedule
// interval. The database is read at scrape time, bounded by timeout; on an
// error the series is omitted from the scrape and the error logged.
func (s *Service) OverdueCollector(timeout time.Duration) prometheus.Collector {
	return &overdueCollector{s: s, timeout: timeout,
		desc: prometheus.NewDesc(metricsNamespace+"_backup_jobs_overdue",
			"Enabled scheduled backup jobs whose last successful backup is older than backups.overdue_factor times their schedule interval.", nil, nil)}
}

type overdueCollector struct {
	s       *Service
	timeout time.Duration
	desc    *prometheus.Desc
}

func (c *overdueCollector) Describe(ch chan<- *prometheus.Desc) { ch <- c.desc }

func (c *overdueCollector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()
	n, err := c.s.OverdueJobs(ctx)
	if err != nil {
		c.s.log.Warn("backups: overdue jobs metric", "err", err)
		return
	}
	ch <- prometheus.MustNewConstMetric(c.desc, prometheus.GaugeValue, float64(n))
}

// OverdueJobs counts the enabled scheduled jobs whose last successful
// backup is older than backups.overdue_factor times their schedule interval
// (the gap between the first two activations after that backup).
func (s *Service) OverdueJobs(ctx context.Context) (int, error) {
	rows, err := s.q.ListScheduledBackupJobsLastSuccess(ctx)
	if err != nil {
		return 0, err
	}
	now := s.now()
	n := 0
	for _, r := range rows {
		if jobOverdue(r, now, s.cfg.OverdueFactor) {
			n++
		}
	}
	return n, nil
}

func jobOverdue(r sqlc.ListScheduledBackupJobsLastSuccessRow, now time.Time, factor float64) bool {
	p, err := ParseSchedule(r.Schedule)
	if err != nil {
		return false
	}
	loc, err := time.LoadLocation(r.Timezone)
	if err != nil {
		return false
	}
	first := p.Next(r.LastSuccessAt, loc)
	if first.IsZero() {
		return false
	}
	second := p.Next(first, loc)
	if second.IsZero() {
		return false
	}
	interval := second.Sub(first)
	return now.Sub(r.LastSuccessAt) > time.Duration(factor*float64(interval))
}
