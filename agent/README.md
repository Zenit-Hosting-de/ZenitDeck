# zenitdeck-agent

The ZenitDeck node agent. It runs as a systemd service on every managed Linux
server, connects outbound to the panel (no open ports on the server) and only
executes typed, Ed25519-signed actions that pass the local policy. See
[`docs/ARCHITECTURE.md`](../docs/ARCHITECTURE.md) (sections 2.2, 3, 4.1) and
[`docs/SECURITY.md`](../docs/SECURITY.md) (4.1-4.3, 4.10).

## Commands

```
zenitdeck-agent enroll --panel <url> --token <token> --ca <sha256:...> [--config path] [--state-dir dir] [--force]
zenitdeck-agent run [--config path] [--state-dir dir]
zenitdeck-agent status [--config path] [--state-dir dir] [--json]
zenitdeck-agent firewall-rollback --apply-id <id> [--config path] [--state-dir dir]
zenitdeck-agent self-update-rollback --id <id> [--state-dir dir]
zenitdeck-agent version
```

| Flag          | Default                     |
|---------------|-----------------------------|
| `--config`    | `/etc/zenitdeck/agent.json` |
| `--state-dir` | `/var/lib/zenitdeck`        |

With custom paths the agent works without root (that is how the tests use it).

`firewall-rollback` is not meant to be run by hand: when a firewall change is
applied, the agent arms a transient systemd timer (`systemd-run`) that calls it
after the rollback deadline. It restores the saved ruleset of that apply unless
the panel confirmed it in the meantime, so a ruleset that cuts the agent off is
undone even if the agent process itself hangs or is restarted.

`self-update-rollback` is not meant to be run by hand either: a self-update
(signed action `agent_update`) keeps the previous binary as `<binary>.bak` and
arms a transient timer that runs `<binary>.bak self-update-rollback` after
`self_update.confirm_timeout_seconds`. Unless the new binary reconnected to the
panel in the meantime (which disarms the timer), it restores the previous
binary and restarts the unit. See docs/INSTALL-AGENT.md 5.1.
You can pass the token in `ZENITDECK_ENROLL_TOKEN` instead of `--token` to keep
it out of the process list.

A full example configuration with all defaults is
[`deploy/config/agent.example.json`](../deploy/config/agent.example.json)
(the test `TestAgentExample` keeps it in sync with the defaults).

### Status

`zenitdeck-agent status` reads only `agent.json` and the state directory. It
makes no network calls and changes nothing (a missing state directory is not
created). It prints:

- `agent_id`, the gateway endpoint and the pinned CA fingerprint,
- serial and `not_after` of the client certificate, when renewal is due
  (2/3 of the lifetime) and whether that time has passed, and whether the
  certificate has expired,
- the `key_id`s of the trusted action signing keys and `signing_keys_issued_at`,
- the outbox: stored results, their bytes and quarantined files,
- the capabilities the local policy allows (and the file manager roots).

`--json` prints the same as a JSON object (with a `problems` list). The
command exits non-zero if the agent has no identity or certificate, or if the
certificate has expired; an expired agent must be re-enrolled
(`zenitdeck-agent enroll --force` with a new token).

### Enrollment

Usually `install.sh` from the panel installs the agent and runs `enroll`
(`docs/RELEASES.md`). To make sure the script verifies the binary with the
genuine release key, save it first, run `bash install.sh --show-key`, compare
the printed fingerprint with the published one, and only then run
`sudo env ZENITDECK_ENROLL_TOKEN=zdt_... bash install.sh --ca sha256:...`
(`docs/RELEASES.md`, "Geprüfte Installation"). The panel shows these commands
when it creates a token. Supported distributions, upgrade (`install.sh --upgrade`)
and removal (`install.sh --uninstall [--purge]`) are described in
[`docs/INSTALL-AGENT.md`](../docs/INSTALL-AGENT.md).


1. The agent generates an Ed25519 key locally. The key never leaves the server.
2. It calls `EnrollmentService.Register` on the panel URL (Connect protocol)
   with the one-time token, a CSR (`CERTIFICATE REQUEST` PEM), kind `NODE` and
   the inventory.
3. The agent accepts the panel's HTTPS certificate in two cases:
   - it verifies against the system trust store (a public certificate), or
   - it **chains to** a certificate in the presented chain whose SHA-256
     fingerprint equals `--ca`. The panel must send the CA certificate in its
     TLS chain. Presenting the pinned CA certificate alone is not enough,
     because the leaf certificate must be signed by it and valid for the host.
4. The response is checked before anything is written. The CA bundle must
   contain the pinned CA. The client certificate must belong to the local key,
   chain to the pinned CA, allow client authentication and name the returned
   `agent_id` as its CN. The gateway endpoint must be `host:port`, and at least
   one valid signing key must be present.
5. The agent writes the key, certificate, CA bundle and `identity.json` to the
   state directory, then writes `agent.json`. If `agent.json` already exists
   (for example pre-seeded with a restrictive `policy`), only its `panel`
   section is replaced.

### State directory

| File            | Content                                         | Mode |
|-----------------|-------------------------------------------------|------|
| `agent.key`     | Ed25519 private key (PKCS#8 PEM)                | 0600 |
| `agent.crt`     | client certificate (renewed automatically)      | 0644 |
| `ca.pem`        | CA bundle from the panel                        | 0644 |
| `identity.json` | `agent_id`, the panel's action signing keys and the `issued_at` of the last accepted key set | 0600 |
| `nonces.json`   | replay cache (nonce, expiry)                    | 0600 |

All files are written atomically (temporary file, fsync, rename, directory fsync).

### Control stream

- gRPC to `panel.agent_endpoint` over TLS 1.3 with the client certificate.
  `RootCAs` holds only the CA certificate(s) matching `panel.ca_fingerprint`,
  never the system store. Keepalive is 30 s.
- Reconnect runs forever with exponential backoff (1 s doubling, capped at
  60 s, each delay drawn uniformly from [d/2, d]).
- `Hello` carries the version, the capabilities from the local policy, the
  agent time and the inventory. `Welcome` provides the heartbeat interval, the
  panel time (used for the clock offset; an offset above 30 s is reported as a
  `clock_skew` event), the metrics interval and the signing keys as a
  `SignedKeySet`.
- Signing keys (in `Welcome` and `SigningKeysUpdate`) are only installed if the
  `SignedKeySet` is signed by a key the agent already trusts, is addressed to
  this `agent_id` and is not older than the last accepted set (SECURITY.md
  4.2). Anything else is logged and ignored, so a party controlling only the
  TLS channel cannot install its own action signing key.
- Metrics: `run` starts the collector (`internal/metrics`) once per process,
  independent of the connection, every `metrics.interval_seconds`. Samples go
  into an in-memory ring buffer sized for `metrics.buffer_max_minutes`. After
  every `Welcome` the backlog is sent in `MetricsBatch` messages of at most
  `metrics.batch_max_samples` samples, then the buffer is flushed every
  `Welcome.metrics_interval_seconds` (local interval if unset). Samples that
  could not be handed to the transport are put back for the next connection.
  Samples dropped because the buffer was full are reported once as a
  `metrics_dropped` event. Optional `metrics.fs_types`, `metrics.net_exclude`
  and `metrics.disk_devices` override the collector defaults.
- If the panel refuses the certificate (server deleted, certificate revoked),
  the agent logs `PermissionDenied` with a hint to re-enroll and keeps
  retrying with backoff. `Unavailable` (for example the panel database is
  down) is retried without that hint.
- Every `SignedAction` goes through these checks, in this order: signature
  with a known `key_id`, `agent_id` equals our own, then
  `issued_at-30s <= now+offset <= expires_at+30s` with a lifetime of at most
  10 min, then the nonce is unseen (16-64 bytes), then the local policy, then
  the parameters. The offset comes from the unsigned `Welcome.panel_time` and
  is only applied up to `clock.max_correction_seconds` (default 600); beyond
  that actions are checked against the local clock (fail closed). The nonce
  cache keeps the latest expiry it ever pruned and rejects nonces that do not
  expire after it, so moving the clock backwards cannot reopen the window.
  Metric sample times always use the corrected clock (rates use local
  monotonic deltas); a counter that decreases is treated as a reset (no rate
  for that interval), a 32-bit wrap only on 32-bit platforms.
- Enrollment accepts the action signing keys only as a key set signed by the
  pinned CA. Each action is answered with `ActionAck` ACCEPTED/REJECTED
  (with a reason) and, when accepted, `ActionResult`. `Cancel` cancels the
  action's context.
- Accepted actions keep running when the connection drops. A result that
  cannot be sent is stored in `<state-dir>/outbox` (one file per result,
  mode 0600) and sent right after the next `Welcome`, also after an agent
  restart (stopping the agent cancels running actions and stores their
  `canceled` results). The outbox is bounded by `outbox.max_entries`
  (default 256) and `outbox.max_bytes` (default 16 MiB); the oldest results
  are dropped first and reported in a `results_dropped` event. Undecodable
  files are moved to `outbox/quarantine`.
- Certificate renewal starts at 2/3 of the certificate lifetime. The agent
  sends a `CertificateRequest` with a CSR from the same key. On
  `CertificateRenewal` it checks the certificate (same key, pinned CA, same
  agent id) and stores it. The agent then ends the stream and reconnects
  at once (no backoff) with the new certificate; the panel revokes the older
  certificates of the agent when it accepts that connection. A CA bundle in
  the renewal is stored only if it still contains the pinned CA.
- Inventory: the network part is limited to `inventory.max_interfaces`
  interfaces (default 64, at most 1024) with `inventory.max_addresses_per_interface`
  addresses each (default 16, at most 256). Physical interfaces
  (`/sys/class/net/<name>/device` exists) are kept first, then interfaces
  with a global address, then by name; global addresses come before
  link-local ones. The numbers left out are sent in `interfaces_omitted` and
  `addresses_omitted`.
- Every action is logged locally (slog to stderr, so journald picks it up).
  The log includes `action_id`, `kind`, `requested_by`, `audit_id` and the
  result or the rejection reason. Under systemd (`JOURNAL_STREAM` set),
  timestamps are left out because journald adds them.

### Features and local policy

The `policy` section of `agent.json` decides which action kinds the agent
accepts; the panel cannot change it. Each flag is reported in
`Hello.capabilities` so the UI can hide what a server does not allow.

| Policy key       | Default  | Actions                                                       |
|------------------|----------|---------------------------------------------------------------|
| `services`       | `true`   | `service` (list/get/start/stop/restart/reload/enable/disable units), `journal`, `journal_follow` |
| `packages`       | `true`   | `packages` (refresh, list and install updates, reboot), `package_state` |
| `system`         | `true`   | `sysctl`, `time_sync`, `time_sync_configure`                   |
| `terminal`       | `true`   | `terminal_open` (web terminal, data stream)                   |
| `terminal_users` | `["root"]` | local accounts a terminal may log in as; empty denies all   |
| `users`          | `true`   | `users` (local users, groups, sudo drop-ins), `ssh_keys` (managed `authorized_keys` block) |
| `firewall`       | `true`   | `firewall` (get, plan, apply with automatic rollback, confirm, rollback) |
| `kubernetes`     | `true`   | `kubernetes` (k3s/RKE2 preflight, install, join, upgrade, etcd snapshots and restore, uninstall) |
| `containers`     | `true`   | `containers` (Docker/Podman: containers, images, volumes, networks, Compose stacks), data streams `CONTAINER_LOGS` and `CONTAINER_EXEC`, container events |
| `gameservers`    | `true`   | `gameservers` (install, update, start/stop, RCON/stdin console), data stream `GAMESERVER_CONSOLE` |
| `backups`        | `true`   | `backups` (file and database backups to S3, restore, restore tests) |
| `clustertools`   | `false`  | `clustertools` (Proxmox VE, Ceph, keepalived, Patroni, Redis Sentinel status and operations) |
| `self_update`    | `true`   | `agent_update` (replace the agent binary with a release signed by the embedded release key, automatic rollback) |

`services`, `system`, `containers`, `gameservers`, `backups` and `self_update` were added
after the first release. Their default
`true` only applies to a configuration without a `policy` section. An
existing `policy` section that does not name them (for example one written by
an older agent or a pre-seeded restrictive policy) keeps them **off**; the agent
logs `capability disabled` at start until the key is set explicitly. An agent
update therefore never widens an existing local policy. `clustertools` is
off by default everywhere and is meant for Proxmox, Ceph and HA nodes only.

Settings of the features (all optional; missing keys keep their default):

- `services.systemd`: `protected_units` (default `["zenitdeck-agent.service"]`,
  never stopped, restarted or disabled through the panel; the refusal is
  reported as `invalid parameters`), `job_timeout_seconds` (90),
  `failed_poll_seconds` (10, interval of the `unit_failed` events). systemd
  is reached over D-Bus and dialed lazily, so the agent starts without it;
  unit actions then fail with `connect to systemd: ...` (the panel maps this
  to `FailedPrecondition`).
- `services.journal`: `journalctl_path`, `default_limit`, `max_limit`,
  `grep_scan_limit`, `query_timeout_seconds`, `follow_max_lines_per_second`,
  `follow_batch_max_entries`, `follow_batch_interval_ms`, `max_backlog`.
- `services.streams`: `max_concurrent` data streams and
  `close_timeout_seconds`.
- `services.terminal`: `idle_timeout_seconds`, `max_duration_seconds`,
  `kill_grace_seconds`, `output_chunk_bytes`, `flush_millis`, `path`,
  `default_term` and the account database paths. The shell is the login
  shell of the user (must be listed in `/etc/shells`); the agent must run as
  root to start shells for other users.
- `packages`: `manager` (`auto`, `apt`, `dnf`, `pacman` or `none`),
  `exec_mode`, timeouts, `reboot_method` and per-manager settings. With no
  package manager, package actions are rejected; `reboot_status` and `reboot`
  still work.
- `sysctl`: `deny` (keys and subtrees never read or written, by default the
  ones that make the kernel execute a program, e.g. `kernel.modprobe`,
  `kernel.core_pattern`) and `drop_in_path`
  (`/etc/sysctl.d/90-zenitdeck.conf`).
- `time_sync`: chrony, systemd-timesyncd and ntpd configuration paths, the
  drop-in files the agent writes and `command_timeout_seconds`.
- `accounts`: distribution (`auto`, `debian`, `rhel`, `arch`), program paths
  (`commands`, empty = per-distribution defaults), `protected_users` and
  `protected_groups` (root, every uid 0 account and the agent's own
  `service_user` are always protected), groups that may never be assigned,
  allowed home roots and shells, the sudoers directory, allowed SSH key types,
  `min_rsa_bits` (3072), key and file size limits and whether `command=` key
  options are allowed. System accounts need `allow_system_accounts` and the
  explicit `system` flag of the action. Sudo rights are a drop-in
  `/etc/sudoers.d/zenitdeck-<user>` checked with `visudo -c` before it is
  renamed into place; `authorized_keys` changes only touch the block between
  the ZenitDeck markers, through `O_NOFOLLOW` directory handles (symlinks,
  hard links and foreign owners are refused).
- `firewall`: `backend` (`auto`, `nftables`, `ufw`, `firewalld`),
  `default_rollback_seconds`, `command_timeout_seconds`, `raw_max_bytes`,
  `firewalld_zone`, the SSH ports the lockout check protects (`ssh_ports`,
  empty = detected with `sshd -T` or `sshd_configs`; the panel endpoint comes from
  `panel.endpoint`), `kubernetes_ports` and `kubernetes_detect` (Kubernetes
  node detection), the rollback fallback timer (`fallback_timer`,
  `fallback_grace_seconds`, `agent_binary`) and `reconnect_delay_seconds`.
  An apply is rolled back automatically unless the panel confirms it over a
  **new** connection (the panel disconnects the agent after the apply result),
  which proves that the agent can still reach the panel.
- `kubernetes`: `artifact_base_url` with `{version}` (point it at a mirror),
  `allowed_versions` (exact versions or prefixes like `v1.31.`),
  `pinned_sha256` and `require_pins`, allowlists for disabled components,
  CNIs and flannel backends, `server_ports`/`agent_ports`, `remove_paths`
  (only below the k3s/RKE2 data directories), `cleanup_interfaces`, timeouts,
  `max_manifest_bytes` (default 1 MiB, hard limit 8 MiB) and the supported
  OS, kernel and resource minimums. `state_dir` defaults to `k8sprov` below
  the agent state directory.

- `containers`: `runtime` (`auto`, `docker`, `podman`), `socket_path`
  (engine API socket, default `/var/run/docker.sock`), `compose_command`
  (argument array, empty = `docker compose` / `podman compose`),
  `compose_dir` (agent-managed projects, default `compose` below the agent
  state directory when it is not the default one), size and time limits,
  `protected` (names and labels of containers that cannot be changed; the
  agent itself by default), `compose_policy` (privileged containers, host
  namespaces, capabilities, devices, the engine socket and bind mounts outside
  `allowed_bind_roots` are refused by default) and `events`: `disabled`,
  `actions` (default `["die", "restart", "oom"]`), `max_per_minute` (120) and
  `retry_seconds` (30). Engine events are reported as agent events
  `container_<action>` (attributes `container_id`, `container_name`, `image`,
  `compose_project`, `exit_code`); the panel turns repeated restarts into
  `container_restart_loop` alerts. Without an engine the watcher retries
  quietly. The engine API speaks only over the local unix socket; Compose
  documents arrive as JSON (the panel converts YAML before signing).
- `gameservers`: `root` (instance directories), `state_dir`, `unit_dir`,
  `console_dir`, `steamcmd_path`, `java_path` (the agent installs neither),
  `template_dir` (extra templates), program paths (`commands`),
  `max_instances` and limits. Each instance runs as its own system user
  `zd-gs-<instance>` in a hardened systemd unit. See
  [docs/gameservers.md](../docs/gameservers.md).
- `backups`: `allowed_roots` and `restore_roots`, `staging_dir`,
  `restic_path` and `restic_cache_dir` (restic is used when installed,
  otherwise the builtin encrypted tar engine), `allow_databases`, the dump
  programs (`tools`), `allow_http_endpoints` (off: S3 over HTTPS only) and
  limits. Credentials and passwords travel only in
  the signed action and reach child processes through their environment. See
  [docs/backups.md](../docs/backups.md).
- `self_update`: `binary_path` (empty: the running binary), `unit`,
  `confirm_timeout_seconds` (time the new binary has to reconnect before the
  rollback, 60-3600, default 300), `download_timeout_seconds`,
  `max_binary_bytes` and `allow_downgrade` (default `false`: a signed
  downgrade request is refused unless the administrator allows it here).
- `clustertools`: `read_only` (status only), timeouts and output limits,
  and per tool (`pve`, `ceph`, `keepalived`, `patroni`, `redis_sentinel`) the
  program paths and settings, e.g. the keepalived state file. See
  [docs/cluster-plugins.md](../docs/cluster-plugins.md).

Data streams (`journal_follow`, `terminal_open`, `container_logs`,
`container_exec`, `gameserver_console`) are opened on request of the
panel (`PanelMessage.open_stream`): the authorization is a signed action that
passes the same checks as any other action, then the agent opens
`AgentGatewayService.Stream` and answers with `ActionAck`.

### Adding actions

Implement `actions.Handler` (`Capability`, `Validate`, `Execute`) and register
it in `cmd/zenitdeck-agent` under the field name of the `ActionEnvelope.action`
oneof, for example `dispatcher.Register("service", ServiceHandler{...})`. The
verification pipeline, policy check and connection code do not change.

## Release signatures

`internal/release` verifies raw Ed25519 signatures (64 bytes, pure Ed25519
over the whole file) against the release public key embedded from
`internal/release/release.pub` (PEM, PKIX). Signatures can be checked with
OpenSSL:

```
openssl pkeyutl -verify -pubin -inkey release.pub -rawin -in FILE -sigfile FILE.sig
```

`cmd/zenitdeck-release-sign`:

```
zenitdeck-release-sign keygen [--private release.key] [--public release.pub] [--force]
zenitdeck-release-sign sign [--key-file release.key] <files...>   # or key in $ZENITDECK_RELEASE_KEY
zenitdeck-release-sign verify [--public release.pub] <files...>
```

`keygen` writes the private key as a base64-encoded 32-byte seed. That value is
the content of the `ZENITDECK_RELEASE_KEY` GitHub Actions secret.

> **The committed `internal/release/release.pub` is a DEVELOPMENT key.** Its
> private key was thrown away when it was generated, so nothing can be signed
> for it. CI (`.github/workflows/release.yml`, `make build-agent
> AGENT_RELEASE_PUBKEY_FILE=...`) replaces the file with the production
> release public key before it builds release binaries. To test locally, create
> your own pair with `keygen` and build with that public key (`make
> release-dir`). Never ship binaries that embed the development key.

## Build and test

```
go vet ./... && go test ./...
CGO_ENABLED=0 go build -ldflags "-X github.com/zenit-hosting-de/zenitdeck/agent/internal/version.Version=1.0.0 \
  -X github.com/zenit-hosting-de/zenitdeck/agent/internal/version.Commit=$(git rev-parse --short HEAD)" ./cmd/...
```
