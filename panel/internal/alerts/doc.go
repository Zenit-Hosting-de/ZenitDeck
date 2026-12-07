// Package alerts implements alerting (Phase 1 step 6): threshold and event
// rules, the evaluator with its pending -> firing -> resolved state machine,
// notification channels (SMTP, Discord, Telegram) and the AlertService
// Connect API.
//
// Components:
//
//   - Evaluator: every alerts.evaluation_interval it loads rules, servers,
//     labels, silences, maintenance windows and open alerts, reads the newest
//     1 minute metric aggregate (server_metrics_1m) and the newest disk usage
//     per filesystem, and advances the alerts table. Agent events
//     (EventSource) drive unit_failed / agent_event rules. The evaluator is
//     the only writer of alert state; it must run in exactly one panel
//     instance.
//   - Notifier: queue with workers, retry with exponential backoff (Retry-After
//     honored), a token bucket per channel and text/template messages
//     (German defaults, overridable in alerts.templates). Delivery failures
//     are logged, never audited.
//   - Service: apiv1connect.AlertServiceHandler. Rule, channel and silence
//     changes, acknowledgements and channel tests are audited with their
//     result. Channel secrets are sealed with the panel Sealer (AAD
//     "alert_channels:secret_enc:<id>") and never returned.
//   - EventHub: non-blocking bridge from the agent gateway to the evaluator.
//   - Hub: fan-out of alert state changes for WatchAlerts.
//
// Maintenance: PGMaintenance reads servers.maintenance_until when the column
// exists (maintenance milestone); alerts of servers in maintenance and
// silenced alerts still change state but send no notifications.
//
// Agent events: the agent reports a failed systemd unit as
// Event{kind: "unit_failed", attributes: {"unit": "<name>.service"}} and its
// recovery as Event{kind: "unit_recovered", attributes: {"unit": ...}}; the
// agent re-sends either event on its next poll when it could not deliver it,
// so a unit_failed alert resolves on recovery without waiting for
// auto_resolve. With policy.packages the agent reports
// Event{kind: "reboot_required", attributes: {"reasons", "truncated"}} and
// Event{kind: "reboot_not_required"} on changes; the latter resolves open
// agent_event alerts of kind reboot_required on that server. Any other kind
// can be matched by an agent_event rule.
package alerts
