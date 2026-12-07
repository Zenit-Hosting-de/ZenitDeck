// Package k8sprov provisions k3s and RKE2 on the node (Phase 2 step 2,
// docs/ARCHITECTURE.md 4.3, 8, 8.1; docs/SECURITY.md 4.3). It implements the
// operations of agentv1.KubernetesAction; the action handler lives in
// agent/internal/actions/k8sprov and requires the local policy capability
// "kubernetes" (config.CapabilityKubernetes).
//
// Installation never runs the official install scripts (no curl | sh):
//
//  1. The sha256sum-<arch>.txt file and the release artifact (k3s binary or
//     the rke2.linux-<arch>.tar.gz tarball, optionally the airgap image
//     archive) are downloaded from the artifact base URL of the local
//     configuration (agent.json "kubernetes.<distro>.artifact_base_url",
//     e.g. a panel mirror). The SHA-256 must match the checksum file and,
//     if configured, a local pin (pinned_sha256 / require_pins) that does not
//     depend on the mirror.
//  2. The binary is installed atomically below install_dir (RKE2: only the
//     allowlisted tarball entries bin/rke2, bin/rke2-*.sh, share/rke2/...).
//  3. config.yaml is rendered from the validated structured fields
//     (RenderConfig; every string is a quoted, escaped YAML scalar, no raw
//     passthrough) and written with mode 0600. The systemd unit is rendered
//     by RenderUnit.
//  4. systemctl daemon-reload / enable / restart; Type=notify returns once
//     the node is up.
//
// Versions must be well-formed (v1.31.4+k3s1, v1.31.4+rke2r1) and match
// allowed_versions. Upgrades are rejected if they downgrade or skip a minor
// version.
//
// Secrets (join token, S3 secret key, bootstrap manifest) never appear in
// logs, progress messages or errors: progress messages are constant texts,
// S3 credentials are passed in the environment (never on the command line),
// the handler redacts all secret values of the action from errors (Redact),
// and the proto fields are marked debug_redact (note: the Go protobuf
// runtime does not honor it in String(), so actions and results must never
// be logged as text). The join token is only returned in the result of
// ReadJoinToken.
//
// All external programs are started with argument arrays through
// pkgmgr.Runner; no shell is involved. Do not wrap the runner with
// pkgmgr.SystemdRunRunner for this package: it passes the environment on the
// systemd-run command line, which would expose S3 credentials.
package k8sprov
