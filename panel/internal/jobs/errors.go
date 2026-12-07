package jobs

import (
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// Errors returned by the engine.
var (
	ErrNotFound       = errors.New("job not found")
	ErrNotCancelable  = errors.New("job is already finished")
	ErrUnknownKind    = errors.New("unknown job kind")
	ErrPayloadTooBig  = errors.New("job payload too large")
	ErrInvalidOptions = errors.New("invalid job options")

	// ErrCanceled is the context cause of a running job canceled by CancelJob.
	ErrCanceled = errors.New("job canceled")
	// ErrLeaseLost is the context cause when the lease could not be renewed
	// (the job was recovered by another instance or canceled elsewhere).
	ErrLeaseLost = errors.New("job lease lost")
	// ErrShutdown is the context cause when the engine stops and the shutdown
	// grace period has passed.
	ErrShutdown = errors.New("job engine shutting down")
)

// Messages recorded when a shutdown interrupts a running job (after
// jobs.shutdown_grace): kinds with lease policy "fail" end failed with
// ShutdownOutcomeUnknown, kinds with "requeue" are released with
// ShutdownReleased.
const (
	ShutdownOutcomeUnknown = "panel shut down while the job was running; outcome unknown"
	ShutdownReleased       = "released: panel shutting down"
)

// DuplicateError is returned by Enqueue when a queued or running job with the
// same dedupe key exists.
type DuplicateError struct{ ExistingID uuid.UUID }

func (e *DuplicateError) Error() string {
	return fmt.Sprintf("a job with the same dedupe key is already active (%s)", e.ExistingID)
}

// retryable marks an error as transient: the job is retried after a backoff
// as long as attempts < max_attempts.
type retryable struct {
	err   error
	after time.Duration
}

func (r *retryable) Error() string { return r.err.Error() }
func (r *retryable) Unwrap() error { return r.err }

// Retryable marks err as transient (retried with exponential backoff).
func Retryable(err error) error {
	if err == nil {
		return nil
	}
	return &retryable{err: err}
}

// RetryAfter marks err as transient and requests a specific delay.
func RetryAfter(err error, after time.Duration) error {
	if err == nil {
		return nil
	}
	return &retryable{err: err, after: after}
}

// IsRetryable reports whether err was marked with Retryable or RetryAfter and
// returns the requested delay (0 = engine backoff).
func IsRetryable(err error) (time.Duration, bool) {
	var r *retryable
	if errors.As(err, &r) {
		return r.after, true
	}
	return 0, false
}
