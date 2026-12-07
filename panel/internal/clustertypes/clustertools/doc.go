// Package clustertools is the shared base of the Phase 3 cluster type
// plugins (docs/ARCHITECTURE.md 8, docs/cluster-plugins.md):
//
//   - proxmox            panel/internal/clustertypes/proxmox
//   - ceph               panel/internal/clustertypes/ceph
//   - ha-keepalived      panel/internal/clustertypes/hakeepalived
//   - ha-patroni         panel/internal/clustertypes/hapatroni
//   - ha-redis-sentinel  panel/internal/clustertypes/haredis
//
// It provides the configuration (JSON section "cluster_plugins"), the Agent
// interface through which the providers run typed, signed ClusterToolAction
// messages (proto/zenitdeck/agent/v1/clustertools.proto, ActionEnvelope
// field 110, ActionResult fields 110-119) on member servers, the neutral plan
// model with its conversion to clustertypes.Plan and a golden rendering,
// member helpers (server ids, node names, roles), bounded parallel fan-out
// for status queries and a simple plan executor.
//
// # Planning and secrets
//
// Plans never contain secrets. Steps that need one at run time (the Proxmox
// root password of a password-mode join) list it in Step.Runtime; the
// executor fills it through a RuntimeFiller immediately before the step runs
// and never stores it.
//
// # Validation
//
// Parameters are validated here (ValidateAction) before an action is sent and
// again by the agent (SECURITY.md 4.3). The agent executes the tools only with
// argument arrays.
package clustertools
