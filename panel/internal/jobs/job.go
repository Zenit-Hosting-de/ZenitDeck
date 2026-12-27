package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
)

// State is the state of a job.
type State string

// Job states. Succeeded, Failed and Canceled are final.
const (
	StateQueued    State = "queued"
	StateRunning   State = "running"
	StateSucceeded State = "succeeded"
	StateFailed    State = "failed"
	StateCanceled  State = "canceled"
)

// Final reports whether s is a final state.
func (s State) Final() bool {
	return s == StateSucceeded || s == StateFailed || s == StateCanceled
}

// EventKind is the kind of a job event.
type EventKind string

// Event kinds.
const (
	EventProgress EventKind = "progress"
	EventState    EventKind = "state"
	EventLog      EventKind = "log"
)

// Event is a stored job event.
type Event struct {
	JobID   uuid.UUID
	Seq     int64
	Time    time.Time
	Kind    EventKind
	State   State // set on state events
	Message string
	Percent int // -1 = unknown
	// Result is set by Watch on the final state event (the job result JSON).
	Result json.RawMessage
}

// Record is a job row.
type Record = sqlc.Job

// LeasePolicy decides what happens to a running job whose lease expired
// (the panel instance running it crashed or was killed).
type LeasePolicy string

// Lease policies.
const (
	// LeaseRequeue runs the job again (if attempts < max_attempts). Use it for
	// idempotent work (refreshing state, sending a notification).
	LeaseRequeue LeasePolicy = "requeue"
	// LeaseFail marks the job failed with "outcome unknown". Use it for work
	// that must not be repeated blindly (installing updates, rebooting).
	LeaseFail LeasePolicy = "fail"
)

// HandlerFunc executes a job. The returned result is stored as JSON (nil
// allowed). Return Retryable(err) for transient errors. ctx is canceled when
// the job is canceled (cause ErrCanceled), its lease is lost (ErrLeaseLost), the
// kind timeout passes or the engine shuts down (ErrShutdown).
type HandlerFunc func(ctx context.Context, j *Job) (any, error)

// KindOptions configures a registered job kind.
type KindOptions struct {
	// MaxAttempts is the default for jobs of this kind (0 = config default).
	MaxAttempts int
	// Timeout bounds one attempt (0 = unlimited).
	Timeout time.Duration
	// OnLeaseExpiry is the crash recovery policy (default LeaseRequeue).
	OnLeaseExpiry LeasePolicy
}

// Job is the handle passed to a handler.
type Job struct {
	ID          uuid.UUID
	Kind        string
	Payload     json.RawMessage
	Attempt     int // 1-based
	MaxAttempts int
	CreatedBy   string
	CreatedByID uuid.NullUUID
	TargetKind  string
	TargetID    string
	ParentID    uuid.NullUUID

	e *Engine

	mu           sync.Mutex
	events       int
	truncated    bool
	lastProgress time.Time
}

// Decode unmarshals the payload into v (unknown fields are rejected).
func (j *Job) Decode(v any) error {
	dec := json.NewDecoder(strings.NewReader(string(j.Payload)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("decode %s payload: %w", j.Kind, err)
	}
	return nil
}

// Progress records a progress line (percent 0..100, -1 = unknown). Events are
// stored (up to MaxEventsPerJob), published to watchers and the last one is
// kept on the job row. It never fails the job; storage errors are logged.
func (j *Job) Progress(msg string, percent int) { j.emit(EventProgress, msg, percent) }

// Log records an informational line.
func (j *Job) Log(msg string) { j.emit(EventLog, msg, -1) }

// Logf is Log with formatting.
func (j *Job) Logf(format string, args ...any) { j.emit(EventLog, fmt.Sprintf(format, args...), -1) }

func (j *Job) emit(kind EventKind, msg string, percent int) {
	if percent < -1 || percent > 100 {
		percent = -1
	}
	msg = truncateUTF8(sanitize(msg), j.e.cfg.MaxMessageLength)
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.events >= j.e.cfg.MaxEventsPerJob {
		if !j.truncated {
			j.truncated = true
			j.e.appendEvent(j.ID, EventLog, "", "output truncated: too many events", -1)
		}
		return
	}
	j.events++
	j.e.appendEvent(j.ID, kind, "", msg, percent)
	// Throttle the job row update (list views) to one per second.
	if kind == EventProgress && time.Since(j.lastProgress) >= time.Second {
		j.lastProgress = time.Now()
		j.e.setProgress(j.ID, msg, percent)
	}
}

// sanitize removes control characters (replacing tabs with spaces) and cleans
// invalid UTF-8 and NUL bytes.
func sanitize(s string) string {
	s = textutil.Clean(s, 0)
	return strings.Map(func(r rune) rune {
		if r == '\t' {
			return ' '
		}
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
}

func truncateUTF8(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if len(s) <= n {
		return s
	}
	return textutil.Truncate(s, n) + "…"
}
