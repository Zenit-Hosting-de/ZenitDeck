# ZenitDeck build entry point.
#
# Every target is safe to run from the repository root. Tool locations, the version
# string, output directories and cross-compile targets can be overridden on the
# command line, e.g. `make build-agent VERSION=v0.1.0 AGENT_PLATFORMS=linux/arm64`.
#
# Required tools (see docs/DEVELOPMENT.md): go (toolchain from go.work is fetched
# automatically), buf, sqlc, protoc-gen-go, protoc-gen-go-grpc, protoc-gen-connect-go,
# golangci-lint v2 built with the go1.27 toolchain, node 22 + npm, docker, helm.

SHELL       := bash
.SHELLFLAGS := -eu -o pipefail -c
.DEFAULT_GOAL := help
MAKEFLAGS   += --no-builtin-rules

# Go-installed tools live in $(go env GOPATH)/bin; make them visible to recipes.
GOBIN_DIR := $(shell go env GOPATH 2>/dev/null)/bin
export PATH := $(GOBIN_DIR):$(PATH)

GO            ?= go
BUF           ?= buf
SQLC          ?= sqlc
GOLANGCI_LINT ?= golangci-lint
NPM           ?= npm
DOCKER        ?= docker
HELM          ?= helm
# Prefix for steps that need root (compose-check); empty when already root.
SUDO          ?= $(if $(filter 0,$(shell id -u)),,sudo)

# VERSION: nearest v* tag (plus -N-gHASH when ahead), or v0.0.0-<hash> before the
# first tag; "-dirty" is appended for uncommitted changes.
# Computed once (simply expanded) unless given on the command line or environment.
ifeq ($(origin VERSION),undefined)
VERSION := $(shell \
	v=$$(git describe --tags --match 'v*' --dirty 2>/dev/null) || \
	v=v0.0.0-$$(git rev-parse --short HEAD 2>/dev/null || echo unknown)$$(git diff --quiet HEAD 2>/dev/null || echo -dirty); \
	echo $$v)
endif
ifeq ($(origin COMMIT),undefined)
COMMIT := $(shell git rev-parse HEAD 2>/dev/null || echo unknown)
endif

# Go modules: every top-level directory with a go.mod (proto, agent, cluster-agent, panel).
MODULES ?= $(patsubst %/go.mod,%,$(wildcard */go.mod))

DIST_DIR     ?= dist
RELEASES_DIR ?= $(DIST_DIR)/releases

# Build flags shared by all release binaries. Version and commit are injected with
# -X into the package-level string variables named below (a name that does not exist
# in a binary is silently ignored by the linker, so these can be overridden freely).
GO_BUILD_ENV   := CGO_ENABLED=0
GO_BUILD_FLAGS ?= -trimpath
MODULE_PREFIX  := github.com/zenit-hosting-de/zenitdeck
AGENT_VERSION_PKG ?= $(MODULE_PREFIX)/agent/internal/version
PANEL_VERSION_PKG ?= $(MODULE_PREFIX)/panel/internal/version
AGENT_LDFLAGS  := -s -w -X $(AGENT_VERSION_PKG).Version=$(VERSION) -X $(AGENT_VERSION_PKG).Commit=$(COMMIT)
PANEL_LDFLAGS  := -s -w -X $(PANEL_VERSION_PKG).Version=$(VERSION) -X $(PANEL_VERSION_PKG).Commit=$(COMMIT)

PANEL_PKG := ./cmd/zenitdeck-panel
PANEL_BIN := $(DIST_DIR)/zenitdeck-panel
PANEL_PLATFORMS ?= linux/amd64 linux/arm64

# zenitdeck CLI (panel module): API tokens, servers, updates, kubeconfig.
CLI_PKG       := ./cmd/zenitdeck
CLI_BIN       := $(DIST_DIR)/zenitdeck
CLI_PLATFORMS ?= linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64

AGENT_PKG       := ./cmd/zenitdeck-agent
AGENT_PLATFORMS ?= linux/amd64 linux/arm64
# The agent embeds the release public key (PEM, Ed25519) from this file via go:embed
# and verifies install/self-update artifacts against it. The committed file is a
# development key. Set AGENT_RELEASE_PUBKEY_FILE to build with another key: the file
# is swapped in for the build only and restored afterwards.
AGENT_EMBEDDED_PUBKEY     := agent/internal/release/release.pub
AGENT_RELEASE_PUBKEY_FILE ?=

RELEASE_SIGN_PKG := ./cmd/zenitdeck-release-sign
RELEASE_SIGN_BIN := $(DIST_DIR)/zenitdeck-release-sign
# Development release key used by `make release-dir`. Production releases are signed
# in CI with the RELEASE_SIGNING_KEY secret (exported to the signer as
# ZENITDECK_RELEASE_KEY), never with this key.
# .dev/ holds local secrets (dev release key, panel.env); it is made self-ignoring
# (.dev/.gitignore containing "*") so nothing in it can be committed by accident.
DEV_DIR          := .dev
DEV_KEY_DIR      ?= $(DEV_DIR)/release-key
RELEASE_KEY      ?= $(DEV_KEY_DIR)/release.key
RELEASE_PUB      ?= $(DEV_KEY_DIR)/release.pub

FRONTEND_DIR := panel-frontend
WEB_DIST_DIR := panel/internal/web/dist
HAVE_FRONTEND := $(wildcard $(FRONTEND_DIR)/package.json)

IMAGE        ?= ghcr.io/zenit-hosting-de/zenitdeck-panel
DOCKERFILE   ?= deploy/docker/panel.Dockerfile
CLUSTER_AGENT_IMAGE      ?= zenitdeck-cluster-agent
CLUSTER_AGENT_DOCKERFILE ?= deploy/docker/cluster-agent.Dockerfile
CHART_DIR    := deploy/helm/zenitdeck

# Pinned tool versions installed by `make tools` (generated code depends on them).
BUF_VERSION                   ?= v1.76.0
SQLC_VERSION                  ?= v1.31.1
GOOSE_VERSION                 ?= v3.30.2
PROTOC_GEN_GO_VERSION         ?= v1.36.12
PROTOC_GEN_GO_GRPC_VERSION    ?= v1.6.2
PROTOC_GEN_CONNECT_GO_VERSION ?= v1.21.1
GOLANGCI_LINT_VERSION         ?= v2.15.0
# Tools must be compiled with the workspace toolchain (golangci-lint refuses to lint
# modules targeting a newer Go than it was built with).
TOOLCHAIN ?= $(shell sed -n 's/^toolchain //p' go.work)

.PHONY: help
help: ## Show this help.
	@awk 'BEGIN {FS = ":.*##"; printf "Targets (VERSION=$(VERSION)):\n"} /^[a-zA-Z0-9_.-]+:.*##/ {printf "  \033[36m%-18s\033[0m %s\n", $$1, $$2}' $(MAKEFILE_LIST)

.PHONY: version
version: ## Print the computed version.
	@echo $(VERSION)

## ------------------------------------------------------------------- tools

.PHONY: tools
tools: ## Install pinned code generators and linters into $(GOBIN_DIR).
	GOTOOLCHAIN=$(TOOLCHAIN) $(GO) install github.com/bufbuild/buf/cmd/buf@$(BUF_VERSION)
	GOTOOLCHAIN=$(TOOLCHAIN) $(GO) install github.com/sqlc-dev/sqlc/cmd/sqlc@$(SQLC_VERSION)
	GOTOOLCHAIN=$(TOOLCHAIN) $(GO) install github.com/pressly/goose/v3/cmd/goose@$(GOOSE_VERSION)
	GOTOOLCHAIN=$(TOOLCHAIN) $(GO) install google.golang.org/protobuf/cmd/protoc-gen-go@$(PROTOC_GEN_GO_VERSION)
	GOTOOLCHAIN=$(TOOLCHAIN) $(GO) install google.golang.org/grpc/cmd/protoc-gen-go-grpc@$(PROTOC_GEN_GO_GRPC_VERSION)
	GOTOOLCHAIN=$(TOOLCHAIN) $(GO) install connectrpc.com/connect/cmd/protoc-gen-connect-go@$(PROTOC_GEN_CONNECT_GO_VERSION)
	GOTOOLCHAIN=$(TOOLCHAIN) $(GO) install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)

## ---------------------------------------------------------------- generate

.PHONY: gen gen-proto gen-sqlc gen-frontend
gen: gen-proto gen-sqlc gen-frontend ## Regenerate protobuf, sqlc and frontend API code.

gen-proto:
	$(BUF) generate

gen-sqlc:
	cd panel && $(SQLC) generate

gen-frontend: $(if $(HAVE_FRONTEND),$(FRONTEND_DIR)/node_modules)
ifneq ($(HAVE_FRONTEND),)
	cd $(FRONTEND_DIR) && $(NPM) run --if-present gen
else
	@echo "skip gen-frontend: $(FRONTEND_DIR) not present"
endif

.PHONY: check-gen
check-gen: gen ## Fail if generated code is out of date.
	@git diff --exit-code -- proto/gen panel/internal/db/sqlc $(FRONTEND_DIR)/src/gen 2>/dev/null \
		|| { echo "generated code is stale: run 'make gen' and commit"; exit 1; }
	@test -z "$$(git status --porcelain -- proto/gen panel/internal/db/sqlc $(FRONTEND_DIR)/src/gen)" \
		|| { git status --porcelain -- proto/gen panel/internal/db/sqlc $(FRONTEND_DIR)/src/gen; echo "untracked generated files"; exit 1; }

## -------------------------------------------------------------------- lint

.PHONY: lint lint-go lint-proto lint-frontend lint-helm lint-shell
lint: lint-go lint-proto lint-frontend lint-helm lint-shell ## Run all linters.

lint-go: ## golangci-lint per Go module (LINT_MODULES=proto to restrict).
	@for m in $(or $(LINT_MODULES),$(MODULES)); do \
		echo "==> golangci-lint $$m"; \
		(cd $$m && $(GOLANGCI_LINT) run --config ../.golangci.yml ./...); \
	done

lint-proto:
	$(BUF) lint
	$(BUF) format --diff --exit-code

lint-frontend: $(if $(HAVE_FRONTEND),$(FRONTEND_DIR)/node_modules)
ifneq ($(HAVE_FRONTEND),)
	cd $(FRONTEND_DIR) && $(NPM) run --if-present lint
else
	@echo "skip lint-frontend: $(FRONTEND_DIR) not present"
endif

lint-helm:
	@if command -v $(HELM) >/dev/null; then \
		$(HELM) lint --strict $(CHART_DIR) && \
		$(HELM) template zenitdeck $(CHART_DIR) >/dev/null; \
	else echo "skip lint-helm: helm not installed"; fi

# Shell scripts shipped to operators (install, backup, release) and the rendered
# agent install.sh (TestInstallScriptLint runs shellcheck on it).
SHELL_SCRIPTS := $(wildcard deploy/install/* deploy/release/*.sh deploy/compose/setup.sh deploy/test/*.sh deploy/monitoring/check-metrics.sh)
SHELLCHECK    ?= shellcheck

lint-shell: ## shellcheck for deploy scripts and the rendered install.sh (skipped without shellcheck).
	@if ! command -v $(SHELLCHECK) >/dev/null 2>&1; then echo "skip lint-shell: shellcheck not installed"; exit 0; fi; \
	$(SHELLCHECK) $(SHELL_SCRIPTS) && \
	cd panel && $(GO) test -count=1 -run 'TestInstallScriptLint' ./internal/web/

## -------------------------------------------------------------------- test

.PHONY: test test-go test-short test-frontend
test: test-go test-frontend ## Run all tests (integration tests need docker).

test-go: ## go test -race per module.
	@for m in $(MODULES); do \
		echo "==> go test $$m"; \
		(cd $$m && $(GO) test -race -count=1 ./...); \
	done

test-short: ## Unit tests only (skips testcontainers based tests).
	@for m in $(MODULES); do (cd $$m && $(GO) test -short -count=1 ./...); done

test-frontend: $(if $(HAVE_FRONTEND),$(FRONTEND_DIR)/node_modules)
ifneq ($(HAVE_FRONTEND),)
	@# `npm test` runs `ng test --watch=false` (single run, suitable for CI).
	cd $(FRONTEND_DIR) && $(NPM) test
else
	@echo "skip test-frontend: $(FRONTEND_DIR) not present"
endif

# End-to-end agent self-update and rollback test in systemd containers (Docker, images
# from deploy/test/systemd-host.Dockerfile; dev release key). Not part of `make test`.
SELFUPDATE_IMAGES ?= zd-host-debian12 zd-host-rocky9
.PHONY: test-agent-selfupdate
test-agent-selfupdate: $(RELEASE_KEY) ## Agent self-update + rollback on real systemd hosts (Docker).
	deploy/test/agent-selfupdate-test.sh $(SELFUPDATE_IMAGES)

.PHONY: vuln
vuln: ## govulncheck for every module (installs govulncheck on demand).
	@# Built with the workspace toolchain: a govulncheck built with an older Go cannot
	@# load packages (and the standard library) that need the newer language version.
	@for m in $(MODULES); do (cd $$m && GOTOOLCHAIN=$(TOOLCHAIN) $(GO) run golang.org/x/vuln/cmd/govulncheck@v1.10.0 ./...) || exit 1; done

## ------------------------------------------------------------------- build

.PHONY: build build-frontend build-panel build-agent build-cli build-release-sign
build: build-panel build-agent build-cli ## Build panel (with embedded frontend), agents and the CLI.

$(FRONTEND_DIR)/node_modules: $(FRONTEND_DIR)/package-lock.json
	cd $(FRONTEND_DIR) && $(NPM) ci
	@touch $@

build-frontend: ## Production build of the Angular frontend.
ifneq ($(HAVE_FRONTEND),)
	$(MAKE) $(FRONTEND_DIR)/node_modules
	cd $(FRONTEND_DIR) && $(NPM) run build
else
	@echo "skip build-frontend: $(FRONTEND_DIR) not present"
endif

# embed-frontend copies panel-frontend/dist/<project>/browser into the panel's embed
# directory while keeping the tracked .gitkeep. With SKIP_FRONTEND=1 the embed
# directory is only cleaned (API-only panel build, no frontend build needed).
.PHONY: embed-frontend
embed-frontend: $(if $(SKIP_FRONTEND),,build-frontend)
	@mkdir -p $(WEB_DIST_DIR)
	@find $(WEB_DIST_DIR) -mindepth 1 ! -path '$(WEB_DIST_DIR)/.gitkeep' -delete
	@touch $(WEB_DIST_DIR)/.gitkeep
ifeq ($(SKIP_FRONTEND),)
ifneq ($(HAVE_FRONTEND),)
	@src=$$(ls -d $(FRONTEND_DIR)/dist/*/browser 2>/dev/null | head -n1); \
	test -n "$$src" || { echo "no $(FRONTEND_DIR)/dist/<project>/browser found"; exit 1; }; \
	echo "embedding $$src"; cp -R "$$src"/. $(WEB_DIST_DIR)/
endif
endif

build-panel: embed-frontend ## Build dist/zenitdeck-panel for the host platform (SKIP_FRONTEND=1: no UI).
	@mkdir -p $(DIST_DIR)
	cd panel && $(GO_BUILD_ENV) $(GO) build $(GO_BUILD_FLAGS) \
		-ldflags '$(PANEL_LDFLAGS)' -o $(abspath $(PANEL_BIN)) $(PANEL_PKG)

# build-panel-release produces dist/zenitdeck-panel-<os>-<arch> for PANEL_PLATFORMS.
.PHONY: build-panel-release
build-panel-release: embed-frontend ## Cross-compile the panel for PANEL_PLATFORMS (release artifacts).
	@mkdir -p $(DIST_DIR)
	@for p in $(PANEL_PLATFORMS); do \
		os=$${p%/*}; arch=$${p#*/}; out=$(abspath $(DIST_DIR))/zenitdeck-panel-$$os-$$arch; \
		echo "==> $$out"; \
		(cd panel && $(GO_BUILD_ENV) GOOS=$$os GOARCH=$$arch $(GO) build $(GO_BUILD_FLAGS) \
			-ldflags '$(PANEL_LDFLAGS)' -o $$out $(PANEL_PKG)); \
	done

build-cli: ## Build the zenitdeck CLI (dist/zenitdeck) for the host platform.
	@mkdir -p $(DIST_DIR)
	cd panel && $(GO_BUILD_ENV) $(GO) build $(GO_BUILD_FLAGS) \
		-ldflags '$(PANEL_LDFLAGS)' -o $(abspath $(CLI_BIN)) $(CLI_PKG)

# build-cli-release produces dist/zenitdeck-cli-<os>-<arch>[.exe] for CLI_PLATFORMS.
.PHONY: build-cli-release
build-cli-release: ## Cross-compile the zenitdeck CLI for CLI_PLATFORMS (release artifacts).
	@mkdir -p $(DIST_DIR)
	@for p in $(CLI_PLATFORMS); do \
		os=$${p%/*}; arch=$${p#*/}; ext=; if [ "$$os" = windows ]; then ext=.exe; fi; \
		out=$(abspath $(DIST_DIR))/zenitdeck-cli-$$os-$$arch$$ext; \
		echo "==> $$out"; \
		(cd panel && $(GO_BUILD_ENV) GOOS=$$os GOARCH=$$arch $(GO) build $(GO_BUILD_FLAGS) \
			-ldflags '$(PANEL_LDFLAGS)' -o $$out $(CLI_PKG)); \
	done

# build-agent produces dist/zenitdeck-agent-linux-<arch> for every AGENT_PLATFORMS entry.
build-agent: ## Cross-compile the node agent (linux/amd64, linux/arm64).
	@mkdir -p $(DIST_DIR)
	@if [ -n "$(AGENT_RELEASE_PUBKEY_FILE)" ] && ! cmp -s "$(AGENT_RELEASE_PUBKEY_FILE)" $(AGENT_EMBEDDED_PUBKEY); then \
		echo "embedding release public key $(AGENT_RELEASE_PUBKEY_FILE)"; \
		cp $(AGENT_EMBEDDED_PUBKEY) $(DIST_DIR)/.embedded-release.pub.orig; \
		trap 'mv -f $(DIST_DIR)/.embedded-release.pub.orig $(AGENT_EMBEDDED_PUBKEY)' EXIT; \
		cp "$(AGENT_RELEASE_PUBKEY_FILE)" $(AGENT_EMBEDDED_PUBKEY); \
	fi; \
	for p in $(AGENT_PLATFORMS); do \
		os=$${p%/*}; arch=$${p#*/}; out=$(abspath $(DIST_DIR))/zenitdeck-agent-$$os-$$arch; \
		echo "==> $$out"; \
		(cd agent && $(GO_BUILD_ENV) GOOS=$$os GOARCH=$$arch $(GO) build $(GO_BUILD_FLAGS) \
			-ldflags '$(AGENT_LDFLAGS)' -o $$out $(AGENT_PKG)); \
	done

build-release-sign: ## Build the release signing tool for the host platform.
	@mkdir -p $(DIST_DIR)
	cd agent && $(GO_BUILD_ENV) $(GO) build $(GO_BUILD_FLAGS) \
		-ldflags '$(AGENT_LDFLAGS)' -o $(abspath $(RELEASE_SIGN_BIN)) $(RELEASE_SIGN_PKG)

## ----------------------------------------------------------------- release

$(DEV_DIR)/.gitignore:
	@mkdir -p $(DEV_DIR)
	@chmod 700 $(DEV_DIR)
	@echo '*' > $@

$(RELEASE_KEY): | build-release-sign $(DEV_DIR)/.gitignore
	@mkdir -p $(dir $(RELEASE_KEY))
	@chmod 700 $(dir $(RELEASE_KEY))
	$(RELEASE_SIGN_BIN) keygen -private $(RELEASE_KEY) -public $(RELEASE_PUB)

# Production release key: generated once, offline, into RELEASE_KEY_DIR (outside the
# repository, never committed). The only thing the release workflow needs is the
# content of release.key as the repository secret RELEASE_SIGNING_KEY; the public key
# and its fingerprint are derived from it in CI.
RELEASE_KEY_DIR ?= $(HOME)/zenitdeck-release-key
REPO_ROOT       := $(abspath .)

.PHONY: release-key
release-key: build-release-sign ## Generate the production release key in RELEASE_KEY_DIR (default ~/zenitdeck-release-key).
	@dir=$$(realpath -m -- "$(RELEASE_KEY_DIR)"); \
	case "$$dir/" in "$(REPO_ROOT)/"*) \
		echo "release-key: RELEASE_KEY_DIR=$$dir is inside the repository; choose a directory outside it, e.g. make release-key RELEASE_KEY_DIR=$$HOME/zenitdeck-release-key" >&2; exit 1;; \
	esac; \
	if [ -e "$$dir/release.key" ]; then \
		echo "release-key: $$dir/release.key exists, keeping it (delete it first to create a new key; that is a key rotation)." >&2; \
	else \
		(umask 077 && mkdir -p -- "$$dir"); \
		$(RELEASE_SIGN_BIN) keygen -private "$$dir/release.key" -public "$$dir/release.pub" >/dev/null; \
	fi; \
	fp=$$($(RELEASE_SIGN_BIN) pubkey -key-file "$$dir/release.key" -fingerprint); \
	repo=$$(git remote get-url origin 2>/dev/null | sed -E 's#^(https://[^/]+/|git@[^:]+:)##; s#\.git$$##; s#^git/##'); \
	echo; \
	echo "Release key:  $$dir/release.key (secret, mode 0600 - keep an offline backup)"; \
	echo "Public key:   $$dir/release.pub"; \
	echo "Fingerprint:  $$fp"; \
	echo; \
	echo "Next step: store the key as the repository secret RELEASE_SIGNING_KEY"; \
	echo "  GitHub: Settings -> Secrets and variables -> Actions -> New repository secret"; \
	echo "          Name: RELEASE_SIGNING_KEY   Secret: the content of $$dir/release.key"; \
	echo "  or with the GitHub CLI:"; \
	echo "          gh secret set RELEASE_SIGNING_KEY $${repo:+--repo $$repo }< $$dir/release.key"; \
	echo "Then: Actions -> Release -> Run workflow -> version vX.Y.Z (docs/RELEASES.md)."

.PHONY: release-dir
# Assembles a releases directory as the panel serves it (releases_dir in panel.json),
# layout documented in deploy/release/assemble-agent-release.sh (same script as CI).
# Agents are built with the dev public key embedded, so self-update can be tested
# end to end. Never ship artifacts signed with the dev key.
release-dir: build-release-sign $(RELEASE_KEY) ## Build a signed local releases directory for testing.
	$(MAKE) build-agent AGENT_RELEASE_PUBKEY_FILE=$(RELEASE_PUB)
	deploy/release/assemble-agent-release.sh -o $(RELEASES_DIR) -v $(VERSION) \
		-s $(RELEASE_SIGN_BIN) -k $(RELEASE_KEY) -p $(RELEASE_PUB) \
		$(foreach p,$(AGENT_PLATFORMS),$(DIST_DIR)/zenitdeck-agent-$(subst /,-,$(p)))

# Panel deploy bundle (systemd units, install/backup/restore/uninstall helpers,
# Compose setup) as published with every release; install-panel.sh needs it.
PANEL_DEPLOY_BUNDLE := $(DIST_DIR)/zenitdeck-panel-deploy-$(VERSION).tar.gz
ASSETS_DIR          ?= $(DIST_DIR)/assets

.PHONY: panel-deploy-bundle
panel-deploy-bundle: ## Pack dist/zenitdeck-panel-deploy-<version>.tar.gz.
	deploy/release/make-panel-deploy-bundle.sh $(PANEL_DEPLOY_BUNDLE)

.PHONY: dist
# dist assembles the complete release asset set like .github/workflows/release.yml
# (panel, CLI, agents, installer, agent releases tarball, deploy bundle, release.pub and one
# signed SHA256SUMS over everything). Signed with the dev key unless RELEASE_KEY and
# RELEASE_PUB are overridden; never publish dev-key artifacts.
dist: build-panel-release build-cli-release release-dir ## Complete signed release asset set in dist/assets (dev key).
	rm -rf -- $(ASSETS_DIR)
	mkdir -p $(ASSETS_DIR)
	cp $(DIST_DIR)/zenitdeck-panel-linux-* $(DIST_DIR)/zenitdeck-cli-* $(ASSETS_DIR)/
	cp $(RELEASES_DIR)/agent/$(VERSION)/zenitdeck-agent-linux-* $(ASSETS_DIR)/
	cp $(RELEASE_PUB) $(ASSETS_DIR)/release.pub
	cp deploy/install/install-panel.sh deploy/install/verify-release.sh $(ASSETS_DIR)/
	tar --owner=0 --group=0 --numeric-owner -C $(RELEASES_DIR) \
		-czf $(ASSETS_DIR)/zenitdeck-agent-releases-$(VERSION).tar.gz .
	deploy/release/make-panel-deploy-bundle.sh $(ASSETS_DIR)/zenitdeck-panel-deploy-$(VERSION).tar.gz
	deploy/release/sign-release-assets.sh -d $(ASSETS_DIR) -s $(RELEASE_SIGN_BIN) \
		-p $(RELEASE_PUB) -k $(RELEASE_KEY)
	fp="sha256:$$(openssl pkey -pubin -in $(RELEASE_PUB) -outform DER | sha256sum | cut -d' ' -f1)"; \
	deploy/install/verify-release.sh -f "$$fp" -d $(ASSETS_DIR) $$(cd $(ASSETS_DIR) && ls zenitdeck-* install-panel.sh verify-release.sh | grep -v '\.sig$$')

## ------------------------------------------------------------------ docker

.PHONY: docker docker-check docker-cluster-agent compose-check
docker: ## Build the panel container image.
	$(DOCKER) build -f $(DOCKERFILE) \
		--build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) \
		--label org.opencontainers.image.revision=$(COMMIT) \
		-t $(IMAGE):$(VERSION) .

docker-check: ## Validate the Dockerfiles (BuildKit build checks, no build).
	$(DOCKER) build --check -f $(DOCKERFILE) .
	$(DOCKER) build --check -f $(CLUSTER_AGENT_DOCKERFILE) .

docker-cluster-agent: ## Build the cluster agent container image (deploy by digest).
	$(DOCKER) build -f $(CLUSTER_AGENT_DOCKERFILE) \
		--build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) \
		--label org.opencontainers.image.revision=$(COMMIT) \
		-t $(CLUSTER_AGENT_IMAGE):$(VERSION) .

# compose-check renders deploy/compose with setup.sh in a scratch directory and
# validates the result with "docker compose config" (no containers are started).
# setup.sh chowns the secrets to the container users, so this needs root (sudo).
compose-check: ## Validate the Docker Compose setup (setup.sh + docker compose config).
	@if ! $(DOCKER) compose version >/dev/null 2>&1; then echo "skip compose-check: docker compose not available"; exit 0; fi; \
	tmp=$$(mktemp -d); trap '$(SUDO) rm -rf -- "$$tmp"' EXIT; \
	cp deploy/compose/compose.yaml deploy/compose/setup.sh "$$tmp"/; \
	cd "$$tmp" && $(SUDO) ./setup.sh --version v0.0.0 --public-url https://deck.example.org >/dev/null && \
	$(SUDO) $(DOCKER) compose config -q && echo "compose-check: ok"

## ------------------------------------------------------------------- clean

.PHONY: clean
clean: ## Remove build output (keeps the dev release key).
	rm -rf $(DIST_DIR) $(FRONTEND_DIR)/dist
	@find $(WEB_DIST_DIR) -mindepth 1 ! -path '$(WEB_DIST_DIR)/.gitkeep' -delete 2>/dev/null || true
