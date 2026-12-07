# Backups (Phase 3, step 3)

ZenitDeck backs up directories and databases of managed servers to
S3-compatible storage. It restores them and tests restores on a schedule.
For Kubernetes clusters it shows Velero backups and schedules, creates new
backups and restores existing ones.

## Architecture

```
panel-frontend/features/backups  ──Connect──▶  panel/internal/backupsapi (BackupService, VeleroService)
                                                    │                    │
                                     panel/internal/backups        panel/internal/k8s/velero
                     (targets, jobs, runs, scheduler, runner)      (dynamic client over the k8s tunnel)
                                │ jobs engine (backups.run / backups.restore / backups.restore_test)
                                │ signed ActionEnvelope.backups (field 100)
                                ▼
                agent/internal/actions/backups ──▶ agent/internal/backups
                                                   restic (if installed) or builtin tar+gzip+AES-256-GCM
                                                   ──▶ S3 (SigV4, stdlib client)
```

### Agent (`agent/internal/backups`)

- **Engines**
  - *restic*: used when `restic` is installed (`engine` "auto" or "restic").
    The repository URL, credentials and password are passed only through the
    child environment, never in argv. Database sources need restic 0.17 or
    later (`--stdin-from-command`).
  - *builtin*: each source becomes a tar stream, gzip-compressed and
    encrypted in AES-256-GCM chunks. The key is derived per repository with
    HKDF from the 32-byte job key the panel sends. The chunks are uploaded to
    `<prefix>/<repo>/snapshots/<id>/<label>.tar.gz.enc`, followed by an
    encrypted `manifest.json.enc` that holds sizes and SHA-256 checksums of
    every part. The manifest is written last, so an incomplete snapshot is
    never listed.
- **Databases**: `pg_dump` / `mysqldump` / `mariadb-dump` are run with
  argument arrays. Passwords go only into the child environment
  (`PGPASSWORD`, `MYSQL_PWD`). The tool paths come from `backups.tools`.
- **Validation (SECURITY.md 4.3)**: every parameter is checked strictly:
  - Source paths must be clean, absolute and below `allowed_roots`; restore
    targets must be below `restore_roots`.
  - Include and exclude masks must be relative, with no `..` and no `**`.
  - Database names, hosts, users and labels must match fixed patterns.
  - Archive entries are checked on extraction: no absolute paths, no `..`,
    no links that leave the target, no device files.
- **Redaction**: errors are scrubbed of the access key, secret key, repository
  password and database passwords before they reach the result or the log.
- **Capability**: `backups`. The policy denies it until the policy key exists
  (fail closed, see wiring).

### Panel (`panel/internal/backups`)

- **Targets**: S3 endpoint, bucket, prefix, region, path style, and
  credentials sealed with the crypto envelope (AAD
  `backup_targets:creds_enc:<id>`). Only a hint of the access key (`AKIA…WXYZ`)
  is ever returned.
- **Jobs**
  - Sources: directories with masks, and databases. Database passwords are
    sealed separately (`backup_jobs:db_secrets_enc:<id>`). An update with an
    empty password keeps the stored one only while the connection is
    unchanged (kind, host, port, user, and the job's server or cluster
    role); otherwise the password must be entered again, so a stored
    password can never be sent to another host.
  - Target, cron schedule with a time zone, retention (keep last, daily,
    weekly, monthly, yearly), engine, and an optional restore test schedule.
  - Scope: a server, or a logical cluster with an optional role filter.
  - Each job has a random 32-byte encryption key, sealed
    (`backup_jobs:key_enc:<id>`). Deleting the job deletes this key: every
    snapshot of the job in the bucket becomes permanently unreadable. That is
    why `DeleteJob` is a dangerous admin action (typed job name plus a fresh
    second factor, SECURITY.md 4.6).
  - The repository per server is `uuid.NewSHA1(jobID, serverID)`. Its engine
    is recorded after the first backup.
- **Runs** (`backup_runs`): one row per job, server and kind. Kinds are
  backup, restore and restore_test. Each run is queued as a jobs-engine job
  whose payload is only `{run_id}`; secrets are never stored in the queue. The
  dedupe key and `ErrBusy` prevent parallel runs per job and server.
- **Scheduler** (`RunScheduler`): every `scheduler_interval` it does the
  following:
  1. Marks stale runs as failed.
  2. Claims due jobs (`FOR UPDATE SKIP LOCKED`, so several panel replicas are
     safe).
  3. Queues one run per server. Each claimed job is queued in its own
     savepoint: an error for one job (enqueue, constraint, server lookup)
     rolls back only that job's runs and is logged with job id and name; the
     other jobs of the batch are queued normally.
  4. Advances `next_run_at` / `next_restore_test_at`, also for a job whose
     activation failed, so a broken job does not fail again on every tick. A
     non-empty schedule without a next time (invalid expression or time zone)
     is logged as a warning.
- **Metrics** (telemetry listener, ARCHITECTURE.md 2.4):
  `zenitdeck_backup_runs_finished_total{kind,result}`,
  `zenitdeck_backup_scheduled_skipped_total{kind}`,
  `zenitdeck_backup_scheduler_ticks_total{result}`,
  `zenitdeck_backup_scheduler_job_errors_total{kind}`,
  `zenitdeck_backup_scheduler_last_success_timestamp_seconds`,
  `zenitdeck_backup_jobs_overdue` (enabled scheduled jobs whose last
  successful backup is older than `overdue_factor` times their schedule
  interval) and `zenitdeck_backup_events_dropped_total`. Alert on
  `zenitdeck_backup_jobs_overdue > 0`: it also catches a schedule that is
  skipped forever because a run hangs in `running`.
- **Runner**
  - Backup: runs the backup, then prunes by the retention policy. A failed
    prune only adds a warning.
  - Restore test: restores into a temporary directory on the agent and
    imports databases into temporary databases (`restore_test_databases`). It
    compares the checksums and removes everything afterwards.
  - Failures are published as alert events.
- **Restore**: requires `confirm_name` (the job name) and a fresh second
  factor (`auth.fresh_mfa_window`). It is admin only and restores to the same
  server. Directories go to a new or empty target directory unless
  `overwrite` is set. Databases go into a named database, which can be
  created.

### Alerts (`panel/internal/alerts/backup_events.go`)

`BackupEventSource` wraps the existing event source (the gateway EventHub). It
forwards every upstream event and adds `backup_failed`,
`backup_restore_failed` and `backup_restore_test_failed` as agent events of
the affected server, with the attributes `job_id`, `job_name`, `run_id`,
`server_name`, `trigger` and `snapshot_id`.

Example rule:

```json
{ "name": "Wiederherstellungstest fehlgeschlagen", "severity": "critical",
  "condition": { "agent_event": { "kind": "backup_restore_test_failed" } } }
```

### Velero (`panel/internal/k8s/velero`)

- Detection uses discovery of `velero.io/v1` through the tunnel's
  `BackgroundConfig`.
- Every list and create runs as the acting user through `UserConfig`
  impersonation, so Kubernetes RBAC applies.
- Backups, schedules and restores are read from and created in
  `velero.namespace`.
- A restore checks that the backup exists. The default name is
  `<backup>-restore-<timestamp>`. It requires `confirm_name` (the backup
  name) and a fresh second factor.

### API (`proto/zenitdeck/api/v1/backups.proto`, `panel/internal/backupsapi`)

| Method | Role | Audit |
|---|---|---|
| BackupService.ListTargets | operator | – |
| Create/Update/DeleteTarget | admin | yes (access key hint, `credentials_changed`; never secrets) |
| ListJobs, ListRuns | viewer | – |
| ListSnapshots (asks the agent) | operator | – |
| CreateJob, UpdateJob, RunJob, RunRestoreTest | operator | yes (labels and `passwords_set` only) |
| DeleteJob (destroys the job key, snapshots become unreadable) | admin + `confirm_name` + fresh MFA | yes |
| Restore | admin + `confirm_name` + fresh MFA | yes |
| VeleroService.ListBackups, ListSchedules | viewer | – |
| VeleroService.CreateBackup | operator | yes |
| VeleroService.Restore | admin + `confirm_name` + fresh MFA | yes |

`backupsapi.Policy()` holds the exact role of each procedure.

### Frontend (`panel-frontend/src/app/features/backups`)

- **`/backups`**: the job list. The editor dialog covers sources, schedule
  presets or a custom cron, time zone, retention, restore test, and scope
  (server, or cluster with role). Jobs can be started immediately.
- **`/backups/ziele`**: S3 targets (admin).
- **`/backups/verlauf`**: run history with filters and paging.
- **`/backups/jobs/:id`**: the snapshot browser. Restores use a dialog with
  name confirmation and step-up TOTP. Restore tests can be started there, and
  their results are shown per source.
- **`VeleroTab`** (`velero-tab.ts`): the tab for the Kubernetes cluster
  detail.
- Settings live in `backups-settings.json` (`BACKUPS_SETTINGS` token). The
  German texts are in `TEXTE.backups` (`src/app/i18n/texte.ts`).

## Configuration

### Agent (`agent.json`)

```json
{
  "policy": { "backups": true },
  "backups": {
    "allowed_roots": ["/etc", "/srv", "/home", "/var/www", "/var/lib"],
    "restore_roots": ["/srv", "/home", "/var/restore"],
    "staging_dir": "/var/lib/zenitdeck-agent/backups",
    "restic_path": "restic",
    "tools": { "pg_dump": "/usr/bin/pg_dump", "psql": "/usr/bin/psql" },
    "allow_http_endpoints": false,
    "allow_databases": true,
    "part_size": 16777216,
    "max_sources": 32,
    "max_patterns": 64,
    "database_timeout_seconds": 3600,
    "restic_timeout_seconds": 43200,
    "request_timeout_seconds": 300
  }
}
```

### Panel (`panel.json`)

```json
{
  "backups": {
    "enabled": true,
    "action_timeout": "2m",
    "backup_timeout": "12h",
    "restore_timeout": "12h",
    "restore_test_timeout": "6h",
    "prune_timeout": "1h",
    "scheduler_interval": "1m",
    "scheduler_batch": 100,
    "min_schedule_interval": "15m",
    "max_sources": 32,
    "max_patterns": 64,
    "max_servers_per_job": 100,
    "allow_http_endpoints": false,
    "default_timezone": "UTC",
    "restore_test_databases": true,
    "snapshot_list_limit": 500,
    "overdue_factor": 2
  },
  "velero": { "namespace": "velero", "max_items": 500, "request_timeout_seconds": 30 }
}
```

## Security notes

- The following are never logged, never put in argv, never returned and
  never audited:
  - S3 access key and secret key
  - the job encryption key
  - database passwords
- These secrets live only:
  - sealed in the database (crypto envelope with a per-row AAD)
  - in the signed ActionEnvelope over mTLS
  - in the environment of the child processes on the agent
- Restores are destructive. They need the admin role, the typed name and a
  fresh second factor, and are audited with their result.
- Deleting a job removes its key. Its snapshots stay in the bucket but can no
  longer be read.

## Tests

- **Agent**: `go test ./internal/backups/ ./internal/actions/backups/`
  - Source and path validation, archive traversal, redaction, encryption
    roundtrip, and a fake S3 server.
  - MinIO via testcontainers, skipped when the image cannot be pulled. Set
    `ZENITDECK_TEST_MINIO_IMAGE` to use a different image.
- **Panel**: `go test ./internal/backups/ ./internal/backupsapi/ ./internal/k8s/velero/ ./internal/alerts/ -run 'Backup|Velero|.'`
  - The integration test uses testcontainers with timescale.
- **Frontend**:
  - `npx ng test --watch=false --include='src/app/features/backups/**/*.spec.ts'`
  - `npx playwright test e2e/backups.spec.ts`. These tests skip until the
    route is wired.
