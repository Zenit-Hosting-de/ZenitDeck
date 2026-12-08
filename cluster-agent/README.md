# zenitdeck-cluster-agent

The ZenitDeck cluster agent: an authenticating reverse proxy from the panel to
the Kubernetes API of the cluster it runs in. It connects outbound to the panel
(mTLS, pinned CA), registers itself with the one-time import token and serves
`K8S_TUNNEL` streams whose impersonation comes only from an Ed25519-signed
tunnel header. See [`docs/cluster-agent.md`](../docs/cluster-agent.md),
`docs/ARCHITECTURE.md` (2.3, 4.2, 5) and `docs/SECURITY.md` (4.4, 5.3).

```
zenitdeck-cluster-agent [run] [--config /etc/zenitdeck-cluster-agent/config.json]
zenitdeck-cluster-agent version
```

Packages: `internal/config` (config.json), `internal/state` (own Secret via
client-go), `internal/enroll` (registration), `internal/conn` (control stream,
tunnel opening), `internal/tunnelauth` (signed header verification),
`internal/kubeproxy` (reverse proxy), `internal/health`. The frame-to-net.Conn
adapter shared with the panel is `proto/tunnel`.

Tests: `go test ./cluster-agent/... ./proto/tunnel/ ./proto/security/`.

Request limits of the reverse proxy (`internal/kubeproxy`):

- Background access (`read_only_background`, the agent's own ServiceAccount
  without impersonation) and readonly mode only allow GET/HEAD reads without
  protocol upgrade and without the exec/attach/portforward/proxy
  subresources. Paths with encoded characters, backslashes or empty, `.` or
  `..` segments are not treated as reads.
- Background access to core/v1 Secrets (single, collection and legacy watch
  paths) is refused with 403, so the agent's own Secret (private key,
  certificate) can never leave the cluster through a tunnel.
- Request bodies are limited to 16 MiB (`DefaultMaxRequestBodyBytes`); larger
  bodies get 413. Upgraded streams (exec, attach, port-forward) are not
  affected.
