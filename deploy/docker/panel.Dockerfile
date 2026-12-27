# syntax=docker/dockerfile:1
#
# ZenitDeck panel image: Angular frontend + Go panel (frontend embedded) on distroless.
# Build from the repository root:
#   docker build -f deploy/docker/panel.Dockerfile --build-arg VERSION=v0.1.0 -t zenitdeck-panel .
# The build context is filtered by deploy/docker/panel.Dockerfile.dockerignore.

ARG NODE_VERSION=22
ARG GO_VERSION=1.27.5

# ---------------------------------------------------------------- frontend
FROM --platform=$BUILDPLATFORM node:${NODE_VERSION}-alpine AS frontend
WORKDIR /src/panel-frontend
COPY panel-frontend/package.json panel-frontend/package-lock.json ./
RUN --mount=type=cache,target=/root/.npm \
    npm ci --no-audit --no-fund
COPY panel-frontend/ ./
# Generated Connect clients (src/gen) are committed, so no buf/protoc is needed here.
RUN npm run build \
 && mkdir -p /out \
 && src="$(ls -d dist/*/browser | head -n1)" \
 && test -n "$src" \
 && cp -R "$src"/. /out/

# ------------------------------------------------------------------- panel
FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-alpine AS panel
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
ARG COMMIT=unknown
ENV GOTOOLCHAIN=auto CGO_ENABLED=0
WORKDIR /src
# Module manifests first for better layer caching. go.work references every module,
# so all of them must be present for workspace resolution.
COPY go.work go.work.sum ./
COPY proto/go.mod proto/go.sum proto/
COPY agent/go.mod agent/go.sum agent/
COPY cluster-agent/go.mod cluster-agent/go.sum cluster-agent/
COPY panel/go.mod panel/go.sum panel/
RUN --mount=type=cache,target=/go/pkg/mod \
    cd panel && go mod download
COPY proto/ proto/
COPY agent/ agent/
COPY cluster-agent/ cluster-agent/
COPY panel/ panel/
COPY --from=frontend /out/ panel/internal/web/dist/
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    cd panel \
 && GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
      -ldflags "-s -w -X github.com/zenit-hosting-de/zenitdeck/panel/internal/version.Version=${VERSION} -X github.com/zenit-hosting-de/zenitdeck/panel/internal/version.Commit=${COMMIT}" \
      -o /out/zenitdeck-panel ./cmd/zenitdeck-panel \
 && mkdir -p /out/var/lib/zenitdeck/releases /out/etc/zenitdeck

# ----------------------------------------------------------------- runtime
FROM gcr.io/distroless/static-debian12:nonroot
ARG VERSION=dev
LABEL org.opencontainers.image.title="zenitdeck-panel" \
      org.opencontainers.image.description="ZenitDeck management panel for Linux servers and Kubernetes" \
      org.opencontainers.image.source="https://github.com/zenit-hosting-de/zenitdeck" \
      org.opencontainers.image.version="${VERSION}"
COPY --from=panel /out/zenitdeck-panel /usr/local/bin/zenitdeck-panel
# State directory (mirrored agent releases) owned by the distroless nonroot user 65532.
COPY --from=panel --chown=65532:65532 /out/var/lib/zenitdeck /var/lib/zenitdeck
COPY --from=panel /out/etc/zenitdeck /etc/zenitdeck
USER 65532:65532
# 8080: UI/API/enrollment (HTTP or HTTPS, see http.insecure); 8443: mTLS agent gateway.
EXPOSE 8080 8443
VOLUME ["/var/lib/zenitdeck"]
# distroless has no shell or curl: the binary probes its own /healthz.
HEALTHCHECK --interval=30s --timeout=10s --start-period=60s --retries=3 \
    CMD ["/usr/local/bin/zenitdeck-panel", "healthcheck"]
ENTRYPOINT ["/usr/local/bin/zenitdeck-panel"]
# Without --config the panel reads /etc/zenitdeck/panel.json if present; every value
# can also be set via ZENITDECK_* environment variables.
CMD ["serve"]
