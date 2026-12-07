// Package jobs is the generic, PostgreSQL backed job engine of the panel
// (docs/ARCHITECTURE.md section 7).
//
// # Model
//
// A job is a row in table jobs (migration 00005_updates_jobs.sql) with a kind,
// a JSON payload, a state (queued → running → succeeded | failed | canceled),
// run_at (scheduling), attempts/max_attempts (retries) and a lease
// (locked_by/locked_until). Progress, log lines and state changes are appended
// to job_events (seq is monotonically increasing per job) and can be followed
// with Engine.Watch.
//
// # Execution
//
//   - Handlers are registered per kind (Engine.Register) before Engine.Run.
//   - Run starts Config.Concurrency workers. A worker claims the oldest due job
//     of a registered kind with UPDATE ... WHERE id = (SELECT ... FOR UPDATE
//     SKIP LOCKED), which is safe with any number of workers and panel
//     instances: a job is never executed twice concurrently.
//   - Enqueue sends NOTIFY on Config.NotifyChannel (default "zenitdeck_jobs")
//     within the caller's transaction; a dedicated LISTEN connection wakes idle
//     workers immediately. Polling (Config.PollInterval, or earlier when a
//     scheduled job becomes due) is the fallback.
//   - While a handler runs its lease is renewed every LeaseDuration/3. If the
//     renewal finds the job no longer owned (canceled, or recovered by another
//     instance) the handler context is canceled.
//   - Handler errors fail the job unless wrapped with Retryable/RetryAfter; then
//     the job is requeued with exponential backoff while attempts remain.
//   - Cancel marks the job canceled in the database and cancels the handler
//     context (cause ErrCanceled) on the instance running it via NOTIFY "c:<id>"
//     (lease renewal is the fallback).
//   - Crash recovery: running jobs whose lease expired are requeued (policy
//     LeaseRequeue, attempts left) or failed with "outcome unknown" (LeaseFail,
//     for non-idempotent work like installing updates or rebooting).
//   - Shutdown: when Run's context ends, running handlers get ShutdownGrace;
//     afterwards their context is canceled with ErrShutdown and the job is
//     released (LeaseRequeue) or failed (LeaseFail).
//
// # Reuse for staged rollouts (Phase 1 step 5)
//
// A rollout is meant to be a job kind itself (e.g. "rollout.updates") whose
// handler plans batches and enqueues one child job per server with
// EnqueueOptions.ParentID set to the rollout job id (List with
// ListFilter.ParentID finds them, deleting the parent cascades). The rollout
// handler waits for the children of a batch with Watch or by polling Get, runs
// health checks between batches, and reports its own progress with
// Job.Progress. Because Enqueue accepts a transaction, the plan, its audit
// entry and the jobs can be committed atomically. Use LeaseRequeue for the
// rollout job only if its handler is idempotent (it must re-derive its position
// from the children's states after a restart), DedupeKey to prevent two
// concurrent rollouts of the same target, and Job.Decode for strict payloads.
package jobs
