// Package nodes is the Kubernetes node management of the panel (Phase 2
// step 4, docs/ARCHITECTURE.md 5.1, 6.4, 7):
//
//   - Service lists the nodes of a cluster (conditions, roles, versions,
//     capacity/allocatable, taints, labels, usage from metrics.k8s.io) with the
//     linked ZenitDeck server (k8s_memberships) and its online status and newest
//     metrics, and returns one node with its pods. Reads use the panel's
//     read-only background identity.
//   - Changes (cordon, uncordon, labels, taints) run impersonated as the acting
//     user (tunnel.Factory.UserConfig): Kubernetes RBAC decides, and the
//     Kubernetes audit log names the user. Clusters imported in mode readonly
//     refuse changes (ErrReadonly). Labels and taints of the Kubernetes domains
//     (Config.ProtectedLabelDomains / ProtectedTaintDomains) are protected.
//   - Drainer cordons a node and evicts its pods through the eviction API
//     (PodDisruptionBudgets enforced by the API server, HTTP 429 retried until
//     the timeout), ignores DaemonSet pods and static pod mirrors and refuses
//     pods with emptyDir data or without controller unless explicitly allowed.
//   - DrainJobs runs a drain as job "k8s.node_drain" on panel/internal/jobs
//     with one progress/log line per pod; the result is audited
//     (k8s.node.drain_result) in addition to the API request (k8s.node.drain).
//   - StepExecutor executes clustertypes.K8sOperation steps (cordon, drain,
//     uncordon, wait-node-ready, delete-node) of cluster workflows; together
//     with kubedist.AddDrainSteps it integrates drains into the upgrade and
//     remove flows of the k3s/RKE2 providers.
//
// Data read from the cluster is untrusted (SECURITY.md 5.3): strings are
// cleaned and bounded, maps and lists limited.
package nodes
