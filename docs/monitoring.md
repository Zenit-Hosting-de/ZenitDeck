# Monitoring des Panels (Prometheus, Grafana)

Das Panel exportiert eigene Prometheus-Metriken (Agents, API, Jobs, Backups,
Datenbank-Pool, Zertifikate, Rate-Limits, Prozess). Unter `deploy/monitoring/`
liegt ein Bündel zum direkten Einsatz:

| Datei | Zweck |
|---|---|
| `prometheus/prometheus.yml` | Beispiel-Scrape-Konfiguration (systemd-Installation, auskommentiert: Kubernetes) |
| `prometheus/rules/zenitdeck-panel.rules.yml` | Alarmregeln |
| `prometheus/tests/zenitdeck-panel.rules.test.yml` | Unit-Tests der Regeln (`promtool test rules`) |
| `grafana/dashboards/zenitdeck-panel.json` | Dashboard (UID `zenitdeck-panel`, provisionierbar) |
| `grafana/provisioning/dashboards/zenitdeck.yml` | Grafana-Dashboard-Provider |
| `grafana/provisioning/datasources/prometheus.yml` | Beispiel-Datenquelle |
| `check-metrics.sh` | Prüft, dass jede verwendete Metrik im Code existiert |

Die Metriken der Agents auf den verwalteten Servern laufen nicht über
Prometheus, sondern über die Metrik-Ingestion des Panels in TimescaleDB.

## Metrik-Endpunkt und Absicherung

Das Panel liefert `GET /metrics` auf einem **eigenen Klartext-HTTP-Listener**,
getrennt vom öffentlichen HTTPS-Listener:

- Konfiguration `telemetry.listen`, Standard `127.0.0.1:9100`.
- Umgebungsvariable `ZENITDECK_TELEMETRY_LISTEN`; der Wert `off` schaltet den
  Listener ab.
- Der Listener hat **keine Authentifizierung und kein TLS**. Er gehört auf
  Loopback oder in ein internes Netz, das nur Prometheus erreicht (Firewall).
  Im Helm-Chart `config.telemetry.listen: ":9100"` setzen; dann ist
  `networkPolicy.metricsFrom` Pflicht und muss auf die Prometheus-Pods
  beschränkt werden.
- Der Handler bricht nach 10 s ab. Gauges, die beim Scrape aus der Datenbank
  gelesen werden (`zenitdeck_jobs_queued`, `zenitdeck_rollouts_active`,
  `zenitdeck_servers_security_updates_pending`, `zenitdeck_servers_registered`,
  `zenitdeck_k8s_clusters_registered`, `zenitdeck_backup_jobs_overdue`),
  sind durch `jobs.metrics_query_timeout` (Standard 2 s) begrenzt. Scheitert
  die Abfrage, fehlt die Serie im Scrape (Alarm `ZenitDeckScrapeQueriesFailing`).

Läuft Prometheus auf einem anderen Host, den Listener nicht auf `0.0.0.0`
öffnen, sondern einen Reverse-Proxy mit TLS und Client-Zertifikat oder
Basic-Auth davorsetzen bzw. Prometheus über einen SSH-/WireGuard-Tunnel
anbinden. Metriken enthalten keine Geheimnisse, aber Prozedurnamen,
Zertifikatsablaufdaten und Lastinformationen.

## Einrichtung

Prometheus (gleicher Host wie das Panel):

```sh
install -d /etc/prometheus/rules
install -m 0644 deploy/monitoring/prometheus/prometheus.yml /etc/prometheus/
install -m 0644 deploy/monitoring/prometheus/rules/*.rules.yml /etc/prometheus/rules/
promtool check config /etc/prometheus/prometheus.yml
systemctl reload prometheus
```

Der Scrape-Job muss `zenitdeck-panel` heißen: die Regeln filtern danach.
Mehrere Panel-Instanzen werden als eigene Targets eingetragen; die Regeln
summieren über `instance`. Für Alertmanager den Block `alerting` in
`prometheus.yml` einkommentieren.

Grafana:

```sh
install -d /var/lib/grafana/dashboards/zenitdeck
install -m 0644 deploy/monitoring/grafana/dashboards/zenitdeck-panel.json /var/lib/grafana/dashboards/zenitdeck/
install -m 0644 deploy/monitoring/grafana/provisioning/dashboards/zenitdeck.yml /etc/grafana/provisioning/dashboards/
# nur falls noch keine Prometheus-Datenquelle existiert:
install -m 0644 deploy/monitoring/grafana/provisioning/datasources/prometheus.yml /etc/grafana/provisioning/datasources/
systemctl restart grafana-server
```

Das Dashboard wählt die Datenquelle über die Variable `datasource` und filtert
über `instance`; es lässt sich auch per „Import“ in der Oberfläche laden.

## Exportierte Metriken

Alle Panel-Metriken tragen das Präfix `zenitdeck_`. Definiert in
`panel/internal/telemetry` (Großteil), `panel/internal/backups/metrics.go`,
`panel/internal/k8s/tunnel/metrics.go`, `panel/internal/apitokens` und
`panel/internal/alerts/backup_events.go`. Zusätzlich registriert das Panel die
Standard-Collectoren `go_*` und `process_*`.

| Bereich | Metriken |
|---|---|
| Build | `build_info` |
| Agents | `agents_connected`, `servers_registered`, `agent_tcp_connections`, `agent_connections_total{result}`, `agent_connections_rejected_total{reason}`, `agent_disconnects_total{reason}`, `agent_heartbeat_timeouts_total`, `agent_cert_renewals_total{result}`, `agent_messages_dropped_total{kind}`, `agent_db_errors_total{op}`, `actions_total{kind,result}`, `enroll_registrations_total{result}` |
| Cluster-Agents | `cluster_agents_connected`, `k8s_clusters_registered`, `cluster_agent_connections_rejected_total`, `cluster_agent_messages_dropped_total{kind}`, `k8s_tunnels_total`, `k8s_tunnels_open` |
| Metrik-Ingestion | `metrics_samples_total`, `metric_samples_rejected_total`, `metrics_batches_total{result}`, `metrics_batches_rejected_total`, `metrics_ingest_duration_seconds`, `metrics_watch_subscribers`, `metrics_watch_dropped_total` |
| API | `rpc_requests_total{procedure,code}`, `rpc_duration_seconds`, `api_token_authentications_total{result}`, `audit_write_failures_total` |
| Jobs | `jobs_finished_total{kind,result}`, `job_duration_seconds`, `jobs_running`, `jobs_queued{kind}`, `jobs_lease_expired_total` |
| Rollouts, Updates, Drift | `rollouts_active{status}`, `rollouts_finished_total{status}`, `update_refreshes_total`, `update_installs_total{result}`, `servers_security_updates_pending`, `drift_checks_total`, `service_control_total{op,result}` |
| Backups | `backup_runs_finished_total{kind,result}`, `backup_scheduled_skipped_total`, `backup_scheduler_ticks_total`, `backup_scheduler_job_errors_total`, `backup_scheduler_last_success_timestamp_seconds`, `backup_jobs_overdue`, `backup_events_dropped_total` |
| Alarmierung | `alert_evaluations_total`, `alert_evaluation_duration_seconds`, `alert_last_evaluation_success_timestamp_seconds`, `alerts_open{state}`, `alert_notifications_total{channel_kind,result}`, `alert_notify_queue_length` |
| Terminal, Streams | `terminal_sessions_total`, `terminal_sessions_active`, `terminal_tickets_outstanding`, `data_streams`, `data_stream_open_failures_total` |
| Zertifikate | `certificate_not_after_timestamp_seconds{cert}`, `tls_reload_errors_total` |
| Datenbank-Pool | `db_pool_acquired_connections`, `db_pool_idle_connections`, `db_pool_total_connections`, `db_pool_max_connections`, `db_pool_constructing_connections`, `db_pool_acquires_total`, `db_pool_acquire_waits_total`, `db_pool_canceled_acquires_total`, `db_pool_acquire_duration_seconds_total`, `db_pool_acquire_wait_duration_seconds_total` |

Hilfetexte und genaue Label-Werte liefert `curl -s 127.0.0.1:9100/metrics`.

## Alarmregeln

Schwellen sind Startwerte und an die Größe der Installation anzupassen.
Zwei Regeln hängen an Intervallen der Panel-Konfiguration:
`ZenitDeckAlertEvaluationStale` (300 s) setzt `alerts.evaluation_interval`
unter 5 Minuten voraus (Standard 30 s), `ZenitDeckBackupSchedulerStale`
(600 s) `backups.scheduler_interval` unter 10 Minuten (Standard 1 min).
Wer die Intervalle erhöht, muss diese Schwellen mit anheben.
Schweregrad `critical` bedeutet: sofort handeln (Ausfall, Datenverlust,
Zertifikat läuft in Tagen ab).

| Gruppe | Alarme |
|---|---|
| Verfügbarkeit | `ZenitDeckPanelDown` (critical), `ZenitDeckPanelTargetMissing` (critical), `ZenitDeckPanelRestarting`, `ZenitDeckRPCServerErrors` (> 5 % Serverfehler) |
| Datenbank | `ZenitDeckAgentGatewayDBErrors`, `ZenitDeckMetricsIngestDBErrors`, `ZenitDeckAuditWriteFailures` (critical), `ZenitDeckAPITokenBackendUnavailable`, `ZenitDeckDBPoolSaturated`, `ZenitDeckDBPoolAcquireCanceled`, `ZenitDeckScrapeQueriesFailing` |
| Agents | `ZenitDeckAgentsOfflineRatio` (> 20 %), `ZenitDeckAllAgentsOffline` (critical), `ZenitDeckAgentHeartbeatTimeouts`, `ZenitDeckAgentCertificateRejections`, `ZenitDeckClusterAgentsOffline` |
| Jobs | `ZenitDeckJobFailures`, `ZenitDeckJobFailureRatioHigh` (critical, > 25 %), `ZenitDeckJobLeasesExpired`, `ZenitDeckJobQueueBacklog`, `ZenitDeckRolloutFailed`, `ZenitDeckRolloutPausedOnFailure`, `ZenitDeckUpdateInstallFailed` |
| Backups | `ZenitDeckBackupFailed` (critical), `ZenitDeckBackupJobsOverdue` (critical), `ZenitDeckBackupSchedulerStale` (critical), `ZenitDeckBackupSchedulerJobErrors`, `ZenitDeckBackupScheduledSkipped`, `ZenitDeckBackupEventsDropped` |
| Zertifikate | `ZenitDeckCertificateExpiringSoon` (< 14 Tage), `ZenitDeckCertificateExpiryCritical` (critical, < 3 Tage), `ZenitDeckTLSReloadErrors`, `ZenitDeckAgentCertRenewalErrors` |
| Rate-Limits | `ZenitDeckAPIRateLimitSpike`, `ZenitDeckLoginRateLimited` (möglicher Brute-Force auf Login/TOTP), `ZenitDeckAPITokenRateLimited`, `ZenitDeckAPITokenInvalidSpike`, `ZenitDeckEnrollAbuse`, `ZenitDeckMetricsIngestRateLimited`, `ZenitDeckAgentMessagesDropped`, `ZenitDeckClusterAgentMessagesDropped` |
| Alarmierung | `ZenitDeckAlertEvaluationStale` (critical), `ZenitDeckAlertNotificationsFailing` |

Hinweis zum Offline-Anteil: Das Panel liest die Gesamtzahl registrierter Server
(`zenitdeck_servers_registered`) und Kubernetes-Cluster
(`zenitdeck_k8s_clusters_registered`) beim Scrape direkt aus der Datenbank.
Da jede Panel-Instanz denselben Bestand meldet, aggregieren die Regeln über
`max(...)` und vergleichen dagegen die Summe der verbundenen Agents (`sum(...)`).
`ZenitDeckAgentsOfflineRatio` schlägt ab 5 registrierten Servern bei über 20 %
Offline-Anteil an, `ZenitDeckAllAgentsOffline` sobald mindestens ein Server
registriert und kein Agent verbunden ist, und `ZenitDeckClusterAgentsOffline`
sobald weniger Cluster-Agents verbunden als Cluster registriert sind. Scheitert
die Datenbankabfrage beim Scrape, fehlt die Serie statt `0` zu melden (kein
Fehlalarm auf fehlender Bestandszahl).

Die Regeln ergänzen die panel-internen Alarme (Alarmregeln im Panel, z. B. für
Server-Metriken); sie überwachen das Panel selbst.

## Prüfen

```sh
cd deploy/monitoring
./check-metrics.sh                       # jede Metrik aus Regeln/Dashboard existiert im Code
python3 -m json.tool grafana/dashboards/zenitdeck-panel.json >/dev/null
docker run --rm -v "$PWD/prometheus:/p:ro" -w /p --entrypoint /bin/promtool \
  prom/prometheus:latest check rules rules/zenitdeck-panel.rules.yml
docker run --rm -v "$PWD/prometheus:/p:ro" -w /p --entrypoint /bin/promtool \
  prom/prometheus:latest test rules tests/zenitdeck-panel.rules.test.yml
docker run --rm -v "$PWD/prometheus:/etc/prometheus:ro" --entrypoint /bin/promtool \
  prom/prometheus:latest check config /etc/prometheus/prometheus.yml
```

Ohne Docker: `go run github.com/prometheus/prometheus/cmd/promtool@latest`.
`check-metrics.sh` nach jeder Umbenennung einer Metrik im Panel-Code laufen
lassen; ein fehlender Name beendet das Skript mit Exit-Code 1.
