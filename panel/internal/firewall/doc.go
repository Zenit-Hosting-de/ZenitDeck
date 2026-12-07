// Package firewall implements firewall management of servers (Phase 1 step
// 9, docs/ARCHITECTURE.md 3.4, SECURITY.md 4.3/4.6): a backend neutral
// ruleset model (the agent renders it for nftables, ufw or firewalld),
// strict validation, lockout analysis, templates, the rollback protected
// apply job and the drift kind "firewall" for logical clusters.
//
// # Model
//
// A Ruleset has an input policy (accept/drop), an optional forward policy and
// ordered rules (first match wins; unmatched outgoing traffic is accepted;
// loopback and established/related traffic are always accepted by the
// agent). Normalize validates strictly (directions, verdicts, protocols,
// ports 1..65535 merged and sorted, addresses parsed with net/netip and
// written canonically, interface names, comment charset/length, limits from
// Config) and derives stable rule ids from the rule content.
//
// # Lockout analysis
//
// Analyze simulates first-match evaluation for the traffic ZenitDeck depends
// on: incoming SSH (Config.SSHPorts), the outgoing agent connection to the
// panel (Config.PanelPort/PanelAddresses) and, on Kubernetes nodes, the
// k3s/RKE2 ports (Config.KubernetesPorts, both directions). A flow is
// "blocked" if no address can pass, "restricted" if only some addresses or
// interfaces can. Warnings of the agent's own FirewallPlan are merged in.
// Applying a ruleset with warnings is a dangerous action: the API demands
// force, confirm_name and a fresh second factor (panel/internal/firewallapi).
//
// # Apply job ("firewall.apply")
//
//  1. StartApply stores the apply (state planned) and enqueues the job in the
//     caller's transaction (together with the audit entry). A partial unique
//     index allows one planned/applied apply per server.
//  2. The job reads the current state (snapshot for later reverts), then
//     sends FirewallApply with rollback_after. A rejection fails the apply.
//  3. State applied, rollback_deadline = start + rollback_after. The panel
//     closes the agent's control stream (Agent.Disconnect) and waits for the
//     agent to reconnect (ConnectionEvents, polling IsConnected as fallback)
//     until rollback_deadline - ConfirmMargin.
//  4. FirewallConfirm over the new connection (the agent accepts it only on a
//     connection established after the apply). Success: confirmed.
//  5. No reconnect / no confirmation: the agent restores the previous ruleset
//     by itself. The job waits until the deadline passed and the agent is
//     back, reads the state and marks the apply rolled_back (raising the
//     agent event "firewall_rolled_back" for alert rules) or failed. If the
//     agent does not come back within RollbackDetectTimeout the apply fails
//     as "unverified"; Observe (GetFirewall) and HandleAgentEvent (agent
//     event "firewall_rollback") resolve it later.
//
// The job is registered with LeaseFail: after a panel crash the outcome is
// unknown and the job fails; without confirmation the agent rolls back.
package firewall
