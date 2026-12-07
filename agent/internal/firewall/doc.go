// Package firewall shows and changes the host firewall through a
// backend-neutral model (FirewallRuleset in proto/zenitdeck/agent/v1/firewall.proto)
// rendered for nftables, ufw or firewalld (Phase 1 step 9,
// docs/SECURITY.md 4.3).
//
// # Backends
//
//   - nftables: the table "inet zenitdeck" (chains input/forward/output with
//     fixed base rules for established traffic, loopback and IPv6 neighbor
//     discovery) is replaced atomically via "nft -f" after "nft -c -f".
//     Foreign tables are listed read-only.
//   - ufw: rules tagged with the comment "zenitdeck:<id>[ <comment>]"; old
//     tagged rules are deleted by specification, new ones inserted with
//     "ufw prepend". Never "ufw reset".
//   - firewalld: rich rules in one zone with priorities in the managed band
//     [-32000, -31500) and zone target from input_policy; --permanent and
//     --reload.
//
// Rules read back from the backend are reported as managed only if they
// are exactly representable in the model; anything else (including managed
// rules modified by hand) is listed in FirewallState.foreign_rules.
//
// # Rollback guard
//
// Manager.Apply validates and renders the ruleset, runs the safety
// analysis (Analyze), takes a Snapshot, persists it in
// <state dir>/firewall/pending.json, schedules the fallback timer
// (SystemdFallback: "systemd-run --on-active" running
// "zenitdeck-agent firewall-rollback --apply-id <id>"), applies the ruleset
// and starts the in-process timer. Unless Manager.Confirm is called over a
// control connection whose generation (package conngen) is newer than the
// apply, the snapshot is restored at the deadline. A change still pending
// when the agent starts is restored by Manager.Start.
//
// # Safety analysis
//
// Analyze evaluates the ruleset first-match for probes: SSH ports (sshd -T,
// sshd_config, default 22) from any source, the outgoing TCP connection to
// the panel endpoint, and the Kubernetes ports of an installed k3s/RKE2
// (Config.KubernetesPorts). A certain block of the panel connection is
// blocking: Apply refuses it unless FirewallApply.force is set.
//
// All commands run with argument arrays through pkgmgr.Runner (never a
// shell); state changing commands are marked Isolate so that
// pkgmgr.SystemdRunRunner can run them outside the agent's sandbox.
package firewall
