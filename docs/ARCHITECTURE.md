# ZenitDeck – Architektur

> Status: **Entwurf zur Freigabe**. Offene Entscheidungen sind in [Abschnitt 13](#13-offene-entscheidungen) gesammelt.

ZenitDeck ist ein internes, selbst gehostetes Werkzeug für ein kleines Admin-Team zur Verwaltung von Linux-Servern und Kubernetes-Clustern. Es ersetzt Rancher. Es gibt **keine** Mandantenfähigkeit und kein White-Label.

---

## 1. Überblick

```
                         ┌──────────────────────────────────────────────┐
  Browser (Angular,      │                zenitdeck-panel               │
  zenit-ui)  ──HTTPS────►│  :443  UI · Connect-RPC API · WebSocket      │
                         │        Enrollment · install.sh · Import-YAML │
  kubectl (User-         │        kubeconfig-Proxy  /k8s/<cluster>/…    │
  kubeconfig) ──HTTPS───►│                                              │
                         │  :8443 Agent-Gateway (gRPC, mTLS Pflicht)    │
                         │                                              │
                         │  Job-/Workflow-Engine · Alerting · Audit     │
                         └───────┬──────────────────────▲───────────────┘
                                 │ pgx                  │ ausgehend, gRPC/mTLS
                         ┌───────▼────────┐             │ (kein offener Port am Ziel)
                         │ PostgreSQL     │   ┌─────────┴─────────┐  ┌─────────────────────────┐
                         │ + TimescaleDB  │   │ zenitdeck-agent   │  │ zenitdeck-cluster-agent │
                         └────────────────┘   │ (systemd, je      │  │ (Deployment im Cluster, │
                                              │  Linux-Server)    │  │  ns zenitdeck-system)   │
                                              └───────────────────┘  └────────────┬────────────┘
                                                                                  │ in-cluster
                                                                         kube-apiserver
```

Grundprinzipien:

1. **Alle Verbindungen werden von außen nach innen aufgebaut**: Agents verbinden sich zum Panel, nie umgekehrt. Verwaltete Server und Kubernetes-API-Server brauchen keine eingehenden Ports und funktionieren hinter NAT.
2. **Typisierte Aktionen statt Shell**: Der Node-Agent führt nur in Protobuf definierte Aktionen aus. Freie Befehle gibt es nur im expliziten, protokollierten Terminal-Modus.
3. **Ein Binary pro Komponente**, Konfiguration als JSON, nichts hart verdrahtet.
4. **Nur Postgres** als Zustandsspeicher (inkl. Metriken über TimescaleDB, Jobs über eine Job-Tabelle, Events über LISTEN/NOTIFY). Redis nur, wenn sich ein konkreter Bedarf ergibt.
5. **Das Panel hängt nicht vom verwalteten Kubernetes ab**: Es läuft wahlweise als systemd-Dienst auf einer eigenen VM oder per Helm-Chart.

---

## 2. Komponenten

### 2.1 Gemeinsames Protokoll-Modul (`/proto`)

- Protobuf-Definitionen, verwaltet mit **buf** (`buf.yaml`, `buf.gen.yaml`, `buf lint`, `buf breaking`).
- Erzeugt:
  - Go-Code (`protoc-gen-go`, `protoc-gen-go-grpc`, `protoc-gen-connect-go`) im Go-Modul `github.com/zenit-hosting-de/zenitdeck/proto`.
  - TypeScript-Code (`@bufbuild/protoc-gen-es`) für das Frontend.
- Pakete:
  - `zenitdeck.agent.v1` – Node-Agent ↔ Panel (Steuer-Stream, Aktionen, Daten-Streams).
  - `zenitdeck.clusteragent.v1` – Cluster-Agent ↔ Panel (Steuer-Stream, Tunnel).
  - `zenitdeck.common.v1` – gemeinsame Typen (Envelope, Signatur, Fehler, Metriken).
  - `zenitdeck.api.v1` – Frontend-/CLI-API (Connect-RPC).

### 2.2 Node-Agent (`/agent`)

- Go, statisches Binary (`CGO_ENABLED=0`), amd64 + arm64, läuft als systemd-Dienst `zenitdeck-agent.service`.
- Lokale Konfiguration: `/etc/zenitdeck/agent.json`; Zustand (Schlüssel, Zertifikat, Nonce-Cache, Metrik-Puffer, Update-Status): `/var/lib/zenitdeck/`.
- Interne Module (jeweils hinter einem Interface, pro Distribution austauschbar):

| Modul | Aufgabe | Abstraktion |
|---|---|---|
| `conn` | Verbindung, Reconnect mit Backoff + Jitter, Heartbeat | – |
| `metrics` | CPU, RAM, Disk, Netz, Load, Uptime (aus `/proc`, `/sys`) | – |
| `sysinfo` | OS, Kernel, Hardware, IPs, offene Ports | – |
| `services` | systemd-Units, journald-Logs | D-Bus (`go-systemd`) |
| `pkg` | Updates, Sicherheitsupdates, Neustart-Bedarf | `apt` / `dnf` / `pacman` |
| `users` | Benutzer, Gruppen, `authorized_keys` | – |
| `firewall` | Regeln lesen/schreiben, Auto-Rollback | `nftables` / `ufw` / `firewalld` |
| `files` | Dateimanager (list, stat, read, write, upload, download) | – |
| `terminal` | PTY-Sitzungen | – |
| `k8s` | k3s/RKE2 installieren, joinen, entfernen, Snapshots | Provider-Plugins |
| `selfupdate` | Selbst-Update (signierte Aktion `agent_update`), Rollback-Timer | systemd (`systemd-run`) |

- **Lokale Policy** (`agent.json` → `policy`): Der Administrator des Servers kann Fähigkeiten lokal abschalten (z. B. `terminal`, `files`, `firewall`, erlaubte Pfade im Dateimanager). Das Panel kann diese Policy **nicht** ändern. Siehe SECURITY.md.

Beispiel `agent.json`:

```json
{
  "panel": {
    "enroll_url": "https://deck.example.org",
    "agent_endpoint": "deck.example.org:8443",
    "ca_fingerprint": "sha256:3f1c…"
  },
  "metrics": { "interval_seconds": 10, "buffer_max_minutes": 60 },
  "policy": {
    "terminal": true,
    "terminal_users": ["root"],
    "services": true,
    "system": true,
    "files": { "enabled": true, "allowed_roots": ["/etc", "/srv", "/var/log", "/home"] },
    "firewall": true,
    "packages": true,
    "users": true,
    "kubernetes": true
  },
  "log": { "level": "info" }
}
```

Optionaler Abschnitt `clock`: `max_correction_seconds` (Standard 600, 0 bis 86400) begrenzt, wie weit der Agent seine Zeitbasis für die Prüfung signierter Aktionen an die (nicht signierte) Panel-Zeit aus `Welcome` anpasst (siehe 3.4).

Optionaler Abschnitt `outbox` (siehe 3.6): `max_entries` (Standard 256, 1 bis 100000) und `max_bytes` (Standard 16 MiB, 64 KiB bis 1 GiB) begrenzen die Ergebnis-Outbox im Zustandsverzeichnis.

Optionale Felder im Abschnitt `metrics` (fehlen sie, gelten die Standardwerte des Collectors): `batch_max_samples` (Proben pro `MetricsBatch` beim Nachliefern, Standard 60, max. 720), `fs_types` (gemeldete Dateisystemtypen), `net_exclude` (Glob-Muster ausgeschlossener Interfaces, Standard u. a. `lo`, `veth*`, `docker*`, `cni*`) und `disk_devices` (reguläre Ausdrücke für physische Platten, die in den Platten-Durchsatz eingehen).

`deploy/config/agent.example.json` ist die vollständige Feldreferenz mit allen Standardwerten (ein Reflection-Test prüft, dass jedes Feld von `Config` darin steht und kein unbekanntes Feld vorkommt). Leere Listen in `metrics` bedeuten „Standardwerte des Collectors“. Die übrigen Abschnitte:

- `services`: `systemd` (`protected_units`, Standard `zenitdeck-agent.service`; eine explizit leere Liste schaltet den Schutz ab; `job_timeout_seconds` 1–900, Standard 90; `failed_poll_seconds` 1–3600, Standard 10), `journal` (Pfad von `journalctl`, Limits für Abfragen, Grep-Scan, Timeout und Follow-Modus), `streams` (`max_concurrent`, `close_timeout_seconds`) und `terminal` (Leerlauf- und Maximaldauer, Ausgabe-Puffer, `PATH`, `TERM`, Pfade von passwd/group/shells/proc). Fehlende oder 0-Werte nehmen jeweils den Standard des Pakets.
- `packages`: Paketmanager (`auto`, `apt`, `dnf`, `pacman`, `none`), Ausführungsart, Zeitlimits, Fortschrittsintervall, Neustart-Methode, `reboot_check_interval_seconds` (60–86400, Standard 900; Intervall der Neustart-Bedarfsprüfung, siehe 3.3) sowie backend-spezifische Optionen `apt`, `dnf`, `pacman`. Paketnamen werden hinter `--` übergeben; der Guard gegen abschließende `-`/`+`-Modifikatoren lässt literale C++-Pakete (`g++`, `gcc-c++`, `clang++`, `libstdc++6`) zu, verwaiste Arch-Pakete werden mit `pacman -Rs` (statt `-Rns`) entfernt (SECURITY.md 4.3).
- `sysctl`: `deny` (Schlüssel, die das Panel nie setzen darf) und `drop_in_path` (Mutex-Serialisierung, `O_NOFOLLOW|O_NONBLOCK`, `WithoutCancel`-Rollback mit 30 s Timeout; SECURITY.md 4.3).
- `time_sync`: Konfigurationsdateien, Drop-ins und Units von chrony, systemd-timesyncd und ntpd sowie `command_timeout_seconds` (Mutex-Serialisierung, begrenzte Ausgaben via `limitedBuffer`, `WithoutCancel`-Rollback-Neustart; SECURITY.md 4.3).
- `accounts` (Benutzer und SSH-Schlüssel, `policy.users`): Distribution, Programmpfade, geschützte Benutzer und Gruppen (root, jedes Konto mit uid 0 und der Dienstbenutzer des Agents sind immer geschützt), nicht zuweisbare Gruppen, erlaubte Home-Wurzeln und Shells, Sudoers-Verzeichnis, erlaubte Schlüsseltypen, `min_rsa_bits` (3072), Größen- und Anzahlgrenzen, `allow_command_option`, `allow_system_accounts`. Sudo-Rechte werden als Drop-in `/etc/sudoers.d/zenitdeck-<user>` geschrieben (vorher `visudo -c`), in `authorized_keys` verwaltet der Agent nur den Block zwischen den ZenitDeck-Markern.
- `firewall` (`policy.firewall`): Backend (`auto`, `nftables`, `ufw`, `firewalld`), Standard-Rollback-Frist, SSH-Ports (leer = Erkennung über `sshd -T`), Kubernetes-Ports und -Erkennung, Fallback-Timer (`systemd-run` startet `zenitdeck-agent firewall-rollback`). Eine Änderung wird automatisch zurückgerollt, wenn das Panel sie nicht über eine **neue** Verbindung bestätigt (das Panel trennt den Agent nach dem Apply-Ergebnis).
- `kubernetes` (`policy.kubernetes`): Artefakt-URL mit `{version}` (auf einen Mirror zeigen), erlaubte Versionen (exakt oder Präfix wie `v1.31.`), `pinned_sha256`/`require_pins`, Allowlists für deaktivierte Komponenten, CNIs und Flannel-Backends, Ports, `remove_paths` (nur unterhalb der k3s/RKE2-Verzeichnisse), Zeitlimits, `max_manifest_bytes` (Standard 1 MiB, höchstens 8 MiB), unterstützte Betriebssysteme und Mindestressourcen.
- `self_update` (`policy.self_update`): `binary_path` (leer = laufendes Binary), `unit` (Standard `zenitdeck-agent.service`), `confirm_timeout_seconds` (60–3600, Standard 300; Frist bis zum Rollback), `download_timeout_seconds` (10–3600, Standard 600), `max_binary_bytes` (1 MiB–1 GiB, Standard 128 MiB), `allow_downgrade` (Standard `false`; erst mit `true` führt der Agent ein signiertes Downgrade aus). Ablauf in Abschnitt 11.

### 2.3 Cluster-Agent (`/cluster-agent`)

- Go, Container-Image (distroless, non-root, read-only Root-FS), Deployment mit 1 Replica im Namespace `zenitdeck-system`, eigener ServiceAccount `zenitdeck-cluster-agent`.
- Baut wie der Node-Agent ausgehend eine gRPC/mTLS-Verbindung zum Panel auf.
- Aufgabe: **authentifizierender Reverse-Proxy zur Kubernetes-API** (Details in [Abschnitt 5](#5-tunnel-zur-kubernetes-api)). Er enthält bewusst keine Geschäftslogik; Watches, Helm, Apply usw. laufen im Panel mit client-go über den Tunnel.
- Zusätzlich: Health-Report (API-Server erreichbar, Version, Node-Anzahl) im Heartbeat.
- Zwei Betriebsmodi (bei Import wählbar): `full` und `readonly` (siehe SECURITY.md, Abschnitt RBAC).
- Konfiguration über ein Secret `zenitdeck-cluster-agent` (JSON: Panel-Endpoint, CA-Fingerprint, Einmal-Token bzw. danach Zertifikat).

### 2.4 Panel (`/panel`)

Ein Go-Binary mit folgenden internen Paketen:

| Paket | Aufgabe |
|---|---|
| `cmd/zenitdeck-panel` | Einstieg, Subcommands `serve`, `migrate`, `admin create`, `keys show`, `keys rotate --stage` / `--activate` |
| `internal/config` | JSON-Konfiguration + Env-Overrides |
| `internal/db` | pgx-Pool, sqlc-Queries, goose-Migrationen (eingebettet) |
| `internal/auth` | Passwörter (argon2id), TOTP, WebAuthn, OIDC, Sessions, Rollen |
| `internal/api` | Connect-RPC-Handler für Frontend/CLI |
| `internal/gateway` | Agent-Gateway (gRPC/mTLS), Verbindungsregister |
| `internal/enroll` | Registrierung, Einmal-Tokens, interne CA |
| `internal/signer` | Signieren von Aktionen (Ed25519) |
| `internal/jobs` | Job-Queue + Workflow-Engine (gestaffelte Rollouts) |
| `internal/metrics` | Ingestion, Aggregation, Abfragen (TimescaleDB) |
| `internal/alerts` | Regeln, Auswertung, Kanäle (Mail, Discord, Telegram) |
| `internal/audit` | Audit-Log (append-only, Hash-Kette) |
| `internal/k8s` | Tunnel-Transport, client-go, Informer-Cache, Helm-SDK, kubeconfig-Proxy, RBAC-Mapping |
| `internal/clustertypes` | Plugin-Registry für Cluster-Typen (logisch, k3s, RKE2, …) |
| `internal/crypto` | Envelope-Verschlüsselung (KEK/DEK), KMS-Provider |
| `internal/web` | eingebettetes Angular-Build (`embed.FS`), Sicherheitsheader, SPA-Fallback |

Listener:

| Listener | Default | Zweck | TLS |
|---|---|---|---|
| `http` | `:8080` | UI, Connect-RPC, WebSocket, Enrollment, `install.sh`, Import-YAML, kubeconfig-Proxy, Release-Downloads | Server-TLS mit eigenem Zertifikat (z. B. certbot) oder TLS-terminierender Reverse-Proxy davor; kein eingebauter ACME-Client (INSTALL.md 5) |
| `agent` | `:8443` | Agent-Gateway | mTLS, Client-Zertifikat **Pflicht**, interne CA |
| `metrics` | `127.0.0.1:9100` | Prometheus-Metriken des Panels selbst (`GET /metrics`) | – |

Grenzen des öffentlichen Listeners (`http.*`, Prüfung beim Start):

| Option | Standard | Wirkung |
|---|---|---|
| `max_body_bytes` | 1 MiB (1 KiB–64 MiB) | HTTP-Body und Connect-Anfragenachricht aller Dienste außer der Bulk-Klasse (auch Enrollment) |
| `max_large_body_bytes` | 4 MiB (≥ `max_body_bytes`, ≤ 256 MiB) | Bulk-Klasse: `K8SResourceService` (Apply-YAML), `HelmService` (Values), `PlaybookService` (Definitionen), `ComposeService` (Compose-Dateien). Muss mindestens das Doppelte von `kubernetes_resources.max_apply_bytes`, `helm.max_values_bytes`, `playbooks.max_definition_bytes` und `containers.max_compose_bytes` sein (das Frontend spricht Connect-JSON, das YAML/JSON-Text escaped) |
| `max_response_bytes` | 128 MiB (1 MiB–2 GiB) | jede Connect-Antwortnachricht (bei Streams jede einzelne Nachricht, bei komprimierten Antworten die komprimierte Größe); mindestens `kubernetes_resources.max_response_bytes` und das Doppelte von `helm.max_manifest_bytes`/`helm.max_text_bytes` |
| `max_header_bytes` | 64 KiB (4 KiB–1 MiB) | Anfrage-Header (HTTP/1.1) bzw. `SETTINGS_MAX_HEADER_LIST_SIZE` (HTTP/2) |
| `read_header_timeout` | 10 s (1 s–5 min) | Lesen des Anfrage-Headers (Slowloris) |
| `idle_timeout` | 2 min (1 s–1 h) | Keep-alive-Verbindungen ohne laufende Anfrage (HTTP/2: ohne offenen Stream) werden geschlossen |
| `max_concurrent_streams` | 250 (10–10 000) | gleichzeitige HTTP/2-Streams pro Client-Verbindung |

Zu große Anfragen enden mit `resource_exhausted` (komprimierte Anfrage-Bodies werden mit 415 abgelehnt, damit die Grenze für die Bytes auf der Leitung gilt), zu große Header mit 431 bzw. einem HTTP/2-Fehler. Lese- und Schreib-Timeouts für die ganze Anfrage setzt das Panel bewusst nicht: Sie würden lange Server-Streams (`WatchJob`, `FollowJournal`, `WatchLatest`, `WatchResources`, Pod-Logs) und WebSockets (Terminal, Pod-Exec, Container-Logs, Gameserver-Konsole) abbrechen. Diese begrenzen stattdessen `auth.max_stream_duration`, `auth.max_streams_per_user` sowie die Dauer- und Leerlaufgrenzen von `streams.*`, `terminal.*` und den jeweiligen Funktionen. Der kubeconfig-Proxy hat statt `max_body_bytes` die eigene Grenze `kubernetes.proxy_max_request_bytes`; der Metrik-Listener hat feste Timeouts (30 s).

Der Metrik-Listener wird über `telemetry.listen` (Env `ZENITDECK_TELEMETRY_LISTEN`, `off` schaltet ihn ab) konfiguriert und sollte nur lokal oder im internen Netz erreichbar sein; er hat keine Authentifizierung. Er liefert neben den Go- und Prozessmetriken u. a. `zenitdeck_agents_connected`, `zenitdeck_agent_connections_total{result}`, `zenitdeck_agent_connections_rejected_total{reason}`, `zenitdeck_agent_disconnects_total{reason}`, `zenitdeck_agent_heartbeat_timeouts_total`, `zenitdeck_agent_cert_renewals_total{result}`, `zenitdeck_actions_total{kind,result}`, `zenitdeck_metrics_samples_total{result}`, `zenitdeck_metrics_batches_total{result}`, `zenitdeck_metrics_batches_rejected_total{reason}`, `zenitdeck_metrics_ingest_duration_seconds`, `zenitdeck_metrics_watch_subscribers`, `zenitdeck_metrics_watch_dropped_total` und `zenitdeck_enroll_registrations_total{result}`. Die Label-Werte sind feste Aufzählungen (keine Server- oder Benutzer-IDs).

Weitere Serien des Metrik-Listeners:

- `zenitdeck_rpc_requests_total{procedure,code}` und `zenitdeck_rpc_duration_seconds{procedure}` (Histogramm; bei Streams bis zum Ende des Streams) für jede Connect-RPC der UI-/CLI-API und der Registrierung. `procedure` ist der volle Prozedurname (`/zenitdeck.api.v1.ServerService/ListServers`); er wird aus den registrierten Diensten abgeleitet, jeder andere Wert wird als `other` gezählt. `code` ist `ok` oder der Connect-Fehlercode. Damit bleibt die Label-Menge begrenzt, gleich was Clients senden.
- Datenbank-Pool (pgxpool, beim Scrape gelesen): `zenitdeck_db_pool_acquired_connections`, `…_idle_connections`, `…_total_connections`, `…_constructing_connections`, `…_max_connections` (`database.max_conns`), `zenitdeck_db_pool_acquires_total`, `zenitdeck_db_pool_acquire_waits_total` (Anforderungen, die warten mussten, weil der Pool leer war: Hinweis auf Pool-Erschöpfung), `zenitdeck_db_pool_canceled_acquires_total`, `zenitdeck_db_pool_acquire_duration_seconds_total` und `zenitdeck_db_pool_acquire_wait_duration_seconds_total`.
- `zenitdeck_build_info{version,commit}` mit dem Wert 1.
- `zenitdeck_agent_db_errors_total{op}` mit `op` = `online`, `offline`, `touch`, `inventory`, `retire`, `event`: gescheiterte Datenbankzugriffe des Agent-Gateways.
- `zenitdeck_agent_messages_dropped_total{kind}` mit `kind` = `inventory`, `certificate_request`, `event`: Agent-Nachrichten, die wegen der Mindestabstände pro Verbindung bzw. des Event-Budgets ohne Datenbankzugriff verworfen wurden (SECURITY.md 4.8).
- `zenitdeck_agent_tcp_connections`: offene TCP-Verbindungen am Agent-Listener (einschließlich laufender Handshakes, Grenze `agent.max_connections`).
- `zenitdeck_audit_write_failures_total`: Audit-Einträge, die nicht geschrieben werden konnten.
- `zenitdeck_tls_reload_errors_total`: gescheiterte Neuladeversuche des konfigurierten öffentlichen Zertifikats.
- `zenitdeck_certificate_not_after_timestamp_seconds{cert}` mit `cert` = `public_tls` (Zertifikat des HTTPS-Listeners), `internal_ca` (interne CA) und `agent_gateway` (Serverzertifikat des Agent-Listeners): Ablaufzeitpunkt als Unix-Zeit, z. B. für einen Alarm `… - time() < 14*86400`.

- Job-Engine: `zenitdeck_jobs_finished_total{kind,result}` (`result` = `succeeded`, `failed`, `retried`, `canceled`, `lease_lost`, `released`), `zenitdeck_job_duration_seconds{kind}` (Histogramm der Handler-Laufzeit), `zenitdeck_jobs_running` (laufende Handler dieser Instanz), `zenitdeck_jobs_lease_expired_total{action}` (`requeued`, `failed`: von der Recovery übernommene Jobs abgestürzter Instanzen) und `zenitdeck_jobs_queued{kind}` (wartende Jobs aller Instanzen, beim Scrape gelesen, begrenzt durch `jobs.metrics_query_timeout`, Standard 2 s). `kind` sind die registrierten Job-Arten.
- Alarme: `zenitdeck_alert_notifications_total{channel_kind,result}` (`smtp`, `discord`, `telegram`, `unknown` × `sent`, `failed`, `dropped`), `zenitdeck_alert_notify_queue_length`, `zenitdeck_alert_evaluations_total{result}` (`ok`, `error`), `zenitdeck_alert_evaluation_duration_seconds`, `zenitdeck_alert_last_evaluation_success_timestamp_seconds` (für einen Alarm `time() - … > 300`, wenn die Auswertung hängt) und `zenitdeck_alerts_open{state}` (`pending`, `firing`).
- Terminal und Daten-Streams: `zenitdeck_terminal_sessions_active`, `zenitdeck_terminal_tickets_outstanding`, `zenitdeck_terminal_sessions_total{reason}` (Endgrund, z. B. `exit`, `idle_timeout`, `recording_limit`, `session_ended`), `zenitdeck_data_streams{state}` (`pending`, `active`) und `zenitdeck_data_stream_open_failures_total{reason}` (`limit`, `timeout`, `not_connected`, `rejected`).
- Rollouts, Drift, Updates, Dienste: `zenitdeck_rollouts_finished_total{status}` (`succeeded`, `failed`, `aborted`), `zenitdeck_rollouts_active{status}` (`pending`, `running`, `paused`, `paused_on_failure`; Workflows aller Instanzen, beim Scrape gelesen, begrenzt durch `jobs.metrics_query_timeout`), `zenitdeck_drift_checks_total{result}` (`clean`, `drift`, `error`; eine Beobachtung je Konfigurationselement und Server, abgebrochene Prüfungen zählen nicht), `zenitdeck_update_refreshes_total{result}` (`ok`, `error`), `zenitdeck_update_installs_total{result}` (`succeeded`, `failed`, `canceled`, `unknown`), `zenitdeck_servers_security_updates_pending` (Server, deren letzte Aktualisierung mindestens ein Sicherheitsupdate meldete, beim Scrape gelesen) und `zenitdeck_service_control_total{op,result}` (`start`, `stop`, `restart`, `reload`, `enable`, `disable` × `ok`, `error`).

- API-Tokens: `zenitdeck_api_token_authentications_total{result}` (`ok`, `invalid`, `rate_limited` – Budget des Tokens, `ip_limited` – zu viele Fehlschläge von der Adresse, `unavailable` – Datenbankfehler). Der Request-Log-Eintrag (`rpc`) trägt bei Token-Anfragen zusätzlich `api_token` (Token-ID).
- Backups (Phase 3): `zenitdeck_backup_runs_finished_total{kind,result}` (`backup`, `restore`, `restore_test` × `succeeded`, `failed`, `canceled`; nach einem Panel-Absturz als `failed` markierte Läufe zählen mit), `zenitdeck_backup_scheduled_skipped_total{kind}` (`backup`, `restore_test`: geplante Aktivierung ohne Lauf auf einem Server, weil der vorige Lauf noch aktiv ist oder die Server des Jobs nicht ermittelt werden konnten), `zenitdeck_backup_scheduler_ticks_total{result}` (`ok`, `error`), `zenitdeck_backup_scheduler_job_errors_total{kind}` (einzelne Jobs, deren Aktivierung in einem Tick scheiterte; ihr nächster Termin wird trotzdem weitergeschoben), `zenitdeck_backup_scheduler_last_success_timestamp_seconds`, `zenitdeck_backup_jobs_overdue` (aktive geplante Jobs, deren letztes erfolgreiches Backup – ohne eines: ihre Anlage – älter ist als `backups.overdue_factor`, Standard 2, mal ihr Zeitplan-Intervall; beim Scrape gelesen, begrenzt durch `jobs.metrics_query_timeout`) und `zenitdeck_backup_events_dropped_total` (Backup-Alarmereignisse, die wegen voller Warteschlange verworfen wurden). Beispiel-Alarme:

  ```promql
  # Ein Backup-Job ist überfällig (läuft nicht oder scheitert dauerhaft)
  zenitdeck_backup_jobs_overdue > 0
  # Der Scheduler läuft nicht mehr erfolgreich
  time() - zenitdeck_backup_scheduler_last_success_timestamp_seconds > 600
  # Geplante Backups werden übersprungen (Lauf hängt in "running")
  increase(zenitdeck_backup_scheduled_skipped_total[6h]) > 2
  # Einzelne Jobs scheitern im Scheduler oder Backups schlagen fehl
  increase(zenitdeck_backup_scheduler_job_errors_total[1h]) > 0
  increase(zenitdeck_backup_runs_finished_total{result="failed"}[1h]) > 0
  # Alarmereignisse gehen verloren
  increase(zenitdeck_backup_events_dropped_total[1h]) > 0
  ```

Alle Zähler mit festen Label-Werten sind ab dem Start mit 0 vorhanden, damit `rate()` und Alarme ohne vorheriges Ereignis funktionieren.

Öffentliches TLS-Zertifikat: Ist `http.tls_cert_file`/`http.tls_key_file` gesetzt, prüft das Panel höchstens alle `http.tls_reload_interval` (Standard 1 min) beim TLS-Handshake Änderungszeit und Größe beider Dateien und lädt sie bei einer Änderung neu (z. B. nach einer Erneuerung durch certbot, ohne Neustart). Eine ungültige Ersetzung (halb geschrieben, Schlüssel passt nicht, Datei fehlt) behält das bisherige Zertifikat, wird als Fehler protokolliert und in `zenitdeck_tls_reload_errors_total` gezählt; derselbe fehlerhafte Dateistand wird nur einmal gemeldet. Ohne Dateien stellt die interne CA ein Zertifikat für den Host von `public_url` aus (365 Tage, erneuert 30 Tage vor Ablauf). Das Serverzertifikat des Agent-Listeners gilt `agent.server_cert_validity` (Standard 365 Tage) und wird `agent.server_cert_renew_before` (Standard 30 Tage) vor Ablauf erneuert.

Gründe in `zenitdeck_agent_disconnects_total{reason}`: `heartbeat_timeout`, `replaced`, `stream_closed`, `shutdown`, `revoked`, `panic` und `cert_expired` (das Client-Zertifikat der Verbindung ist während der Verbindung abgelaufen; die Liveness-Prüfung trennt sie, siehe 4.1).

Robustheit der API: Jede RPC und jeder Stream erzeugt genau einen strukturierten Log-Eintrag `rpc` (`procedure`, `code`, `duration_ms`, `user`, `client_ip`; Erfolg auf Debug, Client-Fehler auf Info, `unavailable`/`deadline_exceeded` auf Warn, `internal`/`unknown` auf Error). Panics in Handlern werden mit Stack geloggt und als `internal` beantwortet, der Server läuft weiter; im Agent-Gateway trennt eine Panic nur die betroffene Agent-Verbindung. Beim Herunterfahren beendet das Panel offene Server-Streams (z. B. `WatchLatest`) sofort mit `unavailable`, damit der HTTP-Server ohne Wartezeit stoppt und Clients neu verbinden.
Das Verbindungsregister des Gateways hält während Datenbankzugriffen keine globale Sperre: Online- und Offline-Schreibvorgänge eines Agents werden pro Agent serialisiert (eine Sperre je Agent, nur solange jemand sie hält oder auf sie wartet). Eine gesperrte oder langsame Zeile eines Agents verzögert daher weder `IsConnected`, Aktionen noch Verbindungen anderer Agents. Scheitert der Online-Schreibvorgang (auch durch Zeitüberschreitung), wird die Verbindung mit `unavailable` abgelehnt; der Agent verbindet neu.
Datenbankzugriffe des Agent-Gateways (Identitätsprüfung, Inventar, Heartbeat, Online-/Offline-Status, Zertifikatserneuerung, Events) sind mit `agent.db_timeout` (Standard 5 s, 100 ms–1 min) begrenzt, damit eine hängende Datenbank keine Stream-Goroutinen festhält. Scheitert die Identitätsprüfung an der Datenbank (nicht am Zertifikat), antwortet das Gateway mit `unavailable` („panel temporarily unavailable, retry later“, gezählt als `zenitdeck_agent_connections_rejected_total{reason="internal"}`) statt mit `permission_denied`; der Agent zeigt den Hinweis zur Neuregistrierung nur bei `permission_denied`. Nachrichten an einen Agent werden nur so lange in die Sendewarteschlange gestellt, wie der Kontext des Aufrufers lebt; eine volle Warteschlange blockiert keine API-Anfrage über ihr Timeout hinaus.

Der Agent-Listener darf **nicht** hinter einem TLS-terminierenden Reverse-Proxy liegen (nur TCP-/SNI-Passthrough), sonst funktioniert mTLS nicht.

Cluster-Agents nutzen denselben Agent-Listener: Neben `AgentGatewayService` ist dort `ClusterAgentGatewayService` registriert, der nur Zertifikate der Art `cluster` annimmt (das Node-Gateway lehnt sie ab). Weil jeder Tunnel (kubectl-Anfrage, Watch, Exec) ein eigener gRPC-Stream ist, erlaubt der Transport pro Verbindung `kubernetes.max_tunnels_per_cluster` + 1 Streams; Streams von `AgentGatewayService` zählt das Gateway weiterhin pro Verbindung und lehnt sie oberhalb von `agent.max_streams_per_connection` mit `resource_exhausted` ab. Registrierungen mit `AGENT_KIND_CLUSTER` gehen am Enrollment-Endpunkt an den Kubernetes-Import, alle anderen an die Node-Registrierung. Auf dem öffentlichen Listener liegen zusätzlich `GET /import/<token>.yaml` (Import-YAML, Einmal-Token, Rate-Limit), `/k8s/clusters/<id>/…` (kubeconfig-Proxy mit `zdk_`-Token, ohne allgemeine Body-Grenze, eigene Grenze `kubernetes.proxy_max_request_bytes`, Upgrades für exec/attach/port-forward) und der Exec-WebSocket `kubernetes_resources.exec.websocket_path` (Standard `/ws/k8s-exec`, Tickets wie beim Terminal). Der Metrik-Listener liefert dazu `zenitdeck_cluster_agents_connected`, `zenitdeck_cluster_agent_connections_rejected_total`, `zenitdeck_k8s_tunnels_total{result}`, `zenitdeck_k8s_tunnels_open` und `zenitdeck_cluster_agent_messages_dropped_total{kind}` (Heartbeats und Zertifikatsanfragen über dem Budget pro Verbindung, siehe SECURITY.md 4.8).

### 2.5 Frontend (`/panel-frontend`)

- Angular (aktuelle Version, Standalone-Komponenten, Signals) mit **zenit-ui**, installiert exakt per
  `npm install zenit-ui@npm:@zenit-hosting/zenit-ui` und `ng generate zenit-ui:ng-add --themes`.
- Vor dem Bau werden README, `docs/components/`, `docs/theming.md`, Layout-, Forms- und Signals-Doku sowie `spec/` von zenit-ui gelesen; deren Konventionen (u. a. `provideZenitTheme`, Signal Forms, Labels, Layout) sind verbindlich.
- Ausschließlich zenit-ui-Komponenten. Fehlende Komponenten (voraussichtlich Terminal, Live-Chart, YAML-/Code-Editor mit Diff, Log-Viewer, Topologie-Ansicht) werden in `src/app/placeholders/` als gekapselte Platzhalter mit stabiler Schnittstelle angelegt und in `docs/zenit-ui-requests.md` als Vorschlag für zenit-ui gesammelt.
- API-Zugriff ausschließlich über die generierten Connect-Clients (`@connectrpc/connect-web`); bidirektionale Streams (Terminal, Exec) über WebSocket.
- Build-Ergebnis wird beim Panel-Build nach `panel/internal/web/dist` kopiert und per `embed` eingebunden.
- **Performance und Zuverlässigkeit**:
  - Begrenzte `Intl`-Formatter-Caches in `src/app/core/format.ts` (`MAX_INTL_CACHE = 64` je `DateTimeFormat`, `RelativeTimeFormat` und `NumberFormat`).
  - Sichtbarkeitsbewusstes Polling über `onVisibleInterval` (`src/app/core/visibility.ts`): pausiert Timer bei ausgeblendetem Tab und ruft optional beim Wiedersichtbarwerden sofort ab (`refreshOnVisible`, Standard `true`); WebSocket-Keepalive-Timer (`terminal-connection.ts`) bleiben unabhängig davon aktiv.
  - 100 % `ChangeDetectionStrategy.OnPush` in allen 181 Produktionskomponenten sowie `content-visibility: auto` auf `PhDiffView` (`src/app/placeholders/`; aus `PhLogViewer` entfernt, damit das automatische Scrollen im `follow`-Modus bei umgebrochenen mehrzeiligen Einträgen erhalten bleibt).
  - Kanonischer ReDoS-Guard `isSafePattern` (`src/app/core/validation/safe-regex.ts`, `MAX_PATTERN_LENGTH = 256`; lehnt Backreferences, unbalancierte Gruppen/Klassen sowie wiederholte Gruppen mit variablen Quantifizierern oder Alternation ab).
  - Bereinigung von 18 ungenutzten Feature-Routendateien (`*.routes.ts`).
  - **Wave-10B-Korrekturen**: `hasValue()`-Guards gegen `ResourceValueError` (z. B. `PlaybookRunDetail`, sowie Fehlerzustände mit Retry in `JoinNodesDialog`/`UpgradeDialog`); `Role.ADMIN`-Prüfung für das Laden von Helm-Values in `HelmUpgradePanel` (`canReadValues`) und `HelmReleaseDetail.showValues()`; `keepAlive` für Container-Logs/`terminal` über ein signalgestütztes `opened`-Set in `ContainerDetail` mit Reset bei Zielwechsel; Reset von `busy`/`podPage`/`updated` per `linkedSignal` sowie Sequenz-Guards bei Route-/Zielwechsel in `K8sNodeDetail`; Sitzungsablauf-Behandlung (`isSessionExpired` → Schließen und Redirect) in `PlanConfirmDialog`; außerdem Doppel-Submit-Guards in Cluster-Plugin-Dialogen, `isAdmin()`-Gate für die Benutzer-Spalte in `api-tokens-page` und direkter Tab-Reset im `PlaybookEditor`.

### 2.6 CLI (`zenitdeck`, Phase 3)

Nutzt dieselbe Connect-API mit API-Tokens. Liegt im Panel-Modul unter `cmd/zenitdeck`.

- Authentifizierung: `Authorization: Bearer zdp_…` (API-Token aus `APITokenService.CreateToken`, in der UI oder mit `zenitdeck tokens create`). `zenitdeck login --panel URL` speichert Panel-URL, CA-Pin und (optional) das Token im Benutzer-Konfigurationsverzeichnis (Linux: `~/.config/zenitdeck/config.json`, Modus 0600); `ZENITDECK_TOKEN` und `ZENITDECK_CONFIG` überschreiben das.
- Befehle: `servers list|get|ping`, `services list|restart`, `updates plan|apply`, `clusters list`, `rollouts status`, `alerts list|ack`, `jobs watch`, `k8s clusters list`, `kubeconfig get [--exec]`, `kube-credential` (exec-Credential-Plugin für kubectl), `tokens list|create|revoke`, `playbooks list|plan|run`, `playbooks runs get`, `whoami`. Ausgabe als Tabelle oder mit `-o json`. Referenz aller Befehle, Flags und Exit-Codes: [cli.md](cli.md).
- Das Panel lehnt API-Tokens für einmalige WebSocket-Tickets ab (Terminal, Pod-Exec, Container-Logs/-Exec, Gameserver-Konsole); gefährliche Aktionen mit frischer 2FA gehen nur mit Tokens, die als „gefährlich“ markiert sind (SECURITY.md 4.5).
- Playbooks (Plan → Run → Status) aus der CLI: `zenitdeck playbooks plan PLAYBOOK --server|--label|--cluster [--param k=v]`, dann `zenitdeck playbooks run RUN-ID [--confirm-name NAME] [--wait]`. Destruktive Playbooks scheitern ohne passendes `--confirm-name` schon in der CLI; Schritte, die Admin plus frische 2FA verlangen (Benutzer, sudo), brauchen ein „gefährliches“ Token. Playbook-Format und Ablauf: [playbooks.md](playbooks.md).
- Build: `make build-cli` (`dist/zenitdeck`), Release-Artefakte `zenitdeck-cli-<os>-<arch>` für Linux, macOS und Windows (`make build-cli-release`, RELEASES.md).

Die übrigen Phase-3-Funktionen sind in eigenen Dokumenten beschrieben: Gameserver in [gameservers.md](gameservers.md), Backups (inkl. Velero) in [backups.md](backups.md), Cluster-Typ-Plugins (Proxmox VE, Ceph, keepalived, Patroni, Redis Sentinel) in [cluster-plugins.md](cluster-plugins.md).

---

## 3. Protokoll Agent ↔ Panel

### 3.1 Transport

- gRPC über HTTP/2 mit TLS 1.3 und mTLS (Client-Zertifikat aus der internen ZenitDeck-CA).
- Der Agent prüft das Panel-Zertifikat gegen die bei der Registrierung gespeicherte CA (Pinning, kein System-Truststore).
- gRPC-Keepalive (`agent.keepalive_time`, Standard 30 s, Antwort innerhalb `agent.keepalive_timeout`) erkennt tote Verbindungen auch hinter NAT.
- Grenzen des Agent-Listeners: höchstens `agent.max_connections` offene TCP-Verbindungen (Standard 10 000; weitere warten im Kernel-Backlog), TLS-Handshake innerhalb `agent.handshake_timeout` (Standard 10 s), höchstens `agent.max_streams_per_connection` gleichzeitige Streams pro Verbindung (Standard 16, HTTP/2 `SETTINGS_MAX_CONCURRENT_STREAMS`), eingehende Nachrichten höchstens `agent.max_message_bytes` (Standard 8 MiB, mindestens `metrics.max_batch_bytes`; größere beenden den Stream mit `resource_exhausted`), ausgehende höchstens `agent.max_send_message_bytes` (Standard und Maximum 8 MiB, die Empfangsgrenze der Agents; eine zu große Nachricht scheitert im Panel statt den Stream des Agents abzubrechen), Header-Liste einer Anfrage höchstens `agent.max_header_list_bytes` (Standard 16 KiB). Pingt ein Client öfter als alle `agent.keepalive_min_time` (Standard 10 s, 1–30 s; Agents pingen alle 30 s), schließt der Listener die Verbindung (`GOAWAY too_many_pings`).
- Mindestabstände pro Verbindung für Nachrichten mit Datenbankschreibung: `Inventory` höchstens alle `agent.inventory_min_interval` (Standard 30 s), `CertificateRequest` höchstens alle `agent.cert_request_min_interval` (Standard 1 min); häufigere werden verworfen und gezählt.
- `Hello` enthält `clock_max_correction_seconds` des Agents. Das Panel bildet daraus und aus der Uhrzeit des `Hello` die Uhrenabweichung und ob der Agent signierte Aktionen bei dieser Abweichung annimmt; die API liefert beides im `Server` (`clock_offset_ms`, `actions_clock_ok`), zusammen mit dem aktiven Agent-Zertifikat (`certificate`: Seriennummer, Ausstellung, Ablauf, Erneuerungszeitpunkt).

### 3.2 Dienste

```proto
service AgentGateway {
  // Genau ein Steuer-Stream pro Agent. Wird vom Agent geöffnet und offen gehalten.
  rpc Control(stream AgentMessage) returns (stream PanelMessage);

  // Daten-Streams, vom Agent auf Anforderung des Panels geöffnet
  // (Terminal, Log-Follow, Datei-Transfer, Kubernetes-Tunnel).
  rpc Stream(stream StreamFrame) returns (stream StreamFrame);
}

service Enrollment {           // auf dem :443-Listener, ohne Client-Zertifikat
  rpc Register(RegisterRequest) returns (RegisterResponse);
}
```

Warum zwei RPC-Arten: Daten-Streams als eigene HTTP/2-Streams erhalten eigene Flusskontrolle. Ein großer Datei-Download blockiert so weder Heartbeats noch Aktionen.

### 3.3 Nachrichten auf dem Steuer-Stream

Agent → Panel (`AgentMessage`, `oneof`):

| Nachricht | Inhalt |
|---|---|
| `Hello` | Agent-Version, Fähigkeiten (aus lokaler Policy), Distribution, Paketmanager, Firewall-Backend, Uhrzeit |
| `Heartbeat` | alle 15 s, Sequenznummer |
| `MetricsBatch` | Messpunkte (auch gepufferte nach Verbindungsabbruch) |
| `Inventory` | Systeminfo, bei Änderung oder auf Anfrage |
| `Event` | Dienst gestorben, Neustart nötig, Firewall-Rollback ausgelöst, …; innerhalb des Event-Budgets in `agent_events` gespeichert (pro Server die neuesten `agent.events_keep`, Standard 100), abrufbar über `ListServerEvents` (Rolle readonly). Systemd-Units: `unit_failed` beim Eintritt in den Zustand `failed`, `unit_recovered`, sobald eine gemeldete Unit ihn verlässt (Attribut `unit`); ein nicht zugestelltes Event sendet der Agent beim nächsten Abfragezyklus erneut, solange der Zustand vom gemeldeten abweicht. Neustart-Bedarf (nur mit `policy.packages`): Der Agent prüft alle `packages.reboot_check_interval_seconds` den Neustart-Status und meldet `reboot_required` (Attribute `reasons`, zeilengetrennt und auf 20 Gründe à 200 Byte begrenzt, und `truncated`) bzw. `reboot_not_required`; die erste Prüfung nach dem Start wird immer gemeldet, danach nur Änderungen, ein nicht zugestelltes Event wird bei der nächsten Prüfung erneut gesendet. `reboot_not_required` löst offene Alarme einer `agent_event`-Regel der Art `reboot_required` auf diesem Server auf |
| `ActionAck` | Aktion angenommen / abgelehnt (Signatur, Policy, Replay) |
| `ActionProgress` | Fortschritt langlaufender Aktionen (z. B. Update-Ausgabe) |
| `ActionResult` | Endergebnis mit Status, Exit-Code, strukturierter Antwort |

Panel → Agent (`PanelMessage`, `oneof`):

| Nachricht | Inhalt |
|---|---|
| `Welcome` | Agent-ID, Serverzeit, Konfiguration (Intervalle), aktuelle Signatur-Public-Keys als `SignedKeySet` |
| `SignedAction` | signierte, typisierte Aktion (siehe 3.4) |
| `OpenStream` | Aufforderung, einen Daten-Stream mit `stream_id` zu öffnen; selbst eine `SignedAction` |
| `Cancel` | Abbruch einer laufenden Aktion |
| `CertRenewal` | neues Client-Zertifikat (Antwort auf CSR aus `Heartbeat`) |
| `SigningKeysUpdate` | Schlüsselrotation im laufenden Betrieb, ebenfalls als `SignedKeySet` |

Signatur-Schlüssel (`Welcome`, `SigningKeysUpdate`) werden nie ungeschützt über den TLS-Kanal übernommen (SECURITY.md 4.2): `SignedKeySet` enthält ein deterministisch serialisiertes `SigningKeySet{agent_id, issued_at, keys}` und eine Ed25519-Signatur mit einem Schlüssel, dem der Agent **bereits** vertraut (initial: Schlüssel aus der Registrierung). Auch die Registrierungsantwort liefert die Schlüssel nur als `SignedKeySet`, signiert mit dem Schlüssel der gepinnten CA (`key_id` = CA-Fingerprint): Der HTTPS-Kanal der Registrierung darf öffentlich vertrauenswürdig sein, die Vertrauensbasis für Aktionen hängt trotzdem nur am gepinnten Fingerprint. Der Agent verwirft Sätze mit unbekanntem Signaturschlüssel, fremder `agent_id` oder einem `issued_at`, das älter ist als der zuletzt akzeptierte Satz (Rollback-Schutz, `signing_keys_issued_at` in `identity.json`). Ein neuer Schlüssel wird also immer zuerst mit dem alten Schlüssel signiert ausgerollt; danach kann ein Satz nur mit dem neuen Schlüssel den alten entfernen.

### 3.4 Signierte Aktionen

```proto
message SignedAction {
  bytes payload   = 1;  // serialisierte ActionEnvelope (kanonisch: deterministic marshal)
  bytes signature = 2;  // Ed25519 über payload
  string key_id   = 3;
}

message ActionEnvelope {
  string action_id      = 1;  // UUIDv7
  string agent_id       = 2;  // Zielagent; muss zum eigenen Zertifikat passen
  google.protobuf.Timestamp issued_at  = 3;
  google.protobuf.Timestamp expires_at = 4;  // Standard: issued_at + 60 s
  bytes  nonce          = 5;  // 16 Byte Zufall
  string requested_by   = 6;  // ZenitDeck-Benutzer (nur informativ, für lokales Log)
  string audit_id       = 7;
  // Feldnummern wie in proto/zenitdeck/agent/v1/agent.proto (Blöcke je Feature).
  oneof action {
    PingAction         ping                = 10;
    InventoryAction    inventory           = 11;
    ServiceAction      service             = 12;  // list, get, start, stop, restart, reload, enable, disable
    JournalQuery       journal             = 13;
    JournalFollow      journal_follow      = 14;  // nur als OpenStream.authorization (LOG_FOLLOW)
    PackageAction      packages            = 20;  // refresh, list_upgrades, upgrade(names|all|security), reboot_status, reboot
    TerminalOpen       terminal_open       = 30;  // nur als OpenStream.authorization (TERMINAL)
    SysctlAction       sysctl              = 40;  // Konfigurationszustand 40-49
    TimeSyncAction     time_sync           = 41;
    PackageStateAction package_state       = 42;
    TimeSyncConfigure  time_sync_configure = 43;
    UserAction         users               = 50;  // Benutzer und SSH-Schlüssel 50-59
    SSHKeyAction       ssh_keys            = 51;
    FirewallAction     firewall            = 60;  // 60-69
    KubernetesAction   kubernetes          = 70;  // 70-79
    ContainerAction    containers          = 80;  // Docker/Podman, Compose 80-89 (policy.containers)
    GameserverAction   gameservers         = 90;  // 90-99 (policy.gameservers)
    BackupAction       backups             = 100; // 100-109 (policy.backups)
    ClusterToolsAction clustertools        = 110; // Proxmox, Ceph, keepalived, Patroni, Redis 110-119 (policy.clustertools)
    AgentUpdateAction  agent_update        = 120; // Selbst-Update 120-129 (policy.self_update), Abschnitt 11
    // Später: Dateien
  }
}
```

Prüfung im Agent (in dieser Reihenfolge, Ablehnung → `ActionAck{rejected, reason}`):

1. Signatur gültig mit bekanntem `key_id`.
2. `agent_id` = eigene ID.
3. `issued_at - skew ≤ now ≤ expires_at + skew` (Skew 30 s; der Agent korrigiert seine Zeitbasis um den aus `Welcome` bekannten Offset und meldet große Abweichungen als Event `clock_skew`). `Welcome.panel_time` ist nicht signiert; für diese Prüfung wird der Offset daher nur bis `clock.max_correction_seconds` (agent.json, Standard 600, 0 = nie) angewendet. Bei größerer Abweichung prüft der Agent gegen seine lokale Uhr, Aktionen scheitern also, bis die Uhr korrigiert ist (fail closed). Zeitstempel von Metriken und Events nutzen immer die korrigierte Zeit.
4. `nonce` noch nicht gesehen (Nonce-Cache bis `expires_at + skew`, persistent über Neustarts). Der Cache (`agent/internal/nonce`) schreibt ein append-only JSONL-Journal (Version 2, `0600`, `O_NOFOLLOW|O_NONBLOCK|O_CLOEXEC`, `fsync` je Eintrag) mit atomarer Kompaktierung (temp-Datei + `fsync` + `rename` ab `2 * max(aktive Einträge, 64)` Datensätzen), Crash-Tail-Recovery (unvollständige Schlusszeile ohne `\n` wird ignoriert und beim nächsten Schreiben kompakt neu geschrieben) und automatischer Migration alter v1-Dateien. Abgelaufene Einträge werden erst beim nächsten Eintrag mit derselben (korrigierten) Zeitbasis entfernt, nie beim Start mit der lokalen Uhr. Die späteste Ablaufzeit eines entfernten Eintrags bleibt als Untergrenze gespeichert (`pruned_until`); eine Nonce, deren Ablauf nicht danach liegt, wird als mögliches Replay abgelehnt, auch wenn die Zeitbasis zurückspringt.
5. Aktion durch lokale Policy erlaubt (`policy.services`, `packages`, `system`, `terminal` + `terminal_users`, … in agent.json; die Capabilities in `Hello` spiegeln sie).
6. Parameter validiert (z. B. Pfad innerhalb `allowed_roots`, Unit-Name syntaktisch gültig).

### 3.5 Daten-Streams

Ablauf (Beispiel Terminal):

1. Benutzer öffnet Terminal → Panel prüft Rolle, schreibt Audit-Eintrag, sendet `OpenStream{stream_id, purpose: TERMINAL, SignedAction(TerminalOpen{cols, rows, user})}`.
2. Agent prüft die Aktion und öffnet `Stream()`; erster Frame: `StreamHello{stream_id}`.
3. Panel verbindet diesen Stream mit dem WebSocket des Browsers. Frames: `Data`, `Resize`, `Close{exit_code}`.
4. Panel zeichnet Ein-/Ausgabe als asciicast v2 auf (komprimiert, verschlüsselt gespeichert).

Dasselbe Muster gilt für `LOG_FOLLOW`, `FILE_DOWNLOAD`, `FILE_UPLOAD`, `K8S_TUNNEL` und (Phase 3) `CONTAINER_LOGS`, `CONTAINER_EXEC` (WebSockets `/ws/containers/logs` und `/ws/containers/exec`, Ticket aus `ContainerService.CreateContainerStreamTicket`) sowie `GAMESERVER_CONSOLE` (`/ws/gameservers/console`, Ticket aus `GameserverService.CreateConsoleTicket`). Die Autorisierung eines Streams ist eine signierte Aktion der jeweiligen Fähigkeit; der Agent prüft sie mit derselben lokalen Policy wie andere Aktionen.

Umsetzung (Phase 1): Der Panel-Broker (`panel/internal/streams`) vergibt `stream_id`, sendet `OpenStream` über den Steuer-Stream und ordnet den eingehenden `Stream()`-Aufruf anhand von Zertifikat (Agent-ID) und `StreamHello.stream_id` zu; ein `ActionAck` REJECTED beendet das Warten sofort. Der Browser verbindet sich für das Terminal per WebSocket mit `GET /ws/terminal?ticket=…` (Ticket aus `TerminalService.CreateTerminalTicket`, einmalig, kurzlebig, an Benutzer, Sitzung, Server und Login-Benutzer gebunden; `Origin` muss `public_url` sein). Log-Follow läuft als Connect-Server-Stream (`ServiceUnitService.FollowJournal`).

### 3.6 Offline-Verhalten

- Metriken werden lokal bis `buffer_max_minutes` gepuffert (Ringpuffer im Arbeitsspeicher; bei vollem Puffer werden die ältesten Proben verworfen und nach dem Reconnect als Event `metrics_dropped` gemeldet) und nach Reconnect direkt nach `Welcome` in Paketen zu höchstens `batch_max_samples` nachgeliefert. Das Panel ignoriert doppelt gesendete Proben (eindeutiger Index auf Server und Zeit) und Proben, die näher als `metrics.min_sample_spacing` (Standard 1 s) an der vorigen Probe desselben Pakets liegen. Pakete über `metrics.max_batch_bytes` (Standard 4 MiB) oder über dem Zeilenbudget des Servers (Token-Bucket `metrics.ingest_rows_per_minute`, Standard 3000, Burst `ingest_burst_rows`, Standard 100000; eine Zeile je Probe, Platte und Interface) werden verworfen. Hello-Inventar (64 KiB), Fähigkeiten (16 KiB, höchstens 64 `file_roots`) und Event-Texte sind ebenfalls begrenzt. Ein Neustart des Agents verwirft den Puffer.
- Laufende Aktionen laufen weiter; das Ergebnis wird nach Reconnect gemeldet (Ergebnis-Outbox in `/var/lib/zenitdeck/outbox`). Angenommene Aktionen hängen am Lebenszyklus des Agent-Prozesses, nicht an der Verbindung. Ein Ergebnis, das ohne Verbindung fertig wird oder nicht mehr übertragen werden konnte, schreibt der Agent atomar als Datei (Protobuf, 0600) in die Outbox; beim Stoppen des Agents werden laufende Aktionen abgebrochen und ihr Ergebnis (`canceled`) ebenfalls gespeichert. Nach dem nächsten `Welcome` sendet der Agent die gespeicherten Ergebnisse vor allem anderen in Ablagereihenfolge und löscht jede Datei erst, nachdem sie an den Transport übergeben wurde. Die Outbox ist durch `outbox.max_entries` und `outbox.max_bytes` begrenzt; bei Überlauf fallen die ältesten Ergebnisse weg und werden nach dem Reconnect als Event `results_dropped` gemeldet. Nicht lesbare Dateien verschiebt der Agent nach `outbox/quarantine` (ebenso begrenzt). Das Panel ordnet ein spätes Ergebnis keiner wartenden Anfrage mehr zu (der Aufrufer hat beim Verbindungsabbruch bereits `disconnected` erhalten); es protokolliert das Ergebnis gedrosselt als `action result for unknown action`.
- Das Panel markiert einen Server nach 3 verpassten Heartbeats als `offline` (Alarmquelle).

---

## 4. Registrierungs- und Import-Abläufe

### 4.1 Node-Agent registrieren

```
Admin (UI)            Panel                         Zielserver
   │ "Server hinzufügen"  │                              │
   │─────────────────────►│ Token erzeugen (32 B random,  │
   │                      │ gespeichert als SHA-256-Hash, │
   │                      │ TTL 1 h, single-use, optional │
   │                      │ Tags/Cluster vorbelegt)       │
   │◄─────────────────────│ Einzeiler inkl. CA-Fingerprint│
   │                                                      │
   │  curl -fsSL https://deck/install.sh | sudo bash -s -- --token zdt_… --ca sha256:…
   │                                                      │
   │                      │◄──── install.sh, agent-Binary + .sig + SHA256SUMS
   │                      │       Script prüft Signatur (Release-Key im Script)
   │                      │       und Checksumme, installiert Binary + Unit
   │                      │                              │ Agent erzeugt Ed25519-
   │                      │                              │ Schlüssel (bleibt lokal),
   │                      │◄── Register(token, CSR, ─────│ CSR
   │                      │    Hostinfo)                 │
   │                      │ in EINER Transaktion: Token   │
   │                      │ prüfen + verbrauchen, Server  │
   │                      │ anlegen, Zertifikat ausstellen│
   │                      │──── RegisterResponse ───────►│ cert (90 Tage), CA-Chain,
   │                      │     agent_id, Signatur-Keys   │ Signatur-Public-Keys
   │                      │                              │ speichern, Dienst starten
   │                      │◄═══ Control-Stream (mTLS) ═══│
```

- Das Token wird beim ersten erfolgreichen `Register` invalidiert, auch wenn danach etwas fehlschlägt (Neuversuch erfordert ein neues Token). Schlägt die Registrierungs-Transaktion selbst fehl, wird sie zurückgerollt und das Token bleibt gültig.
- Servername: aus dem Hostnamen abgeleitet (höchstens 63 Zeichen). Ist er vergeben, wird `-2`, `-3`, … angehängt (der Stamm wird dafür gekürzt, sodass das Ergebnis höchstens 63 Zeichen hat). Registrieren sich mehrere Rechner mit gleichem Hostnamen gleichzeitig, verliert eine Transaktion am Unique-Constraint `servers_name_key`; sie wird mit dem nächsten freien Namen wiederholt (höchstens 5 Versuche).
- Inventar: Der Agent begrenzt den Netzwerkteil auf `inventory.max_interfaces` Schnittstellen (Standard 64, höchstens 1024) mit je `inventory.max_addresses_per_interface` Adressen (Standard 16, höchstens 256). Bevorzugt bleiben physische Schnittstellen (`/sys/class/net/<name>/device` existiert, Feld `physical`), dann solche mit globaler Adresse, dann nach Name; bei Adressen globale vor link-lokalen. Weggelassenes zählen `interfaces_omitted` und `addresses_omitted`. Das Panel lehnt zu große Inventare nicht mehr ab, sondern kürzt sie selbst auf höchstens 64 KiB gespeichertes JSON (überlange Textfelder werden UTF-8-sicher abgeschnitten, überzählige Schnittstellen weggelassen und in `interfaces_omitted` addiert) und protokolliert das gedrosselt. Das gilt für `Register`, `Hello` und `Inventory`.
- Offene Tokens können in der API aufgelistet (`ListEnrollTokens`, Operator) und widerrufen werden (`RevokeEnrollToken`, Admin, Audit `enroll_token.revoke`); ein widerrufenes Token verhält sich wie ein unbekanntes. Verbrauchte und abgelaufene Tokens löscht das Panel alle `enroll.token_cleanup_interval` (Standard 1 h), sobald sie älter als `enroll.token_retention` sind (Standard 7 Tage).
- `CreateEnrollToken` liefert neben dem Einzeiler den Fingerprint des Release-Schlüssels (`release_key_fingerprint`, `sha256:` über den DER-kodierten Public-Key) und einen Befehl für die geprüfte Installation (`verified_install_command`, RELEASES.md „Geprüfte Installation“). Ohne gültiges `release.pub` bleiben beide leer.
- Fehlversuche mit ungültigen Tokens sind rate-limitiert (pro IP) und landen im Audit-Log.
- Zertifikatserneuerung: ab 2/3 der Laufzeit sendet der Agent im Heartbeat eine neue CSR; das Panel liefert `CertRenewal`. Das Panel stellt nur aus, wenn die CSR denselben öffentlichen Schlüssel wie das verbundene Zertifikat trägt, das Zertifikat im Erneuerungsfenster liegt (`agent.renewal_fraction`, Standard 2/3, abzüglich `agent.renewal_slack`, Standard 1 h, für Uhrenabweichungen) und seit der letzten Ausstellung für diesen Agent (`agent_certs`, auch über Neustarts hinweg) mindestens `agent.renewal_min_interval` (Standard 1 h) vergangen ist. Das neue Zertifikat und der Audit-Eintrag `agent.cert_renew` (alte/neue Seriennummer und Ablaufdaten) werden in einer Transaktion geschrieben; abgelehnte Anfragen zählt `zenitdeck_agent_cert_renewals_total{result}` und protokolliert das Panel gedrosselt.
- Nach einer gespeicherten Erneuerung beendet der Agent die laufende Verbindung und verbindet sich sofort (ohne Backoff) mit dem neuen Zertifikat neu. Sobald das Panel eine Verbindung mit einem Zertifikat annimmt, widerruft es in einer Transaktion alle älteren, noch nicht widerrufenen Zertifikate desselben Agents (Audit `agent.cert_retire` mit `cert_serial` und `retired_serials`). Ein gestohlenes Vorgänger-Zertifikat ist damit wertlos, sobald der Agent mit dem neuen verbunden war.
- Widerruf: `RevokeAgentCertificates` (Admin, frische 2FA, Name des Servers) widerruft alle Zertifikate eines Agents in einer Transaktion mit dem Audit-Eintrag `agent.cert_revoke` und trennt die Verbindung; der Server bleibt erhalten.
- Neu-Enrollment: `CreateEnrollToken` mit `server_id` (Admin, frische 2FA, Audit `enroll_token.create_reenroll`; `name` und `labels` müssen leer sein) erzeugt ein an den Server gebundenes Token (`enroll_tokens.server_id`, in `ListEnrollTokens` mit `server_id`/`server_name`). `Register` damit übernimmt in einer Transaktion den bestehenden Server: ID, Name, Labels und Metriken bleiben, alle bisherigen Zertifikate werden widerrufen, das neue Zertifikat wird für die bestehende ID ausgestellt (CN = ID), das Inventar ersetzt und `agent.reenroll` auditiert; eine noch offene Verbindung des alten Agents wird getrennt. Existiert der Server nicht mehr, antwortet `Register` mit `failed_precondition`, und das Token bleibt unverbraucht.
- Die Liveness-Prüfung des Gateways trennt Verbindungen, deren Client-Zertifikat während der Verbindung abläuft (`cert_expired`); der Agent kann mit einem abgelaufenen Zertifikat ohnehin nicht neu verbinden und muss neu registriert werden (`zenitdeck-agent status` zeigt das an, `agent/README.md`).

### 4.2 Bestehenden Kubernetes-Cluster importieren

1. Admin wählt „Cluster importieren“, Name und Modus (`full` / `readonly`).
2. Panel erzeugt ein Import-Token (single-use, TTL 1 h) und zeigt:
   `kubectl apply -f https://deck.example.org/import/<token>.yaml`
3. Das YAML enthält: Namespace `zenitdeck-system`, ServiceAccount, ClusterRole(s) + Bindings je nach Modus, Secret mit Bootstrap-Konfiguration (Panel-Endpoint, CA-Fingerprint, Import-Token), Deployment (Image per Digest gepinnt), NetworkPolicy (nur Egress zu Panel und API-Server).
   Der Abruf des YAML verbraucht das Token **nicht**; das tut erst die Registrierung. So kann das YAML vorab geprüft werden (`curl … | less`).
4. Cluster-Agent startet, erzeugt Schlüssel, registriert sich per `Register` (Typ `CLUSTER_AGENT`), erhält Zertifikat, speichert es im eigenen Secret (Recht `update` nur auf genau dieses Secret), entfernt das Token aus dem Secret.
5. Panel baut über den Tunnel Informer auf, liest Version und Nodes und verknüpft Nodes mit ZenitDeck-Servern (siehe 6.4).

### 4.3 Neu aufgesetzter Cluster

Bei von ZenitDeck erstellten Clustern installiert der Workflow den Cluster-Agent im letzten Schritt über den Node-Agent des ersten Control-Plane-Servers (`KubernetesAction.ApplyBootstrapManifest`, lokal mit dem Admin-kubeconfig des Nodes). Das Panel braucht dafür das Admin-kubeconfig **nicht** zu speichern.

---

## 5. Tunnel zur Kubernetes-API

### 5.1 Prinzip

```
client-go / Helm-SDK (Panel)
   │  rest.Config{Host: "https://cluster-<id>.tunnel", Transport: tunnelTransport}
   ▼
tunnelTransport ── öffnet K8S_TUNNEL-Stream zum Cluster-Agent ── HTTP/1.1-Request (inkl. Upgrade)
                                                                       │
Cluster-Agent: httputil.ReverseProxy
   - entfernt eingehende Authorization- und Impersonate-*-Header
   - setzt Impersonate-User/-Group aus dem signierten Tunnel-Header
   - setzt eigenen ServiceAccount-Token (projected, auto-rotiert)
   - TLS zu https://kubernetes.default.svc mit der in-cluster CA
   ▼
kube-apiserver  (RBAC + Audit sehen den echten ZenitDeck-Benutzer)
```

- Jeder HTTP-Request (inkl. Watch, Logs, Exec/Attach/Port-Forward per SPDY- bzw. WebSocket-Upgrade) läuft als eigener `K8S_TUNNEL`-Stream. Die HTTP/2-Multiplexing-Eigenschaften der gRPC-Verbindung tragen die Parallelität.
- Pro Tunnel-Stream schickt das Panel einen signierten Header `{cluster_id, impersonate_user, impersonate_groups, expires_at, nonce}`. Der Cluster-Agent nimmt keine Impersonation-Angaben aus dem eigentlichen HTTP-Request. Beide Proxys (`panel/internal/k8s/kubeproxy` und `cluster-agent/internal/kubeproxy`) entfernen Identitäts- und Forwarding-Header einschließlich nicht-kanonischer Map-Schlüssel per `delete(h, k)`, strippen RFC-7230-`Connection`-nominierte Hop-by-Hop-Header, prüfen `101`-Upgrade-Antworten strikt und erzwingen Request-Body-Limits mit `413` (im Panel-Proxy über `maxBytesTracker`; Details in SECURITY.md 4.4).
- **Panel-interne Hintergrundzugriffe** (Informer für Live-Ansichten, Health-Checks) laufen als `system:serviceaccount:zenitdeck-system:zenitdeck-cluster-agent` ohne Impersonation, aber nur lesend. Schreibende Aktionen erfolgen **immer** impersoniert als handelnder Benutzer.

### 5.2 Informer und Live-Ansichten

- Pro Cluster ein `dynamicinformer`-Cache, der **nur** für Ressourcentypen gestartet wird, die gerade jemand ansieht (Referenzzählung, Abbau nach 5 min Inaktivität). Ausnahmen, die immer laufen: Nodes, Namespaces, Events (für Health und Alarme), Pods (für Fehlerzustände).
- Das Frontend abonniert per Connect-Server-Streaming `WatchResources(cluster, gvr, namespace, labelSelector)` und erhält `ADDED/MODIFIED/DELETED`-Events. Berechtigungen werden vor dem Abonnieren per `SelfSubjectAccessReview` (impersoniert) geprüft, damit der gemeinsame Cache keine Daten an Unberechtigte liefert.
- Secrets werden im Panel nie gecacht, sondern auf Anfrage impersoniert gelesen und im Frontend maskiert (Klartext nur nach expliziter Aktion, auditiert).

### 5.3 kubeconfig-Proxy für Benutzer

- Benutzer lädt pro Cluster ein kubeconfig herunter:
  `server: https://deck.example.org/k8s/clusters/<cluster-id>`, `token: zdk_…`.
- Token: zufällig, als Hash gespeichert, gebunden an Benutzer + Cluster, Standard-TTL 8 h (konfigurierbar), jederzeit widerrufbar; beim Sperren oder Löschen eines Benutzers automatisch ungültig. Optional `exec`-Credential-Plugin über die CLI (`zenitdeck kube-credential`), das kurzlebige Tokens automatisch holt.
- Panel authentifiziert, ermittelt die Rollen (global + pro Cluster) und leitet über den Tunnel mit Impersonation `zenitdeck:user:<username>` / Gruppen `zenitdeck:role:<rolle>` weiter. Jeder schreibende Request (Methode ≠ GET/LIST/WATCH) wird auditiert.

### 5.4 RBAC-Abbildung

| ZenitDeck-Rolle | Kubernetes-Gruppe | Standard-Binding |
|---|---|---|
| Admin | `zenitdeck:role:admin` | ClusterRoleBinding → `cluster-admin` |
| Operator | `zenitdeck:role:operator` | ClusterRoleBinding → `zenitdeck-operator` (wie `edit` + Nodes cordon/drain, ohne RBAC-Änderung) |
| Read-only | `zenitdeck:role:readonly` | ClusterRoleBinding → `view` |

- Pro Cluster und optional pro Namespace überschreibbar (dann RoleBinding im Namespace statt ClusterRoleBinding).
- Die Bindings werden vom Panel verwaltet (Label `zenitdeck.io/managed=true`) und bei Drift angeglichen.
- Vorhandene RBAC-Regeln (alle Roles, ClusterRoles, Bindings) werden read-only angezeigt, inkl. „Wer darf was?“-Ansicht für ein Subjekt.

---

## 6. Datenmodell

PostgreSQL ≥ 16 mit TimescaleDB-Extension. Alle IDs als UUIDv7. Verschlüsselte Spalten tragen das Suffix `_enc` (Envelope-Verschlüsselung, siehe SECURITY.md).

### 6.1 Kern

```
users(id, username, display_name, email, password_hash, disabled, global_role,
      oidc_subject, created_at, last_login_at)
user_totp(user_id, secret_enc, confirmed_at)
user_webauthn(id, user_id, credential_id, public_key, sign_count, name, created_at)
sessions(id_hash, user_id, created_at, expires_at, ip, user_agent, mfa_at)
api_tokens(id, user_id, name, token_hash, scopes, expires_at, revoked_at)

servers(id, name, hostname, agent_id, status, os, kernel, arch, agent_version,
        last_seen_at, maintenance_until, created_at)
server_labels(server_id, key, value)                       -- Tags/Labels
agent_certs(serial, server_id|cluster_agent_id, not_after, revoked_at)
enroll_tokens(id, token_hash, kind[node|cluster], expires_at, used_at,
              preset jsonb, created_by, server_id)   -- server_id: Neu-Enrollment
agent_events(id, server_id, time, kind, message, details jsonb)
              -- neueste agent.events_keep pro Server

logical_clusters(id, name, type, description, config jsonb, created_at)
              -- type = 'generic' | 'k3s' | 'rke2' | 'proxmox' | 'ceph' |
              --        'ha-keepalived' | 'ha-patroni' | 'ha-redis-sentinel'
              --        (panel/internal/clustertypes, cluster-plugins.md)
logical_cluster_members(cluster_id, server_id, roles text[])  -- frei definierbare Rollen
cluster_config_items(id, cluster_id, kind[ssh_keys|firewall|packages|sysctl|ntp],
                     desired jsonb, version)
drift_reports(id, cluster_id, server_id, item_id, observed jsonb, in_sync, checked_at)

-- Benutzer und SSH-Schlüssel (00010_accounts)
ssh_keys(id, name, owner_user_id, key_type, public_key, fingerprint, comment,
         expires_at, expiry_processed_at, created_by, created_at)
ssh_key_assignments(key_id, target_kind[server|logical_cluster], target_id, unix_user)
ssh_inline_keys(server_id, unix_user, fingerprint, type, public_key, comment)   -- SetAuthorizedKeys
ssh_key_sync_state(server_id, unix_user, fingerprints, synced_at)

-- Firewall (00011_firewall)
firewall_templates(id, name, description, ruleset jsonb, created_by, updated_by)
firewall_applies(id, server_id, state[planned|applied|confirmed|rolled_back|failed],
                 ruleset jsonb, previous_ruleset jsonb, warnings jsonb,
                 rollback_deadline, job_id, reverts_apply_id, ...)
              -- höchstens ein offener Apply (planned/applied) pro Server
```

Job-Arten: `accounts.ssh_keys.sync` (verteilt die effektiven Schlüssel eines Servers bzw. logischen Clusters; Abgleich-Ziel = Bibliothek ∪ Cluster-Zuordnungen ∪ Inline-Schlüssel, abgelaufene ausgenommen) und `firewall.apply` (Apply mit Rollback-Frist, Trennen der Verbindung, Bestätigung über die neue Verbindung; ein vom Panel unterbrochener Apply wird nicht wiederholt, sondern als fehlgeschlagen markiert). Drift-Arten: `ssh_keys` (Spezifikation `{"unix_user": "…"}`, Soll aus der Schlüsselbibliothek) und `firewall` (Soll als Regelsatz oder Vorlagenname; nicht automatisch angleichbar, Änderungen laufen nur über den geschützten Apply).

### 6.2 Kubernetes

```
k8s_clusters(id, name, origin[provisioned|imported], distribution[k3s|rke2|kubeadm|other],
             version, agent_mode[full|readonly], status, api_health jsonb,
             config jsonb,              -- CNI, CIDRs, Ingress, StorageClass (bei provisioned)
             secrets_enc,               -- Join-Token, S3-Zugang für Snapshots
             created_at)
cluster_agents(id, k8s_cluster_id, agent_version, last_seen_at)

k8s_memberships(server_id UNIQUE, k8s_cluster_id, role[control-plane|worker|etcd],
                node_name, joined_at)  -- höchstens eine pro Server

k8s_role_bindings(id, k8s_cluster_id, namespace NULL, subject_kind[user|role],
                  subject, k8s_cluster_role)
kubeconfig_tokens(id, user_id, k8s_cluster_id, token_hash, expires_at, revoked_at)

helm_repositories(id, name, url, credentials_enc, oci bool, created_by, created_at, updated_at)
helm_repository_indexes(repository_id, content (gzip json), digest, chart_count,
                        version_count, fetched_at, last_attempt_at, last_error)
helm_operation_values(job_id, values_enc)   -- nur solange der Helm-Job läuft
etcd_snapshots(id, k8s_cluster_id, name, location, size, created_at, kind[manual|scheduled])
k8s_metrics (Hypertable)   -- Cluster-/Node-Kennzahlen des Kubernetes-Monitorings
```

Migrationen: `00012_kubernetes` (Cluster, Cluster-Agents, Import- und kubeconfig-Tokens, Rollenbindungen, Memberships), `00013_k8s_provisioning` (Provisionierungsläufe, Snapshots), `00014_helm`, `00015_k8s_monitoring`. Job-Arten: `k8s.rbac_reconcile` (Intervall `kubernetes.rbac_reconcile_interval`), `k8s.token_cleanup` (stündlich), `k8s.provision` (Provisionierungsläufe; ein unterbrochener Lauf wird nicht wiederholt), `k8s.etcd_snapshot_sweep`, `k8s.node_drain`, `helm.index_refresh`, `helm.install`, `helm.upgrade`, `helm.rollback`, `helm.uninstall`. Join-Token und S3-Zugang erscheinen nie im Klartext in Plänen, Schritt-Ergebnissen, Audit oder Logs.

### 6.3 Betrieb

Skizze; das verbindliche Schema steht in `panel/internal/db/migrations` (Phase 1: `00005_updates_jobs`, `00006_clusters`, `00007_rollouts`, `00008_alerts`, `00009_terminal`, `00010_accounts`, `00011_firewall`; Phase 2: `00012`–`00015`; Phase 3: `00016`–`00020` mit u. a. `api_tokens`, Container-/Compose-Bibliothek, Playbooks, Gameservern und Backups). Migrationsnummern dürfen Lücken haben, aber nie doppelt vorkommen.

```
jobs(id, kind, payload jsonb, status, run_at, attempts, locked_by, locked_until,
     created_by, audit_id)                     -- Queue mit FOR UPDATE SKIP LOCKED
workflows(id, kind, target jsonb, plan jsonb, status, current_step,
          strategy jsonb, created_by, confirmed_by, created_at, finished_at)
workflow_steps(id, workflow_id, idx, batch, target_server_id, action jsonb,
               status, started_at, finished_at, result jsonb)

metrics (Hypertable): (time, server_id, metric, labels jsonb, value)
   + Continuous Aggregates 1 min / 1 h, Retention: roh 7 d, 1 min 30 d, 1 h 400 d (konfigurierbar)

alert_rules(id, scope jsonb, condition jsonb, for_seconds, severity, channels uuid[], enabled)
alert_channels(id, kind[mail|discord|telegram], config_enc)
alert_events(id, rule_id, target, state[firing|resolved], started_at, resolved_at, notified_at)

audit_log(id, ts, actor_user_id, actor_ip, action, target_kind, target_id,
          request jsonb, result[ok|error|denied], error, prev_hash, hash)
terminal_sessions(id, user_id, target, started_at, ended_at, recording_enc_ref)
api_tokens(id, user_id, name, prefix, token_hash unique, role, dangerous,
           created_at, expires_at, last_used_at, last_used_ip, revoked_at, revoked_by)
                                               -- nur SHA-256 des Tokens; Rolle = min(Token, Benutzer)
encryption_keys(id, wrapped_dek, kek_id, created_at, retired_at)
```

### 6.4 Server ↔ Kubernetes-Node-Verknüpfung

- Bei **provisionierten** Clustern ist die Zuordnung durch `k8s_memberships` gesetzt.
- Bei **importierten** Clustern versucht das Panel, Nodes zuzuordnen: zuerst über `node.status.nodeInfo.machineID` = `/etc/machine-id` des Agents, ersatzweise über InternalIP + Hostname. Vorschläge werden angezeigt und müssen bestätigt werden; danach entsteht ein `k8s_memberships`-Eintrag.
- Nodes ohne ZenitDeck-Server (z. B. Managed-Cluster) existieren nur in der Kubernetes-Sicht.
- Ein Server ohne Membership ist „eigenständig“; Rollenwechsel (eigenständig → Node → eigenständig) laufen nur über Join-/Remove-Workflows, damit Zustand und Realität übereinstimmen.

---

## 7. Job- und Workflow-Engine

- **Jobs**: einfache, einzelne Aufgaben (Alarm senden, Metrik-Aggregation anstoßen, geplante Updates). Worker im Panel holen Jobs per `SELECT … FOR UPDATE SKIP LOCKED`; `LISTEN/NOTIFY` weckt Worker sofort.
- **Workflows**: mehrstufige, idempotente Abläufe mit Plan → Bestätigung → Ausführung:
  - Gestaffelter Rollout: `strategy = {batch_size, max_failures, health_check, pause_between_seconds}`.
  - Jeder Schritt ist eine typisierte Agent-Aktion oder eine Kubernetes-Operation (cordon, drain, uncordon, wait-node-ready).
  - Nach jedem Batch Health-Check (Agent online, definierte Units aktiv, bei Nodes: `Ready` und keine neuen Pods in Fehlerzuständen). Fehlschlag → Abbruch, Status `paused_on_failure`, manuelles Fortsetzen oder Abbrechen.
  - Zustand vollständig in `workflows`/`workflow_steps`; ein Panel-Neustart setzt Workflows fort.
  - Abgeschlossene Workflows (`succeeded`, `failed`, `aborted`) werden nach `rollout.retention` (Standard 180 Tage, `0` = unbegrenzt) mit ihren Schritten gelöscht; die Bereinigung läuft alle `rollout.cleanup_interval` (Standard 1 h) in Portionen von `rollout.cleanup_batch_size` und schreibt nur dann einen Audit-Eintrag `rollout.cleanup` (Anzahl), wenn etwas gelöscht wurde. Aktive Workflows werden nie gelöscht.
- Beenden des Panels: Laufende Jobs erhalten `jobs.shutdown_grace`; die Agent-Verbindungen werden erst geschlossen, wenn die Job-Engine fertig ist (höchstens `jobs.shutdown_grace` + `http.shutdown_timeout`), damit laufende Agent-Aktionen nicht mit „agent disconnected“ scheitern. Jobs, die bis dahin nicht fertig sind, werden je nach Art wieder eingereiht („released: panel shutting down“) oder mit „panel shut down while the job was running; outcome unknown“ beendet.
- Neustart beim Update: Die Wartezeit auf den Neustart zählt eine Trennung des Agents nur, wenn sie frühestens 2 s vor dem geplanten Neustartzeitpunkt liegt; kurze Verbindungsabbrüche vorher (Netz, Agent-Neustart) gelten nicht als Neustart. Erfolg ist eine Trennung mit anschließender Verbindung oder eine neuere Boot-Zeit des Servers.
- Rollout-Wiederherstellung beim Start (`RecoverOrphans`): Für einen aktiven Workflow ohne Runner-Job oder mit erfolgreich beendetem Runner wird ein neuer Runner eingereiht; ein laufender oder wartender Runner bleibt unberührt. Ist der Runner-Job fehlgeschlagen, wird der Workflow als `failed` beendet („rollout runner failed: …“), ist er abgebrochen worden, als `aborted`; offene Schritte werden abgebrochen, wartende Kind-Jobs storniert und jeweils ein Audit-Eintrag (`rollout.fail` bzw. `rollout.abort`, Akteur `system`) geschrieben. Ein abgebrochener Runner wird also nie neu gestartet. Runner-Jobs (`rollout.run`) lassen sich nicht über `CancelJob` abbrechen (FailedPrecondition mit Hinweis auf `AbortRollout`).
- Gespeicherte Rollout-Definitionen (Ziel, Aktion, Strategie, Plan, Schritt-Aktion und Health-Check) werden streng dekodiert (unbekannte Felder und überzählige Daten sind Fehler). Eine ungültige Definition wird nie ausgeführt: Der Runner beendet den Workflow als `failed` mit Audit-Eintrag; `GetRollout`/`WatchRollout` liefern die lesbaren Teile, `ListRollouts` überspringt den Eintrag mit Log-Meldung, Aktionen darauf antworten mit FailedPrecondition.
- Löschen eines Servers storniert in derselben Transaktion alle **wartenden** Jobs mit diesem Server als Ziel (Grund „server deleted“); die IDs stehen im Audit-Eintrag (`canceled_jobs`). Laufende Jobs enden über den normalen Ablauf.
- Geplanter Neustart beim Update: Ab der Ausführung des Neustarts bis zum geplanten Zeitpunkt plus `updates.reconnect_timeout` meldet der Update-Runner den Server als „geplanter Neustart“; die Alarmauswertung unterdrückt in dieser Zeit `server_offline`-Regeln für diesen Server (andere Regeln bleiben aktiv). Nach Ablauf der Frist feuert ein weiterhin getrennter Server normal.
- Alarm-Benachrichtigungen beim Beenden: Der Notifier stellt nach dem Ende des Kontexts noch höchstens `alerts.shutdown_grace` (Standard 10 s, 0 bis 5 min; 0 = sofort verwerfen) wartende Benachrichtigungen zu; ein laufender Wiederholungs-Backoff wird dabei mit einem letzten Versuch abgeschlossen. Was danach noch in der Queue liegt, wird als `dropped` gezählt und mit Anzahl als Fehler protokolliert.
- Alarmregeln können statt aller Server, Labels oder einer Server-Liste einen logischen Cluster als Geltungsbereich haben (`scope.cluster`: `cluster_id`, optional `roles` – dann nur Mitglieder mit mindestens einer dieser Rollen). Die Mitgliedschaft wird bei jeder Auswertung neu gelesen: neue Mitglieder sind sofort erfasst, entfernte nicht mehr (offene Alarme lösen sich auf); ein gelöschter Cluster trifft keinen Server mehr. Beim Speichern muss der Cluster existieren.
- Trennt sich ein Agent während eines Paket-Upgrades, ist das Ergebnis unbekannt: Der Job wartet bis `updates.reconnect_timeout` auf die Verbindung, liest den Paketstand neu und speichert das letzte Upgrade mit Status `unknown` (in der API `UNSPECIFIED`); der Job selbst endet als fehlgeschlagen („upgrade outcome unknown“).
- Periodische Drift-Prüfung: Alle `drift.check_interval` (Standard 6 h, `0` = aus) reiht das Panel für jeden logischen Cluster mit Konfigurations-Items, dessen neuester Drift-Bericht älter ist, einen `drift.check` ein (Dedupe-Schlüssel `drift.check:<cluster>`, ein laufender manueller Check bleibt bestehen). Periodische Prüfungen überspringen Server ohne Agent-Verbindung und Server in Wartung (deren Berichte bleiben unverändert, `clusters.drift_stale_after` markiert sie als veraltet); Cluster ohne erreichbares Mitglied werden nicht eingereiht. Die Parallelität begrenzen `drift.concurrency` und `jobs.concurrency`.
- Typische Workflows: Paket-Updates mit Neustart (inkl. automatischem drain/uncordon bei Nodes), Konfigurationsangleich eines logischen Clusters, Kubernetes-Cluster erstellen, Node joinen/entfernen, Kubernetes-Upgrade, etcd-Restore.
- Fortschritt live ins Frontend über Server-Streaming (`WatchWorkflow`).

---

## 8. Plugin-Interface für Cluster-Typen

Cluster-Typen werden zur Build-Zeit eingebunden (Go-Interfaces + Registry, **keine** Go-`plugin`-.so-Dateien). Jeder Typ hat ein Panel-Teil (Planung) und – falls nötig – Agent-Aktionen (Ausführung) im Proto.

```go
package clustertypes

type Provider interface {
    Type() string                                   // "generic", "k3s", "rke2", "proxmox", "ceph", …
    Capabilities() Capabilities                     // welche Operationen unterstützt werden
    ConfigSchema() []byte                           // JSON-Schema der Typ-Konfiguration (für den UI-Assistenten)

    Preflight(ctx context.Context, spec Spec, members []Member) (PreflightReport, error)
    PlanCreate(ctx context.Context, spec Spec, members []Member) (Plan, error)
    PlanJoin(ctx context.Context, c Cluster, add []Member) (Plan, error)
    PlanRemove(ctx context.Context, c Cluster, remove []Member) (Plan, error)
    PlanUpgrade(ctx context.Context, c Cluster, target string, s RolloutStrategy) (Plan, error)
    PlanBackup(ctx context.Context, c Cluster, target BackupTarget) (Plan, error)
    PlanRestore(ctx context.Context, c Cluster, backup BackupRef) (Plan, error)

    Status(ctx context.Context, c Cluster) (Status, error)
}

type Member struct {
    ServerID string
    Role     string          // typ-spezifisch, z. B. "control-plane", "worker", "etcd", "osd"
    Facts    ServerFacts     // OS, Ressourcen, Ports, Zeit-Sync, Swap … (aus dem Agent-Inventar)
}

type Plan struct {
    Summary string
    Steps   []Step           // werden von der Workflow-Engine ausgeführt
    Warnings []string
    Destructive bool         // erzwingt Namens-Bestätigung
}

type Step struct {
    Name     string
    Batch    int             // gleiche Batch-Nummer = parallel
    Target   StepTarget      // Server, Kubernetes-Cluster oder Panel-intern
    Action   *agentv1.ActionEnvelope // oder K8sOp
    K8sOp    *K8sOperation
    HealthCheck *HealthCheck
}
```

- `generic` (logische Cluster) implementiert nur Status/Drift; Join/Remove sind reine DB-Operationen.
- `k3s` und `rke2` implementieren alle Operationen; `kubeadm` optional später.
- Phase 3: `proxmox` (pvecm), `ceph` (Status, OSDs), `ha-keepalived`, `ha-patroni`, `ha-redis-sentinel`.
- Ein Kubernetes-Cluster ist technisch ein Cluster-Typ mit zusätzlicher Tunnel-Anbindung; importierte Cluster haben einen Provider `imported` mit nur `Status`.

### 8.1 Ablauf „Cluster aufsetzen“ (k3s)

1. Server auswählen, Rollen zuweisen.
2. `Preflight`: OS unterstützt, Ports frei (6443, 10250, 2379–2380, 8472/UDP …), Zeit-Sync aktiv, Swap aus, Ressourcen ausreichend, Firewall erlaubt Cluster-Ports, Server nicht bereits Node.
3. Konfiguration nach JSON-Schema (Version, CNI, Pod-/Service-CIDR, Ingress, Storage-Klasse).
4. `PlanCreate` → Plan wird angezeigt → Bestätigung.
5. Ausführung: erster Server `k3s server --cluster-init` → Join-Token (verschlüsselt gespeichert) → weitere Server → Worker → Cluster-Agent installieren → Membership-Einträge.

---

## 9. Frontend-API

- **Connect-RPC** (empfohlen): dieselbe Proto-Toolchain wie die Agents, generierte TypeScript-Clients, Unary + Server-Streaming über HTTP/1.1 und HTTP/2, im Browser per `fetch`.
- WebSocket nur für bidirektionale Streams: Terminal, Container-Exec. Authentifizierung per Session-Cookie + kurzlebigem, einmaligem Ticket aus einem Connect-Call.
- Dienste (umgesetzt, Phase 1): `AuthService`, `ServerService`, `MetricsService`, `ServiceUnitService` (Units, Journal, Log-Follow), `UpdateService` (Updates, Neustart, Jobs), `LogicalClusterService` (Cluster, Mitglieder, Konfigurations-Items, Drift), `RolloutService`, `MaintenanceService`, `AlertService`, `TerminalService`. Die Zugriffsregeln stehen in `panel/internal/api/policy.go` (Standard: verweigern; ein Test prüft, dass jede Prozedur der eingebundenen Dienste einen Eintrag hat).
- Dienste (umgesetzt, Phase 1 Schritte 8–9): `AccountService` (Linux-Benutzer, Gruppen, sudo, `authorized_keys` je Server), `SSHKeyLibraryService` (Schlüsselbibliothek, Zuordnung zu Servern und logischen Clustern, Abgleich), `FirewallService` (Zustand, Plan mit Aussperr-Warnungen, geschützter Apply, Rollback, Vorlagen). Handler in `panel/internal/accountsapi` und `panel/internal/firewallapi`.
- Dienste (umgesetzt, Phase 2): `KubernetesService` (Import, Cluster, kubeconfig-Tokens, Rollenbindungen, Node-Verknüpfung; `panel/internal/k8sapi`), `ProvisioningService` (k3s/RKE2 aufsetzen, Join, Entfernen, Upgrade, etcd-Snapshots; `panel/internal/provisioningapi`), `HelmService` (`panel/internal/helmapi`), `K8sResourceService` (Ressourcen-Explorer, Logs, Exec-Tickets; `panel/internal/k8sresourcesapi`), `K8sNodeService` (cordon, drain, Labels, Taints; `panel/internal/k8snodesapi`) und `K8sMonitoringService` (Cluster-Zustand, Probleme, Kennzahlen; `panel/internal/k8smonitorapi`). Ihre Zugriffsregeln werden in `api.Policy()` zusammengeführt.
- Dienste (umgesetzt, Phase 3): `GameserverService` (`panel/internal/gameserversapi`, [gameservers.md](gameservers.md)), `BackupService` und `VeleroService` (`panel/internal/backupsapi`, [backups.md](backups.md)), `ClusterPluginService` (`panel/internal/clusterpluginsapi`, [cluster-plugins.md](cluster-plugins.md)), `ContainerService` und `ComposeService` (`panel/internal/containersapi`), `PlaybookService` (`panel/internal/playbooksapi`, [playbooks.md](playbooks.md)) und `APITokenService` (`panel/internal/apitokensapi`, für die CLI [cli.md](cli.md)). Ihre Zugriffsregeln werden ebenfalls in `api.Policy()` zusammengeführt.
- Dienste (geplant, Auszug): `PackageService`, `FileService`, `WorkflowService`, `AuditService`.
- Jede schreibende RPC: Rollenprüfung → Audit-Eintrag (`pending`) → Ausführung → Audit-Ergebnis.

---

## 10. Repository-Struktur

```
/
├── go.work                     # proto, agent, cluster-agent, panel
├── buf.yaml / buf.gen.yaml
├── proto/                      # Go-Modul …/zenitdeck/proto (generierter Code eingecheckt)
├── agent/                      # Go-Modul …/zenitdeck/agent
├── cluster-agent/              # Go-Modul …/zenitdeck/cluster-agent
├── panel/                      # Go-Modul …/zenitdeck/panel
│   ├── cmd/zenitdeck-panel
│   ├── cmd/zenitdeck           # CLI (Phase 3)
│   ├── internal/…
│   └── db/{migrations,queries} # goose + sqlc
├── panel-frontend/             # Angular + zenit-ui
├── deploy/
│   ├── helm/zenitdeck/         # Panel-Chart
│   ├── systemd/                # Panel- und Agent-Units
│   ├── docker/                 # Dockerfiles
│   └── install/install.sh      # Vorlage, vom Panel ausgeliefert
├── test/                       # Integrations-/E2E-Setups (testcontainers, kind/k3d, Playwright)
├── docs/
├── .golangci.yml
└── Makefile                    # gen, lint, test, build, release
```

---

## 11. Betrieb und Auslieferung

- **Panel**: einzelnes Binary (Frontend eingebettet) und Docker-Image. Betrieb per systemd auf eigener VM (empfohlen, unabhängig von verwalteten Clustern), per Docker Compose oder per Helm-Chart. Installation, TLS, erster Admin, Backup, Update und Deinstallation: docs/INSTALL.md; Agents: docs/INSTALL-AGENT.md.
- **Konfiguration**: `/etc/zenitdeck/panel.json`, jeder Wert per Env-Variable überschreibbar (`ZENITDECK_…`). Geheimnisse (Master-Key, DB-Passwort) nur per Env/Datei-Referenz/KMS, nie in der JSON-Datei selbst.
- **Releases**: GitHub Actions bauen Agent (amd64/arm64), Cluster-Agent-Image und Panel; Signatur der Binaries mit einem **Release-Signaturschlüssel** (rohe Ed25519-Signaturen, 64 Byte, über `SHA256SUMS` und jedes Binary; erzeugt mit `zenitdeck-release-sign`, prüfbar mit `openssl pkeyutl -verify -pubin -rawin`, kein minisign) und der Images mit cosign. Layout und Ablauf: docs/RELEASES.md. Agent-Releases werden mit `zenitdeck-panel releases import` (Prüfung von Schlüssel-Fingerprint, Signatur und Prüfsummen, atomar) in `releases_dir` übernommen; das Panel liefert sie samt Signatur an Agents und `install.sh` aus. Ein gemeinsames, signiertes `SHA256SUMS` deckt alle Release-Assets ab (Panel, CLI, Agents, Tarballs, Image-Referenzen).
- **Selbst-Update des Agents** (signierte Aktion `agent_update`, `proto/zenitdeck/agent/v1/agent_update.proto`, Feld 120; Bedienung: INSTALL-AGENT.md 5.1):
  - *Panel*: `UpdateService.UpdateAgents` (operator; Downgrade zusätzlich `allow_downgrade` + frischer zweiter Faktor) löst die Zielversion in `releases_dir` auf (leer/`latest` → `agent/latest`; es muss ein `zenitdeck-agent-linux-*` mit `.sig` vorliegen), prüft zuerst alle Server-IDs (unbekannte ID → `NotFound`, kein Job), überspringt Server mit gleicher Version, ohne Verbindung, mit nicht freigegebenem Downgrade oder ohne Capability `self_update` und legt je Server einen Job `updates.agent` an (Dedupe-Schlüssel `agent-update:<server>`, Audit `agent.update` in derselben Transaktion). Der Job (keine Wiederholung, Lease-Ablauf = fehlgeschlagen) sendet die Aktion, wartet danach, bis der Server mit der Zielversion in `servers.agent_version` (aus `Hello`) verbunden ist, und meldet „rolled back“, wenn nach der Bestätigungsfrist wieder die alte Version kommt; Ergebnis-Audit `agent.update.finished` (Actor `system`). Ein Verbindungsabbruch vor dem Ergebnis ist kein Fehler: die Version beim Reconnect entscheidet.
  - *Agent* (`agent/internal/selfupdate`): Download von `<enroll_url>/releases/agent/<version>/zenitdeck-agent-linux-<arch>{,.sig}` (URL vom Agent gebaut, Größe begrenzt), Ed25519-Prüfung gegen den im laufenden Binary eingebetteten Release-Key (`agent/internal/release`; das Panel besitzt keinen privaten Release-Key, SECURITY.md 4.10), Probelauf `<neu> version` muss exakt die Zielversion melden, Downgrade nur mit signiertem `allow_downgrade` **und** lokalem `self_update.allow_downgrade` (von einer Release-Version aus zählt auch ein Ziel ohne semantische Version als Downgrade). Danach: altes Binary nach `<binary>.bak`, Zustand `self-update.json` (0600) im State-Verzeichnis, Rollback-Timer `systemd-run --on-active=<confirm> … <binary>.bak self-update-rollback --id <id>`, atomarer `rename` des neuen Binaries, Ergebnis senden, nach 3 s Exit 75 → systemd `Restart=always` startet die neue Version (bewusst kein `exec` im Prozess: systemd setzt Cgroup, Umgebung und Härtung sauber neu, und ein hängender Start fällt unter denselben Rollback-Pfad).
  - *Bestätigung/Rollback*: Das neue Binary bestätigt nach dem ersten `Welcome` (Zustandsdatei löschen, Timer stoppen, Event `agent_update_confirmed`). Feuert der Timer vorher, beansprucht das alte Binary den Zustand per `rename` (Bestätigung und Rollback schließen sich so gegenseitig aus), kopiert `.bak` zurück, startet die Unit neu; der wiederhergestellte Agent meldet `agent_update_rolled_back`. Startet nach einem Update eine andere als die erwartete Version, wird das als `agent_update_failed` gemeldet. Fehlt beim Start des neuen Binaries mit unbestätigtem Update der Timer (transiente Units überleben keinen Reboot), wird er mit der ursprünglichen Frist (mindestens 60 s) neu gestellt. Ohne systemd (kein `INVOCATION_ID`) oder solange ein Update unbestätigt ist, lehnt der Agent ab.
  - *Policy*: `policy.self_update` (Neuinstallation `true`, fehlt der Schlüssel in einem bestehenden `policy`-Abschnitt: aus); Capabilities melden `self_update`. `install.sh --upgrade` bleibt als Weg für ältere Agents und für Notfälle.
- **Skalierung**: MVP = eine Panel-Instanz (internes Werkzeug, Agents reconnecten automatisch). Die Architektur hält HA offen (Verbindungsregister in Postgres, Weiterleitung zwischen Instanzen), wird aber nicht im MVP umgesetzt.

## 12. Tests und Qualität

- Go-Unit-Tests table-driven; Paketmanager- und Firewall-Backends gegen aufgezeichnete Ausgaben.
- Integrationstests mit testcontainers-go: Postgres/TimescaleDB, Node-Agent in Containern (Debian, Ubuntu, Rocky, Alma, Arch) mit systemd.
- Kubernetes-Tests gegen k3s in Docker (testcontainers k3s-Modul) bzw. kind: Import, Tunnel, Impersonation, Watches, Exec, Helm.
- E2E fürs Panel mit Playwright.
- Linting: golangci-lint, `buf lint`/`buf breaking`, ESLint fürs Frontend.

---

## 13. Offene Entscheidungen

Bitte bestätigen oder korrigieren:

1. **Metriken**: TimescaleDB-Extension in derselben Postgres-Instanz (empfohlen) statt separatem Prometheus/VictoriaMetrics. Optional später Prometheus-Remote-Read/-Export.
2. **Frontend-API**: Connect-RPC (empfohlen) statt REST/chi/OpenAPI.
3. **Agent-Port**: separater mTLS-Listener `:8443` (empfohlen) statt alles auf `:443`.
4. **Panel-HA**: Für das MVP reicht eine Instanz?
5. **Node-Agent läuft als root** (für Pakete, Firewall, Benutzer nötig), begrenzt durch typisierte Aktionen, lokale Policy und systemd-Härtung – statt Aufteilung in unprivilegierten Agent + privilegierten Helper (mehr Komplexität). Siehe SECURITY.md.
6. **Cluster-Agent `full`-Modus** ist faktisch cluster-admin-äquivalent (nötig für Helm/CRDs/RBAC-Verwaltung); Benutzeraktionen laufen impersoniert. Einverstanden?
7. **Go-Modulpfad**: `github.com/zenit-hosting-de/zenitdeck/{proto,agent,cluster-agent,panel}`?
8. **Release-Signatur**: minisign-Schlüssel als GitHub-Actions-Secret (oder lieber offline signieren / cosign keyless)? *Umsetzung:* Ed25519-Schlüssel als GitHub-Actions-Secret, Signaturen im rohen Ed25519-Format statt minisign, damit `install.sh` nur `openssl` braucht (siehe Abschnitt 11 und docs/RELEASES.md).
9. **Mail-Versand für Alarme**: SMTP mit eigener Konfiguration ausreichend?
