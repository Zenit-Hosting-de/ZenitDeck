// Package backups manages server backups (Phase 3 step 3): S3 compatible
// targets, backup jobs, the run history, restores and scheduled restore
// tests. The node agent (agent/internal/backups, ActionEnvelope field 100)
// does the work with restic when available, otherwise with its builtin
// engine (tar + gzip + AES-256-GCM, manifest with checksums).
//
// Secrets: target credentials (backup_targets.creds_enc), the 32 byte
// encryption key of a job (backup_jobs.key_enc) and database passwords
// (backup_jobs.db_secrets_enc) are sealed with the panel Sealer; the AAD
// binds each value to table, column and row id. They are only opened to
// build an agent action and are never returned, logged, audited or put into
// job payloads (RunPayload only carries the run id).
//
// Jobs target one server or a logical cluster (all members, optionally only
// those with cluster_role). Every (job, server) pair has its own repository
// (RepoID = UUIDv5(job, server), the agent job_id, i.e. the object prefix
// <target prefix>/<repo id>). The engine resolved by the first backup is
// stored in backup_repositories and used for all later operations.
//
// Runs (backup_runs) are executed by the job engine (panel/internal/jobs):
//
//	backups.run          backup, then retention (prune) when configured
//	backups.restore      restore of a snapshot (API: confirm_name + fresh MFA)
//	backups.restore_test restore into a temporary directory / database and
//	                     verification of every checksum
//
// All three use MaxAttempts 1 and the lease policy "fail"; runs whose queue
// job ended without an outcome are failed by the scheduler
// (FailStaleBackupRuns). At most one run per job, server and kind is active.
//
// The scheduler (RunScheduler / Tick) evaluates the five field cron
// expressions (schedule, restore_test_schedule) in the job's timezone and
// queues due runs; next_run_at / next_restore_test_at are kept in the job
// row, so several panel instances can run it (FOR UPDATE SKIP LOCKED).
//
// Failed backups, restores and restore tests are published to the
// Publisher (alerts.BackupEventSource) as agent events of kind
// backup_failed, backup_restore_failed and backup_restore_test_failed;
// alert rules of type agent_event turn them into alerts.
package backups
