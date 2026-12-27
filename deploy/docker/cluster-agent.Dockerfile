# syntax=docker/dockerfile:1
#
# ZenitDeck cluster agent image (docs/cluster-agent.md): static Go binary on
# distroless, non-root, suitable for a read-only root file system.
# Build from the repository root:
#   docker build -f deploy/docker/cluster-agent.Dockerfile --build-arg VERSION=v0.1.0 -t zenitdeck-cluster-agent .
# The build context is filtered by deploy/docker/cluster-agent.Dockerfile.dockerignore.

ARG GO_VERSION=1.27.5

# ------------------------------------------------------------------- build
FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-alpine AS build
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
ARG COMMIT=unknown
# GOWORK=off: the module only needs ./proto (replace directive), not the
# other workspace modules.
ENV GOTOOLCHAIN=auto CGO_ENABLED=0 GOWORK=off
WORKDIR /src
COPY proto/ proto/
COPY cluster-agent/go.mod cluster-agent/go.sum cluster-agent/
RUN --mount=type=cache,target=/go/pkg/mod \
    cd cluster-agent && go mod download
COPY cluster-agent/ cluster-agent/
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    cd cluster-agent \
 && GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
      -ldflags "-s -w -X github.com/zenit-hosting-de/zenitdeck/cluster-agent/internal/version.Version=${VERSION} -X github.com/zenit-hosting-de/zenitdeck/cluster-agent/internal/version.Commit=${COMMIT}" \
      -o /out/zenitdeck-cluster-agent ./cmd/zenitdeck-cluster-agent

# ----------------------------------------------------------------- runtime
FROM gcr.io/distroless/static-debian12:nonroot
ARG VERSION=dev
LABEL org.opencontainers.image.title="zenitdeck-cluster-agent" \
      org.opencontainers.image.description="ZenitDeck cluster agent: authenticating tunnel from the panel to the Kubernetes API" \
      org.opencontainers.image.source="https://github.com/zenit-hosting-de/zenitdeck" \
      org.opencontainers.image.version="${VERSION}"
COPY --from=build /out/zenitdeck-cluster-agent /usr/local/bin/zenitdeck-cluster-agent
# distroless nonroot user; the agent writes nothing to the file system.
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/zenitdeck-cluster-agent"]
CMD ["run", "--config", "/etc/zenitdeck-cluster-agent/config.json"]
