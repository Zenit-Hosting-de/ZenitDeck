// Package clustertools runs the node-local tools of the Phase 3 cluster
// types (ARCHITECTURE.md 8, providers proxmox, ceph, ha-keepalived,
// ha-patroni, ha-redis-sentinel): Proxmox VE (pvecm/pvesh), Ceph (ceph
// --format json), keepalived (rendered configuration + status), Patroni
// (local REST API via net/http) and Redis Sentinel (redis-cli).
//
// Security (docs/SECURITY.md 4.3, 4.6):
//
//   - Programs are started only with argument arrays and the absolute paths
//     of the agent configuration (agent.json "clustertools"), with a minimal
//     environment (LANG=C). There is no shell and no free text: every
//     parameter is validated against a strict pattern (ValidateAction).
//   - Destructive operations carry a confirmation the agent checks again:
//     PveDelNode.confirm = node, CephOsdPurge.confirm = "osd.<id>". Before
//     removing a Proxmox node the agent requires quorum and that the node is
//     offline and not local; before purging an OSD it requires the OSD to be
//     down and out and "ceph osd safe-to-destroy" to report it safe.
//   - Proxmox join: the peer's root password travels only inside the signed
//     action and is written to the stdin of "pvecm add" (never argv, files,
//     logs or errors); the peer certificate is pinned by fingerprint. As an
//     alternative, use_ssh joins over existing SSH key trust.
//   - keepalived.conf is rendered from a fixed template (no scripts, no
//     free-form blocks), tested with "keepalived -t -f <candidate>" when the
//     binary is present, backed up and replaced atomically (rename in the
//     same directory). auth_pass is masked in results.
//   - Patroni: only base URLs listed in clustertools.patroni.allowed_urls
//     (loopback by default), no redirects, no proxy, bounded responses; basic
//     auth credentials come from a local file.
//   - Redis Sentinel: the password comes from a local file and is passed via
//     REDISCLI_AUTH, never on the command line.
//   - The local configuration can disable single tools (<tool>.enabled) and
//     forbid all state changes (read_only), independent of the panel.
package clustertools
