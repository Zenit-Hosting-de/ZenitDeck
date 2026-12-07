// Package gameservers is the panel side of gameservers on standalone servers
// (Phase 3 step 3): Minecraft, Palworld, Valheim, Rust, ... from the template
// catalog proto/gamecatalog (embedded JSON plus gameservers.template_dir).
//
// Components:
//
//   - Service: the instance registry (migration 00019_gameservers.sql) and
//     the agent operations. Every parameter is validated against the
//     template before an action is signed (the agent validates again):
//     instance name, version / Steam branch, setting values (global safe
//     character set plus the template schema) and port clashes with other
//     instances on the same server. Secret settings (passwords) are sent to
//     the agent only; the panel stores their keys. In the install job payload
//     they are sealed with the panel Sealer (AAD "gameservers.install:<job>").
//   - Agent / GatewayAgent: the transport (ActionEnvelope field 90
//     "gameservers", ActionResult fields 90-99).
//   - Jobs (RegisterJobs): gameservers.install, gameservers.update and
//     gameservers.uninstall (one attempt, lease policy fail: the outcome on
//     the agent is unknown after a crash) and gameservers.update_check
//     (installed build vs. latest build: SteamCMD build id of the branch from
//     "app_info_print", Minecraft: latest release of Mojang's version
//     manifest; lease policy requeue). RunScheduler queues the update check
//     every update_check.interval.
//
// The API (GameserverService) and the live console WebSocket live in
// panel/internal/gameserversapi.
package gameservers
