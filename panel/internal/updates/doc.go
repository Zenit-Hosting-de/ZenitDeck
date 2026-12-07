// Package updates implements OS package updates per server (Phase 1 step 4):
// cached update lists with security updates highlighted, installation now or
// scheduled, reboot-required detection and reboots.
//
// # Components
//
//   - Runner: job handlers for the panel job engine (package jobs):
//     "updates.refresh" (refresh metadata, list upgrades, reboot status; store in
//     server_updates), "updates.install" (Upgrade with live progress, store the
//     summary in server_updates.last_upgrade, refresh, reboot per policy) and
//     "updates.reboot". Install and reboot use the LeaseFail crash policy (never
//     repeated blindly) and wait (retry) while another install/reboot job of the
//     same server runs or the agent reports "busy".
//   - Reboot sequence: RebootHook.BeforeReboot of all hooks, PackageAction
//     Reboot, wait for the agent to come back (ConnectionEvents if wired, else
//     polling IsConnected and the boot time of the agent's Hello inventory),
//     RebootHook.AfterReboot, refresh. Phase 2 registers a Kubernetes
//     cordon/drain hook with Runner.AddRebootHook.
//   - Scheduler: periodic, staggered refresh of all online servers.
//   - Service: the Connect handler of zenitdeck.api.v1.UpdateService. Reads are
//     read-only, refresh/install/cancel operator, RebootServer admin with
//     confirm_name and a fresh second factor (InstallUpdates with a reboot
//     policy other than NEVER requires the same unless
//     updates.install_reboot_requires_admin is false). Every write is audited;
//     enqueue and audit entry share one transaction. Job outcomes of install and
//     reboot are audited with actor "system".
//   - ProgressRouter: the gateway's ProgressSink; routes ActionProgress messages
//     by action id (and authenticated agent id) to the running job.
//   - Connections: optional broker for agent connect/disconnect events.
//
// The agent validates every parameter again (packages.proto); the panel
// validates strictly first (package names, modes, delays, schedule window).
package updates
