// Package kubedist implements the cluster types "k3s" and "rke2"
// (docs/ARCHITECTURE.md 4.3, 6.2, 6.4, 8 and 8.1): provisioning of new
// Kubernetes clusters on managed servers through their node agents.
//
// Both distributions share one implementation (Provider) and differ only in
// their Distribution description (versions, CNIs, ingress, ports, services).
//
// # Planning, not execution
//
// The provider plans operations as ordered steps (Plan); the panel package
// panel/internal/provisioning stores, confirms and executes them as a job and
// owns the secrets. Plans never contain secrets: join tokens, S3 credentials
// and the bootstrap manifest are filled in by the executor at run time
// (NodeOp fields tagged json:"-").
//
//   - PlanCreate (8.1): first control-plane server installs with cluster_init
//     -> read join token (stored encrypted by the executor) -> further
//     control-plane servers one by one (etcd membership changes are serialized)
//     -> workers in parallel -> wait for all nodes Ready -> install the cluster
//     agent via ApplyBootstrapManifest on the first server (manifest from a
//     ManifestRenderer, see panel/internal/provisioning) -> memberships.
//   - PlanJoin: control-plane servers one by one, workers in parallel, then
//     memberships. Workers only ever receive the agent token, never the server
//     token (SECURITY.md 5.2).
//   - PlanRemove (destructive): delete the node object on a remaining
//     control-plane server (k3s/RKE2 remove the etcd member), uninstall on the
//     server, remove the membership. Cordon/drain is NOT part of this milestone:
//     the plan carries a warning; drain the node first (node management).
//   - PlanUpgrade: safety snapshot, control-plane servers one by one (each
//     followed by a NodeStatus health check), then workers in batches of the
//     rollout strategy (health check after every batch, MaxFailures tolerated).
//   - PlanBackup: one EtcdSnapshot on the first reachable control-plane server.
//   - PlanRestore (destructive): stop all control-plane servers, restore on the
//     server holding the snapshot (or any for S3), rejoin the other servers one
//     by one, wait for all nodes.
//   - Preflight runs KubernetesAction.Preflight on every member (NodeAgent) and
//     aggregates it with panel side checks (online, OS, architecture,
//     resources, node names, role counts, existing memberships).
//   - Status runs NodeStatus on a control-plane server.
//
// # Agent actions
//
// The agent protocol (KubernetesAction, ActionEnvelope oneof 70-79) is written
// by another builder. This package depends only on the neutral NodeOp/OpResult
// model and the NodeAgent interface; the adapter mapping NodeOp to
// agentv1.KubernetesAction lives in the wiring (see NodeAgent).
package kubedist
