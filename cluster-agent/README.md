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

Tunnel lifetime and shutdown (`internal/conn`):

- Open tunnels (watch, exec/attach, port-forward) are independent of the
  control session. Each tunnel has its own `Tunnel` stream and holds a
  reference to the gRPC connection it was opened on; that connection is only
  closed when the control session and all tunnels on it ended. A control
  stream reconnect (network error, certificate renewal) therefore does not
  cut running tunnels on the agent side. (The panel gateway currently still
  ends an agent's tunnels when its control stream closes.)
- On SIGTERM/SIGINT the agent refuses new tunnels (`TunnelAck` with reason
  `cluster agent shutting down`), keeps the control stream and heartbeats up
  (the panel drops the tunnels of a disconnected agent), sends a `shutdown`
  event and waits for the open tunnels to end, at most
  `tunnel.shutdown_grace_seconds` (default 25, 0-600). Then the remaining
  tunnels are closed (`TunnelClose` with the same reason), their streams are
  canceled after at most 2s more if the panel does not end them, and the
  control stream is closed (at most about grace + 3s in total). A certificate
  renewal during the drain is stored but does not reconnect the control
  stream. Without open tunnels it stops immediately. Keep grace + 3s below
  the pod's `terminationGracePeriodSeconds` (default 30) so the drain ends
  before kubelet sends SIGKILL. A second signal terminates at once.
