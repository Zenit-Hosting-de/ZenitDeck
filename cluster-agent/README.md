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
