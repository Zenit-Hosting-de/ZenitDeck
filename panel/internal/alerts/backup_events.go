package alerts

import (
	"context"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
)

// Backup events (Phase 3 step 3).
//
// panel/internal/backups publishes failed backups, restores and restore
// tests (backups.Publisher). BackupEventSource sits between the gateway's
// EventHub (or another EventSource such as RestartLoopSource) and the
// evaluator: it forwards every upstream event unchanged and adds the
// published backup events as AgentEvents of the failing server, so
// agent_event rules can alert on them. Attributes: job_id, job_name, run_id,
// server_name, trigger, snapshot_id.
//
// Example rule conditions:
//
//	{"agent_event": {"kind": "backup_failed"}}
//	{"agent_event": {"kind": "backup_restore_test_failed"}}

// Kinds published by panel/internal/backups.
const (
	KindBackupFailed            = "backup_failed"
	KindBackupRestoreFailed     = "backup_restore_failed"
	KindBackupRestoreTestFailed = "backup_restore_test_failed"
)

const (
	maxBackupAttrs     = 16
	maxBackupAttrValue = 512
)

// BackupEventSource is an EventSource forwarding an upstream source (may be
// nil) plus published backup events. Run must be started.
type BackupEventSource struct {
	up      EventSource
	pending chan AgentEvent
	out     chan AgentEvent
	now     func() time.Time
	dropped atomic.Uint64
}

// NewBackupEventSource creates the source; buffer bounds both the queue of
// published events and the output channel.
func NewBackupEventSource(up EventSource, buffer int) *BackupEventSource {
	if buffer < 1 {
		buffer = 1
	}
	return &BackupEventSource{up: up, pending: make(chan AgentEvent, buffer), out: make(chan AgentEvent, buffer), now: time.Now}
}

// Events implements EventSource.
func (s *BackupEventSource) Events() <-chan AgentEvent { return s.out }

// Dropped returns the number of published events dropped because the queue
// was full.
func (s *BackupEventSource) Dropped() uint64 { return s.dropped.Load() }

// DroppedCollector exports Dropped as zenitdeck_backup_events_dropped_total
// (read at scrape time).
func (s *BackupEventSource) DroppedCollector() prometheus.Collector {
	return prometheus.NewCounterFunc(prometheus.CounterOpts{Namespace: "zenitdeck", Name: "backup_events_dropped_total",
		Help: "Backup alert events dropped because the event queue was full."}, func() float64 { return float64(s.Dropped()) })
}

// Publish queues a backup event (implements backups.Publisher). It never
// blocks: when the queue is full the event is dropped and counted. Events
// with an invalid kind or without server are ignored.
func (s *BackupEventSource) Publish(serverID uuid.UUID, kind, message string, attrs map[string]string) {
	if serverID == uuid.Nil || !eventKindRe.MatchString(kind) {
		return
	}
	a := make(map[string]string, len(attrs))
	for k, v := range attrs {
		if len(a) >= maxBackupAttrs || k == "" || len(k) > 64 || !utf8.ValidString(k) {
			continue
		}
		ck := sanitize(k, false)
		if ck == "" {
			continue
		}
		a[ck] = truncateRunes(sanitize(v, false), maxBackupAttrValue)
	}
	ev := AgentEvent{ServerID: serverID, Kind: kind, Message: truncateRunes(sanitize(message, false), maxEventMessage), Attributes: a, Time: s.now()}
	select {
	case s.pending <- ev:
	default:
		s.dropped.Add(1)
	}
}

// Run forwards upstream and published events until ctx ends. When the
// upstream channel is closed, published events are still forwarded.
func (s *BackupEventSource) Run(ctx context.Context) {
	var in <-chan AgentEvent
	if s.up != nil {
		in = s.up.Events()
	}
	for {
		var ev AgentEvent
		select {
		case <-ctx.Done():
			return
		case e, ok := <-in:
			if !ok {
				in = nil
				continue
			}
			ev = e
		case e := <-s.pending:
			ev = e
		}
		select {
		case s.out <- ev:
		case <-ctx.Done():
			return
		}
	}
}
