// Package containers is the panel side of Docker/Podman management on
// standalone servers (Phase 3 step 1).
//
// Components:
//
//   - Service: validated container operations (list, inspect, start/stop/
//     restart/remove, images, volumes, networks, stats, compose up/down/ps,
//     registry digest) executed as signed agent actions with per-operation
//     timeouts (Config). Every parameter is validated before it is signed
//     (validate.go, SECURITY.md 4.3); the agent validates again and calls the
//     runtime CLI/API with argument arrays only.
//   - Agent / GatewayAgent: the transport. GatewayAgent sends actions with
//     gateway.Execute and maps errors (ErrNotConnected, ErrRejected). The
//     mapping of Request/Response to the agent proto lives behind Codec;
//     ProtoCodec implements it for proto/zenitdeck/agent/v1/containers.proto
//     (ActionEnvelope field 80 "containers", ActionResult fields 80-89). The
//     compose file is converted from YAML to JSON before signing (the agent
//     enforces its own compose policy on exactly the signed bytes).
//     StreamAction builds the ContainerLogs / ContainerExec authorizations
//     of the logs/exec data streams.
//   - AnalyzeCompose: parses a compose file, rejects file references (build,
//     env_file, extends, include) and detects privileged features (privileged,
//     host namespaces, cap_add, devices, unconfined security options, bind
//     mounts of sensitive host paths). Privileged stacks need an explicit
//     override (allow_privileged + fresh second factor in the API).
//   - Library: the stack library (migration 00016_containers.sql). The
//     environment of a stack is sealed with the panel Sealer (AAD
//     "compose_stacks:env_enc:<id>"); only the variable names are stored in
//     clear text. Deploy queues one JobComposeDeploy per server atomically
//     with the compose_deployments rows and the audit entry (Hooks.Audit).
//   - Runner: job handlers. JobComposeDeploy runs "compose up" on one server
//     (lease policy fail: the outcome of an interrupted deploy is unknown; no
//     automatic retry). JobImageUpdateCheck compares the repo digests of the
//     images of running containers with the registry digest reported by the
//     agent (OpRegistryDigest; servers whose agent lacks it are reported as
//     skipped).
//
// Restart-loop alerts are produced by alerts.RestartLoopSource from the
// agent's container events (panel/internal/alerts/container_restarts.go).
package containers
