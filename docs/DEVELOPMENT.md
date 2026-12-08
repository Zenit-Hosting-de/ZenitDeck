# ZenitDeck – Development

This guide covers the local development setup, code generation, tests, linting and
packaging. Architecture and security decisions are in [ARCHITECTURE.md](ARCHITECTURE.md)
and [SECURITY.md](SECURITY.md).

## 1. Prerequisites

| Tool | Version | Notes |
|---|---|---|
| Go | toolchain from `go.work` (currently go1.27.4) | Any Go >= 1.21 works as bootstrap; `GOTOOLCHAIN=auto` fetches the pinned toolchain. |
| buf, sqlc, goose, protoc-gen-go, protoc-gen-go-grpc, protoc-gen-connect-go | pinned in the `Makefile` | `make tools` installs them into `$(go env GOPATH)/bin`. |
| golangci-lint | **v2.15.0 or newer, built with go1.27** | See [5.1](#51-golangci-lint). |
| Node.js + npm | Node 22 | Frontend (Angular + zenit-ui). |
| Docker | 24+ with BuildKit | PostgreSQL/TimescaleDB for development and testcontainers based tests. |
| helm | v3.19+ | Optional, for `make lint-helm`. |
| openssl | any | Generating the master key. |

Add the Go binary directory to your `PATH` (the `Makefile` does this for its recipes):

```bash
export PATH="$(go env GOPATH)/bin:$PATH"
make tools
```

Repository layout: `go.work` ties together the Go modules `proto`, `agent`, `cluster-agent`
(in-cluster Kubernetes agent) and `panel`
(module path `github.com/zenit-hosting-de/zenitdeck/<module>`); `panel-frontend` is the
Angular app. Run `make help` for all targets.

## 2. Local development environment

### 2.1 PostgreSQL with TimescaleDB

```bash
docker run -d --name zenitdeck-db \
  -e POSTGRES_USER=zenitdeck -e POSTGRES_PASSWORD=zenitdeck -e POSTGRES_DB=zenitdeck \
  -p 127.0.0.1:5432:5432 \
  -v zenitdeck-db:/var/lib/postgresql/data \
  timescale/timescaledb:2.17.2-pg16
```

### 2.2 Panel configuration and secrets

Configuration is JSON (`panel.json`); every deployment specific value can be overridden
with a `ZENITDECK_*` environment variable. Secrets are only accepted from the
environment (or a key file), never from `panel.json`. The full field reference is
[`deploy/config/panel.example.json`](../deploy/config/panel.example.json), the
environment reference [`deploy/config/panel.env.example`](../deploy/config/panel.env.example).
The source of truth is `panel/internal/config/config.go`.

All local files go to `.dev/`. It contains secrets (master key, development release
key), so it is made self-ignoring with a `.dev/.gitignore` containing `*`
(`make release-dir` does the same when it creates the key):

```bash
make build-panel SKIP_FRONTEND=1     # API-only build is enough for backend work
mkdir -p .dev && chmod 700 .dev && echo '*' > .dev/.gitignore

cat > .dev/panel.json <<'EOF'
{
  "public_url": "http://localhost:8080",
  "http": { "listen": "127.0.0.1:8080", "insecure": true },
  "agent": { "listen": "127.0.0.1:8443", "endpoint": "localhost:8443", "hostnames": ["localhost", "127.0.0.1"] },
  "releases_dir": "dist/releases",
  "log": { "level": "debug", "format": "text" }
}
EOF

cat > .dev/panel.env <<EOF
ZENITDECK_DATABASE_URL=postgres://zenitdeck:zenitdeck@127.0.0.1:5432/zenitdeck?sslmode=disable
ZENITDECK_MASTER_KEY=$(dist/zenitdeck-panel gen-master-key)
EOF
chmod 600 .dev/panel.env
```

(`openssl rand -base64 32` produces an equivalent master key.)

The master key (KEK) encrypts the internal CA, the action signing keys and all other
stored secrets; the panel refuses to start without it. Losing it makes the database
unusable: keep `.dev/panel.env` for as long as you keep the database volume.

`http.insecure` serves plain HTTP. This is only acceptable on `localhost` (browsers
treat it as a secure context, so the `Secure`/`__Host-` session cookie still works) or
behind a TLS terminating reverse proxy on the same host. The agent listener on `:8443`
is always mTLS with the panel's internal CA.

### 2.3 Running the panel and creating the first admin

```bash
set -a; . .dev/panel.env; set +a

# Optional: `serve` applies the embedded goose migrations itself on start.
dist/zenitdeck-panel --config .dev/panel.json migrate

# First account. The password is prompted for (or taken from ZENITDECK_ADMIN_PASSWORD,
# min. 12 characters); TOTP is mandatory, the otpauth URL and secret are printed.
dist/zenitdeck-panel --config .dev/panel.json admin create --username admin --role admin

dist/zenitdeck-panel --config .dev/panel.json serve
```

- UI / Connect-RPC API / enrollment / `install.sh` / releases: <http://localhost:8080>
  (health: `/healthz`)
- Agent gateway (mTLS): `localhost:8443`
- Prometheus metrics of the panel: <http://127.0.0.1:9100/metrics>
  (`telemetry.listen`, `ZENITDECK_TELEMETRY_LISTEN=off` disables the listener)

Rotating the action signing key (SECURITY.md 4.2) against a running panel:

```bash
dist/zenitdeck-panel --config .dev/panel.json keys show
dist/zenitdeck-panel --config .dev/panel.json keys rotate --stage
kill -HUP "$(pgrep -f 'zenitdeck-panel.*serve')"   # or wait agent.signing_keys_reload_interval
# after at least two reload intervals, once all agents were connected:
dist/zenitdeck-panel --config .dev/panel.json keys rotate --activate   # asks for the new key id
```

Add the printed `otpauth://` URL to an authenticator app (or use
`oathtool --totp -b <secret>` in scripts). For a build including the UI run
`make build-panel` (builds the frontend and embeds
`panel-frontend/dist/panel-frontend/browser` into `panel/internal/web/dist`).
`dist/zenitdeck-panel help` lists all commands.

### 2.4 Frontend dev server

```bash
cd panel-frontend
npm ci
npm run gen      # regenerate Connect clients from /proto into src/gen (needs buf on PATH)
npm start        # ng serve on http://localhost:4200
```

`proxy.conf.json` forwards API calls (`/zenitdeck.*`), `/install.sh`, `/releases` and
the web terminal WebSocket (`/ws`, with `ws: true`) to the panel on
`http://localhost:8080`. The panel checks the `Origin` of
state-changing requests against `public_url`, so while working through the dev server
start the panel with `ZENITDECK_PUBLIC_URL=http://localhost:4200`.

### 2.5 Local agent release directory

The panel serves agent binaries, their signatures and `SHA256SUMS` from `releases_dir`
(`/releases/...`) to `install.sh` and agent self-updates; `install.sh` is only offered
once `release.pub` and `agent/latest` exist. `make release-dir` builds that directory
locally, signed with a development key:

```bash
make release-dir                 # -> dist/releases
find dist/releases -type f | sort
# dist/releases/release.pub                                  (PEM, Ed25519)
# dist/releases/agent/latest                                 (contains the version)
# dist/releases/agent/<version>/SHA256SUMS{,.sig}
# dist/releases/agent/<version>/zenitdeck-agent-linux-amd64{,.sig}
# dist/releases/agent/<version>/zenitdeck-agent-linux-arm64{,.sig}
```

- On first use a development key pair is created in `.dev/release-key/`
  (`release.key`: base64 seed, mode 0600; `release.pub`: PEM) with
  `zenitdeck-release-sign keygen`. Override with `RELEASE_KEY=... RELEASE_PUB=...`.
- Signatures are raw Ed25519 over the whole file and verify with
  `openssl pkeyutl -verify -pubin -inkey release.pub -rawin -in FILE -sigfile FILE.sig`
  (exactly what `install.sh` does).
- The agents in this directory are built with `.dev/release-key/release.pub` embedded
  (`make build-agent AGENT_RELEASE_PUBKEY_FILE=...` temporarily swaps it into
  `agent/internal/release/release.pub`, the file the agent embeds), so self-update
  verification can be tested end to end. **Never** distribute binaries built or
  signed with the development key.
- `VERSION` comes from `git describe --tags --match 'v*' --dirty`
  (`v0.0.0-<hash>[-dirty]` before the first tag); override with
  `make release-dir VERSION=v0.1.0-dev`.
- The assembly logic lives in `deploy/release/assemble-agent-release.sh` and is shared
  with the release workflow.

### 2.6 Enrolling a local agent (unprivileged)

In production `install.sh` installs the agent as root (`/usr/local/bin/zenitdeck-agent`,
`/etc/zenitdeck/agent.json`, `/var/lib/zenitdeck`). For development it runs as your
user with its own paths.

The agent only enrolls against an **https** panel URL (the enrollment request carries
the one-time token and the CA fingerprint pins the panel certificate). For this flow
run the panel with TLS from its internal CA instead of `insecure` (browsers will warn
about the certificate; agents pin the CA):

```bash
sed -e 's#"public_url": "http://#"public_url": "https://#' -e 's#"insecure": true#"insecure": false#' \
  .dev/panel.json > .dev/panel-tls.json
set -a; . .dev/panel.env; set +a
dist/zenitdeck-panel --config .dev/panel-tls.json serve
```

1. Log in at <https://localhost:8080>, open *Servers → Add server* and create an
   enroll token (single use, TTL 1 h). The dialog shows the token (`zdt_…`), the CA
   fingerprint (`sha256:…`) and the install one-liner.
2. Enroll and run the agent from the release directory (or `make build-agent`):

```bash
AGENT=dist/zenitdeck-agent-linux-$(go env GOARCH)
mkdir -p .dev/agent

$AGENT enroll --panel https://localhost:8080 --token 'zdt_...' --ca 'sha256:...' \
  --config .dev/agent/agent.json --state-dir .dev/agent/state

$AGENT run --config .dev/agent/agent.json --state-dir .dev/agent/state
```

`enroll` generates the Ed25519 key locally (it never leaves `.dev/agent/state`), sends
a CSR with the token, stores the issued client certificate and writes the panel
section of `agent.json`. `run` opens the mTLS control stream to `localhost:8443`; the
server shows up as online, and Ping and Inventory can be triggered from the server
detail page. Capabilities that need root (packages, firewall, users) fail when running
unprivileged; switch them off in the `policy` section of `.dev/agent/agent.json`.
The token can also be passed as `ZENITDECK_ENROLL_TOKEN` instead of `--token`
(keeps it out of the process list and shell history; see `$AGENT enroll -h`).

To test the real installer in a VM or container instead, use the one-liner shown in
the UI (`curl -fsSL https://<panel>/install.sh | sudo bash -s -- --token … --ca …`);
it needs `releases_dir` populated by `make release-dir` and a TLS certificate the
target trusts for the download (or `curl -k` for a throwaway test).

## 3. Code generation

```bash
make gen          # buf generate (Go: proto/gen), sqlc generate (panel/internal/db/sqlc), npm run gen (frontend)
make check-gen    # regenerate and fail on any diff (CI)
```

Generated code is committed. After changing a `.proto` file or SQL query, run
`make gen` and commit the result together with the change. Generator versions are
pinned in the `Makefile` (`make tools`) because their output is part of the diff.

## 4. Tests

```bash
make test         # Go (all modules, -race) + frontend unit tests
make test-go      # Go only
make test-short   # Go unit tests only (-short skips testcontainers based tests)
make test-frontend
make vuln         # govulncheck for all modules
```

- Go tests are table-driven and live next to the code.
- Integration tests use testcontainers-go and need a running Docker daemon
  (PostgreSQL/TimescaleDB image `timescale/timescaledb:2.17.2-pg16`). They are skipped
  with `-short`.
- `panel/internal/server` contains the end-to-end test `TestEndToEndRealAgent`: it
  starts TimescaleDB, runs the panel in-process (public listener with an internal-CA
  certificate, agent gateway on a second free port), builds the real agent from
  `agent/cmd/zenitdeck-agent` and runs `enroll` and `run` as subprocesses with
  temporary `--config`/`--state-dir`. It checks enrollment with CA pinning, ONLINE
  with inventory, metrics (`GetLatest`, `WatchLatest`, `QueryRange`), `PingServer`,
  OFFLINE after killing the agent, ONLINE after a restart, rejection after
  `DeleteServer` and the audit chain. It also covers the Phase 1 features without
  root, systemd or a package manager (`e2e_features_test.go`): unit listing maps the
  missing D-Bus to `FailedPrecondition`, journal query and live follow read a fake
  `journalctl` (`services.journal.journalctl_path`), a refresh job ends failed on an
  agent with `packages.manager: "none"`, a logical cluster with a read-only sysctl
  drift check and maintenance windows, a web terminal (ticket, `/ws/terminal`
  WebSocket via `github.com/coder/websocket`, login shell of the current user in a
  PTY, recording) and a `server_offline` alert sent to a fake Telegram Bot API
  (`alerts.telegram.api_base_url` plus `alerts.notify.ca_file`). Run it alone with
  `cd panel && go test -run TestEndToEndRealAgent ./internal/server/`.
  `e2e_phase2_test.go` adds Phase 1.8/1.9 and Phase 2: accounts (policy `users: false`
  maps to `FailedPrecondition`, SSH key library with fingerprint check, rejection of
  private keys and duplicates, role checks), firewall (observe error, a plan without an
  SSH rule warns `ssh_blocked`, apply without `force` refused, templates) and Kubernetes:
  it builds the real `cluster-agent` binary, imports a cluster, checks the served import
  manifest, runs the agent with the enrollment token against a fake apiserver
  (`httptest`, client-go protobuf decoding), waits for ONLINE through the tunnel on the shared gateway listener, and
  proxies a kubeconfig request (`zdk_` token) with impersonation
  `zenitdeck:user:<name>` / `zenitdeck:role:<role>`.
- `deploy/config/panel.example.json` is the complete field reference:
  `TestExampleIsComplete` in `panel/internal/config` walks the `json` tags of the
  config structs by reflection and fails if a field is missing in the example (or the
  example contains an unknown one). Add new fields there together with the code.
- Frontend unit tests run with the Angular test builder (Vitest); E2E tests with
  Playwright under `panel-frontend/e2e`.

## 5. Linting

```bash
make lint                  # golangci-lint (all modules), buf lint + format, frontend lint, helm lint
make lint-go LINT_MODULES=proto
make lint-proto
make lint-frontend
make lint-helm
```

### 5.1 golangci-lint

The configuration is `/.golangci.yml` (golangci-lint **v2** format), shared by all
modules; `make lint-go` runs it per module.

golangci-lint refuses to analyse modules that target a newer Go version than the one
it was built with. Prebuilt release binaries and distribution packages are often built
with an older Go, so install it with the workspace toolchain:

```bash
GOTOOLCHAIN=go1.27.4 go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0
golangci-lint version   # must say "built with go1.27.x"
```

(`make tools` does exactly this.) The CI uses `golangci-lint-action` with
`install-mode: goinstall` for the same reason.

Enabled linters: govet, staticcheck, errcheck, ineffassign, unused, gosec, revive
(basic rule set), misspell, bodyclose, errorlint, gocritic (default checks); formatters
gofmt and goimports. Excluded gosec rules are justified inline in `.golangci.yml`.
Generated code (`proto/gen`, `panel/internal/db/sqlc`) is not linted.

## 6. Packaging

| Target | Output |
|---|---|
| `make build-panel` | `dist/zenitdeck-panel` (host platform, frontend embedded; `SKIP_FRONTEND=1` for API only) |
| `make build-panel-release` | `dist/zenitdeck-panel-linux-{amd64,arm64}` |
| `make build-agent` | `dist/zenitdeck-agent-linux-{amd64,arm64}` (`AGENT_PLATFORMS` to change) |
| `make build-release-sign` | `dist/zenitdeck-release-sign` (keygen / sign / verify) |
| `make build-cli` | `dist/zenitdeck` (CLI, host platform; commands and flags: [cli.md](cli.md)) |
| `make build-cli-release` | `dist/zenitdeck-cli-{linux,darwin}-{amd64,arm64}`, `dist/zenitdeck-cli-windows-amd64.exe` (`CLI_PLATFORMS` to change) |
| `make release-dir` | signed local releases directory, see [2.5](#25-local-agent-release-directory) |
| `make docker` | image `ghcr.io/zenit-hosting-de/zenitdeck-panel:<version>` |
| `make docker-cluster-agent` | cluster agent image `zenitdeck-cluster-agent:<version>` (`CLUSTER_AGENT_IMAGE`; deploy by digest) |
| `make docker-check` | BuildKit build checks of the panel and cluster agent Dockerfiles without building |
| `make panel-deploy-bundle` | `dist/zenitdeck-panel-deploy-<version>.tar.gz` (units, install/backup/restore/uninstall helpers, Compose setup) |
| `make dist` | complete release asset set in `dist/assets` like the release workflow (panel, CLI, agents, releases tarball, deploy bundle, one signed `SHA256SUMS`), dev key, verified with `verify-release.sh` |
| `make lint-shell` | shellcheck of `deploy/` scripts and of the rendered agent `install.sh` (skipped without shellcheck) |
| `make compose-check` | renders `deploy/compose` with `setup.sh` in a temp directory and runs `docker compose config` (needs root/sudo) |
| `make clean` | removes `dist/` and build output (keeps `.dev/`) |

All Go binaries are static (`CGO_ENABLED=0`), built with `-trimpath`, and get version
and commit injected via `-ldflags -X` (`AGENT_VERSION_PKG` / `PANEL_VERSION_PKG`).

### 6.1 Deployment artifacts (`deploy/`)

| Path | Purpose |
|---|---|
| `deploy/docker/panel.Dockerfile` | Multi-stage image: Node (frontend) → Go (panel) → `distroless/static:nonroot`; ports 8080 (HTTP) and 8443 (agents). Context filter: `panel.Dockerfile.dockerignore`. |
| `deploy/systemd/zenitdeck-panel.service` | Hardened unit for a dedicated VM (dedicated user `zenitdeck`, `ProtectSystem=strict`, database URL via `EnvironmentFile=/etc/zenitdeck/panel.env`, master key file `/etc/zenitdeck/master.key`); `serve` applies migrations on start. |
| `deploy/systemd/zenitdeck-panel-backup.{service,timer}` | Daily backup (database dump + configuration without the master key) via `zenitdeck-panel-backup`. |
| `deploy/install/` | Operator scripts: `install-panel.sh` (verified install/upgrade on a VM, optional local PostgreSQL/TimescaleDB and Caddy; installs itself as `zenitdeck-panel-install` for updates), `uninstall-panel.sh`, `zenitdeck-panelctl` (admin commands as the service user), `zenitdeck-panel-backup`, `zenitdeck-panel-restore`, `verify-release.sh`. |
| `deploy/compose/` | Docker Compose setup (TimescaleDB + panel, file secrets, read-only container) with `setup.sh`. |
| `deploy/release/` | `assemble-agent-release.sh`, `sign-release-assets.sh` (one signed `SHA256SUMS` over all assets), `make-panel-deploy-bundle.sh`. |
| `deploy/test/` | Install test harness (systemd host image, prebuilt panel image, agent install and API smoke tests), see below. |
| `deploy/systemd/zenitdeck-agent.service` | Reference copy of the unit written by `install.sh` (root, `Restart=always`, hardening compatible with all agent features). |
| `deploy/config/panel.example.json`, `panel.env.example` | Configuration and secret templates. |
| `deploy/helm/zenitdeck` | Helm chart: single replica (`Recreate`), ConfigMap `panel.json`, secrets from `existingSecret`, HTTP Service + optional Ingress, separate agent Service (`LoadBalancer`, TLS passthrough required), non-root read-only root filesystem. |

The agent port must never sit behind a TLS terminating proxy (only TCP/SNI
passthrough), otherwise client certificate authentication cannot work.

Operators install, back up, update and remove the panel following
[INSTALL.md](INSTALL.md) (VM, Docker Compose, Helm) and the agents following
[INSTALL-AGENT.md](INSTALL-AGENT.md).

Against a local http-only dev panel, the agent `install.sh` needs `--allow-http`
(downloads are https-only otherwise). Fill a dev panel's `releases_dir` with
`zenitdeck-panel releases import --dir .dev/releases --public-key .dev/release-key/release.pub dist/releases`
(or point `releases_dir` at `dist/releases` from `make release-dir`).

Install test harness (`deploy/test/`, needs Docker; not part of `make test`):
`make dist` (or `deploy/test/make-release-assets.sh VERSION DIR` after the release
builds) produces the signed asset set; `panel-prebuilt.Dockerfile` packs a locally built
panel binary into the runtime image (when `make docker` cannot download modules);
`agent-install-test.sh` installs and enrolls agents in systemd containers
(`systemd-host.Dockerfile`, needs a cgroup v2 host for Arch) against a running panel;
`api-smoke.sh` checks login with TOTP and enrollment tokens;
`panel-install-test.sh IMAGE dist/assets` runs `install-panel.sh --with-local-db` in a
systemd container (first install, update run, wrong fingerprint refused).

The panel unit only owns `/var/lib/zenitdeck/releases`. Do not run a node agent on
the panel host with the default paths: the agent keeps its private key in
`/var/lib/zenitdeck` (0700, root), which also blocks the panel user from reaching
`releases`. For that setup move the panel to `/var/lib/zenitdeck-panel` (see the
comment in the unit).

## 7. CI and releases

Branches: `develop` is the integration branch (feature branches and Dependabot PRs
target it), `main` is the default and release branch. Releases are only built from
commits on `main` (merge `develop` into `main`, then "Run workflow" on Release).

- `.github/workflows/ci.yml` (push to `main`/`develop`, pull requests against them,
  manual "Run workflow"): Go tests per module with Docker (testcontainers),
  golangci-lint, generated-code check, `buf lint`/`format`/`breaking`, frontend lint/test/build/audit, Helm lint, builds incl. a dev-signed
  release asset set (`make dist`) and Dockerfile checks, shellcheck of the deploy
  scripts and the rendered `install.sh`, `systemd-analyze verify` of the units,
  Docker Compose validation, govulncheck. The Go test jobs set
  `TESTCONTAINERS_RYUK_DISABLED=true` (ephemeral runners; avoids flaky reaper
  start-up failures). Also callable as a reusable workflow (`workflow_call`): the
  release workflow uses it as its gate.
- `.github/workflows/release.yml` (tag push `v*` or `workflow_dispatch`, "Run workflow"
  with input `version`, e.g. `v1.2.3` or `v1.2.3-rc.1`):
  1. preflight: checks that the `RELEASE_SIGNING_KEY` secret is set and valid, the
     version format, that the tag does not exist yet (dispatch) and that the commit is
     on the default branch; derives `release.pub` and the fingerprint from the secret
     (`zenitdeck-release-sign pubkey`);
  2. runs the complete CI (`ci.yml` as reusable workflow) on exactly that commit;
  3. builds agents (amd64/arm64) with the derived production public key embedded,
     the release-sign tool and the panel binaries; signs every agent binary and
     `SHA256SUMS` with the secret (handed to `zenitdeck-release-sign` as
     `ZENITDECK_RELEASE_KEY`, never written to disk) and verifies the signatures;
  4. builds and pushes the multi-arch panel and cluster agent images to `ghcr.io`
     (the image name is lowercased first, the repository owner may contain capitals)
     with the workflow's `GITHUB_TOKEN`;
     for public repositories also signs them keyless with cosign and attaches SPDX
     SBOM attestations (skipped for private repositories, the digests are covered by
     the signed `SHA256SUMS`);
  5. writes one `SHA256SUMS` over all assets (panel, CLI, agents, releases tarball,
     panel deploy bundle, `install-panel.sh`, `verify-release.sh`, SBOMs, image
     references) and signs it (`deploy/release/sign-release-assets.sh`);
  6. on dispatch creates the tag (only now, after CI passed and everything is
     signed), then the GitHub release with the assets, `release.pub`, the
     fingerprint and the install command in the release notes; versions with a
     suffix (`-rc.1`) are marked as prerelease.

The only required repository setting is the secret `RELEASE_SIGNING_KEY` (content of
`release.key`: one base64 line, Ed25519 seed; not `release.pub`). There is no separate
public-key secret or variable: everything else is derived from it. The signing jobs
use the environment `release`, which GitHub creates on the first run; protection rules (required reviewers) are
optional. The workflow embeds the derived public key into the agents in place of the
committed development key `agent/internal/release/release.pub`.
Generate the production key pair offline, outside the repository:

```bash
make release-key RELEASE_KEY_DIR=~/zenitdeck-release-key
```

Store `release.key` only in the GitHub secret and an offline backup; it must never be
on the panel host (SECURITY.md 4.10).
