# Playbooks

Playbooks sind wiederverwendbare, geordnete Abläufe (z. B. „Server härten“), die nur aus den vorhandenen, typisierten Agent-Aktionen bestehen. Es gibt keine freien Shell-Befehle. API: `zenitdeck.api.v1.PlaybookService` (`proto/zenitdeck/api/v1/playbooks.proto`), Handler `panel/internal/playbooksapi`, Logik `panel/internal/playbooks`. Bedienung in der CLI: [cli.md](cli.md#playbooks).

## Definition

Eine Playbook-Definition ist JSON; das Schema liegt in `panel/internal/playbooks/schema.json` und wird von `ListPlaybooks` als `schema_json` ausgeliefert.

```json
{
  "name": "admin-benutzer",
  "title": "Admin-Benutzer anlegen",
  "description": "…",
  "destructive": false,
  "parameters": [
    {"name": "username", "type": "string", "required": true, "pattern": "[a-z_][a-z0-9_-]{0,31}"},
    {"name": "ssh_keys", "type": "list", "required": true, "min_items": 1},
    {"name": "sudo", "type": "enum", "options": ["full", "nopasswd", "none"], "default": "full"}
  ],
  "steps": [
    {"id": "user", "name": "Benutzer anlegen", "kind": "user", "continue_on_error": true,
     "action": {"name": "${username}", "create_home": true}},
    {"id": "sudo", "name": "sudo-Rechte setzen", "kind": "sudo",
     "action": {"user": "${username}", "level": "${sudo}"},
     "when": {"facts": {"os_family": ["debian", "rhel"]}}}
  ]
}
```

- `name`: Kleinbuchstaben, Ziffern und `-` (2–63 Zeichen), eindeutig. `destructive: true` verlangt beim Start die Bestätigung mit dem Namen.
- Parameter: Typen `string`, `int`, `bool`, `enum`, `list` mit `required`, `default`, `pattern`, `min_length`/`max_length`, `min`/`max` (int), `options` (enum), `min_items`/`max_items` (list). Fehlende Parameter erhalten ihren Standardwert.
- Schritte: `kind` ist eine Aktionsart (unten), `action` deren Felder; Werte dürfen mit `${name}` auf Parameter verweisen (`$${` ist ein wörtliches `${`). `when` überspringt einen Schritt, wenn Inventar-Fakten nicht passen (`os_id`, `os_family`, `os_version`, `arch`, `virtualization`, `package_manager`, `firewall_backend`; jeder genannte Fakt muss einem der Werte entsprechen) oder ein `bool`-Parameter (`"param"`) falsch ist. `continue_on_error` lässt den Ablauf auf dem Server nach einem Fehler weiterlaufen.
- Grenzen (Panel-Konfiguration `playbooks`): `max_definition_bytes`, `max_steps`, `max_parameters`, `max_playbooks`.

### Aktionsarten

| `kind` | Agent-Aktion | Rechte zum Ausführen |
|--------|--------------|----------------------|
| `packages` | Pakete installieren/entfernen (PackageStateAction) | operator |
| `package_upgrade` | Paket-Updates (PackageAction.Upgrade) | operator |
| `service` | systemd-Unit steuern | operator |
| `sysctl` | sysctl-Werte setzen | operator |
| `time_sync` | Zeitsynchronisation konfigurieren | operator |
| `ssh_keys` | verwaltete `authorized_keys` setzen | operator |
| `firewall` | Firewall-Regeln über den Firewall-Manager (mit automatischem Rollback nach `firewall_rollback_after`) | operator |
| `user` | Linux-Benutzer anlegen | admin + frische 2FA |
| `sudo` | sudo-Rechte setzen | admin + frische 2FA |

Eingebaute Playbooks (`panel/internal/playbooks/builtin`: `server-haerten`, `sicherheitsupdates`, `admin-benutzer`) können nicht geändert oder gelöscht werden.

## Ablauf: Plan → Run → Status

1. **Plan** (`PlanPlaybook`, CLI `zenitdeck playbooks plan`): Parameter werden geprüft, das Ziel (Server-IDs, Label-Selektor oder logischer Cluster mit Rollen) aufgelöst und die Aktionen je Server gerendert. Server in einem Wartungsfenster, offline oder ohne Inventar werden mit Grund übersprungen (`include_maintenance` nimmt Wartungsfenster mit). Nichts wird ausgeführt. Der Plan wird als Run im Status `planned` gespeichert; seine ID ist die Run-ID und gilt `playbooks.plan_ttl` lang.
2. **Run** (`RunPlaybook`, CLI `zenitdeck playbooks run RUN-ID`, Probelauf ohne Start mit `--dry-run`): startet den gespeicherten Plan unverändert als gestaffelten Rollout (`panel/internal/rollout`: Batches, Health-Checks, Pause bei Fehlern; Strategie optional). Ein Plan kann nur einmal gestartet werden; abgelaufene Pläne müssen neu geplant werden.
3. **Status** (`GetRun`/`ListRuns`, CLI `zenitdeck playbooks runs list|get|status|log RUN-ID` oder `run --wait`/`--follow`): Run-Status (`planned`, `running`, `succeeded`, `failed`, `aborted`, `expired`) und je Server und Schritt Status, Fehler und Ergebnis. Den Rollout zeigt `ClusterService.WatchRollout` bzw. `zenitdeck rollouts status`.

## CLI

Alle Befehle unter `zenitdeck playbooks` nutzen das API-Token (`ZENITDECK_TOKEN` bzw. `zenitdeck login`) und unterstützen `-o table|json`; Details in [cli.md](cli.md#playbooks).

| Befehl | API | Mindestrolle |
|--------|-----|--------------|
| `playbooks list`, `playbooks show PLAYBOOK [--definition]` | `ListPlaybooks`, `GetPlaybook` | readonly |
| `playbooks plan PLAYBOOK (--server … \| --label … \| --cluster … [--role …]) [--param name=value]…` | `PlanPlaybook` | readonly |
| `playbooks run RUN-ID [--confirm-name NAME] [--wait \| --follow]` | `GetRun` (Prüfung), `RunPlaybook` | operator (admin + gefährliches Token bei `user`/`sudo`) |
| `playbooks run RUN-ID --dry-run [--confirm-name NAME]` | nur `GetRun` | readonly (Rollen- und 2FA-Prüfung erst beim echten Start) |
| `playbooks runs list [--playbook PLAYBOOK] [--limit N]` | `ListRuns` | readonly |
| `playbooks runs get\|status RUN-ID`, `playbooks runs log RUN-ID [--follow]` | `GetRun` (Abfrage im Abstand `--poll-interval`) | readonly |

Die CLI prüft `--confirm-name` destruktiver Playbooks schon vor dem Start (auch bei `--dry-run`) und bricht mit Exit 2 ab. Anlegen, Ändern und Löschen von Definitionen bietet die CLI nicht an (Weboberfläche bzw. API).

## Rechte und Audit

- Lesen, Planen und Runs ansehen: readonly. Starten: operator; enthält der Plan Schritte der Arten `user` oder `sudo`, sind admin und eine frische zweite Faktor-Bestätigung nötig (API-Tokens nur mit dem Merkmal „gefährlich“, SECURITY.md 4.5). Anlegen, Ändern, Löschen: admin.
- Destruktive Playbooks brauchen `confirm_name` gleich dem Playbook-Namen (die CLI prüft das schon vor dem Start).
- Jede Änderung, jeder Plan und jeder Start wird mit Ergebnis auditiert (`playbook.create|update|delete|plan|run`), inklusive Parameter, Ziel und Mindestrolle.

## Konfiguration

`deploy/config/panel.example.json`, Abschnitt `playbooks`: `plan_ttl`, `plan_retention`, `maintenance_interval`, `max_playbooks`, `max_servers`, `action_timeout`, `max_result_bytes`, `max_definition_bytes`, `max_steps`, `max_parameters`, `firewall_rollback_after`.
