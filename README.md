# ZenitDeck

Selbst gehostetes Management-Panel für Linux-Server und Kubernetes-Cluster.

| Komponente | Verzeichnis | Auslieferung |
|---|---|---|
| Panel (Go, Angular-Frontend eingebettet) | `panel/`, `panel-frontend/` | Binary `zenitdeck-panel-linux-{amd64,arm64}`, Image `ghcr.io/zenit-hosting-de/zenitdeck-panel` |
| Node-Agent | `agent/` | `zenitdeck-agent-linux-{amd64,arm64}`, installiert über `install.sh` des Panels |
| Cluster-Agent | `cluster-agent/` | Image `ghcr.io/zenit-hosting-de/zenitdeck-cluster-agent` (per Digest) |
| CLI `zenitdeck` | `panel/cmd/zenitdeck` | `zenitdeck-cli-<os>-<arch>` |

Jedes Release enthält ein mit dem Release-Schlüssel signiertes `SHA256SUMS` über alle Assets; Images werden per Digest referenziert (bei öffentlichem Repository zusätzlich cosign-signiert).

## Installation und Betrieb

- [docs/INSTALL.md](docs/INSTALL.md): Panel auf einer VM (systemd, `install-panel.sh`), mit Docker Compose oder Helm; PostgreSQL/TimescaleDB, TLS, erster Administrator mit TOTP, Backup, Update, Deinstallation.
- [docs/INSTALL-AGENT.md](docs/INSTALL-AGENT.md): Agent-Releases ins Panel übernehmen, Agents auf Debian, Ubuntu, RHEL-Familie und Arch installieren, aktualisieren und entfernen, Release-Artefakte prüfen.

## Weitere Dokumentation

- [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md): Architektur
- [docs/SECURITY.md](docs/SECURITY.md): Sicherheitsmodell
- [docs/monitoring.md](docs/monitoring.md): Monitoring des Panels (Prometheus-Scrape-Konfiguration, Alarmregeln, Grafana-Dashboard)
- [docs/RELEASES.md](docs/RELEASES.md): Release-Layout und `install.sh`
- [docs/DEVELOPMENT.md](docs/DEVELOPMENT.md): Entwicklung, Build (`make help`), Tests, CI
- [docs/cli.md](docs/cli.md): CLI
