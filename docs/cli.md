# ZenitDeck CLI (`zenitdeck`)

Die CLI spricht dieselbe Connect-API wie die Weboberfläche und authentifiziert sich mit einem persönlichen API-Token (`Authorization: Bearer zdp_…`, SECURITY.md 4.5). Quellcode: `panel/cmd/zenitdeck`; Architektur-Überblick: [ARCHITECTURE.md 2.6](ARCHITECTURE.md#26-cli-zenitdeck-phase-3).

## Installation und Anmeldung

- Bauen: `make build-cli` (`dist/zenitdeck`) oder die Release-Artefakte `zenitdeck-cli-<os>-<arch>` ([RELEASES.md](RELEASES.md)).
- Token anlegen: in der Weboberfläche oder mit `zenitdeck tokens create`. Das Geheimnis wird nur einmal angezeigt.
- `zenitdeck login --panel https://panel.example.org [--ca-file PATH | --ca-fingerprint sha256:…] [--token-stdin] [--no-store-token]` speichert Panel-URL, Vertrauensanker und (optional) das Token in `~/.config/zenitdeck/config.json` (Modus 0600).
- Umgebungsvariablen: `ZENITDECK_TOKEN` (Token, hat Vorrang vor der Datei), `ZENITDECK_CONFIG` (anderer Pfad der Konfigurationsdatei).

## Globale Flags

| Flag | Bedeutung |
|------|-----------|
| `-o table\|json`, `--output` | Ausgabe als Tabelle (Standard) oder als JSON (Protobuf-Feldnamen, stabil eingerückt). Darf auch nach dem Befehl stehen. |
| `--config PATH` | Konfigurationsdatei |
| `--panel URL` | Panel-URL für diesen Aufruf |
| `--timeout DURATION` | Zeitlimit je Anfrage (Standard: `timeout` der Konfiguration, sonst 30 s) |

## Befehle

| Befehl | Zweck |
|--------|-------|
| `login`, `whoami` | Anmeldung speichern, Benutzer des Tokens anzeigen |
| `servers list [--label k=v]... [--cluster ID]`, `servers get SERVER`, `servers ping SERVER` | Server (SERVER = ID oder exakter Name) |
| `services list SERVER [--pattern GLOB]... [--state STATE]...`, `services restart SERVER UNIT` | systemd-Units |
| `updates plan [--server SERVER]... [--label k=v]... [--packages]` | ausstehende Updates |
| `updates apply SERVER [--mode all\|security\|names] [--package NAME]... [--reboot never\|if-required\|always] [--autoremove] [--wait]` | Updates installieren (Neustart nur mit gefährlichem Token) |
| `clusters list`, `rollouts status [ROLLOUT-ID] [--cluster ID] [--active]` | logische Cluster und gestaffelte Rollouts |
| `alerts list [--state …]... [--server SERVER] [--limit N]`, `alerts ack ALERT-ID [--comment TEXT]` | Alarme |
| `jobs watch JOB-ID` | einem Job bis zum Ende folgen |
| `k8s clusters list`, `kubeconfig get CLUSTER [--file PATH\|-] [--ttl DURATION] [--name NAME] [--exec]`, `kube-credential --cluster ID` | Kubernetes, kubeconfig-Proxy, exec-Credential-Plugin für kubectl |
| `tokens list [--all] [--include-ended]`, `tokens create --name NAME [--role …] [--expires …]`, `tokens revoke TOKEN-ID` | persönliche API-Tokens |
| `playbooks list` | Playbooks mit Aktionsarten, eingebaut/destruktiv |
| `playbooks show PLAYBOOK [--definition]` | Playbook mit Parametern (Typ, Pflicht, Standardwert) und Schritten (Art, Bedingung, Fehlerverhalten); `--definition` gibt nur die Definition als JSON aus |
| `playbooks plan PLAYBOOK (--server SERVER... \| --label k=v... \| --cluster ID [--role ROLE]...) [--param name=value]... [--include-maintenance]` | Playbook planen (Probelauf), ergibt eine Run-ID |
| `playbooks run RUN-ID [--confirm-name NAME] [--batch-size N] [--max-failures N] [--pause DURATION] [--dry-run \| --wait \| --follow] [--poll-interval DURATION]` | geplanten Run als gestaffelten Rollout starten (`--dry-run`: nur prüfen) |
| `playbooks runs list [--playbook PLAYBOOK] [--limit N]` | Runs (neueste zuerst, optional je Playbook; Standard 50, höchstens 200) |
| `playbooks runs get RUN-ID` | Run mit Plan bzw. Schritt-Ergebnissen anzeigen |
| `playbooks runs status RUN-ID` | Run-Status und je Server Zustand und Schrittzahlen (ok, fehlgeschlagen, ignoriert, übersprungen, laufend, ausstehend) |
| `playbooks runs log RUN-ID [--follow\|-f] [--poll-interval DURATION]` | begonnene Schritte in zeitlicher Reihenfolge; `--follow` gibt jede Änderung aus, bis der Run endet |

`zenitdeck help` und `zenitdeck BEFEHL --help` zeigen die Befehle bzw. die Flags.

## Playbooks

Ablauf und Definitionsformat: [playbooks.md](playbooks.md).

```sh
zenitdeck playbooks list
zenitdeck playbooks show server-haerten          # Parameter und Schritte
zenitdeck playbooks plan server-haerten --label env=prod --param ntp_server=ntp.example.org
# Plan prüfen, optional Start trocken prüfen, dann innerhalb von playbooks.plan_ttl starten:
zenitdeck playbooks run 0190… --batch-size 2 --dry-run
zenitdeck playbooks run 0190… --batch-size 2 --follow
# später bzw. aus einer anderen Shell:
zenitdeck playbooks runs list --playbook server-haerten
zenitdeck playbooks runs status 0190…
zenitdeck playbooks runs log 0190… -f
zenitdeck playbooks runs get 0190… -o json
```

- `PLAYBOOK` ist die ID oder der Name. Genau ein Ziel ist nötig: `--server` (wiederholbar, ID oder Name), `--label` (wiederholbar, alle müssen passen) oder `--cluster` (optional mit `--role`).
- `--param name=value` wird anhand der Definition typisiert: `int` und `bool` werden geprüft, `list`-Parameter sammeln jeden Wert (einmal pro Eintrag angeben), `string`/`enum` werden unverändert übergeben. Unbekannte Parameter sind ein Aufruffehler; die eigentliche Validierung macht das Panel.
- Die Plan-ID ist die Run-ID. Destruktive Playbooks brauchen `--confirm-name` mit dem Playbook-Namen; ohne oder mit falschem Namen bricht die CLI ab, bevor etwas gestartet wird (Exit 2).
- `run --dry-run` lädt den gespeicherten Plan, prüft `--confirm-name` und die Strategie-Flags genauso wie ein echter Start und gibt Plan und Strategie aus, startet aber nichts (kein `RunPlaybook`). Ist der Run nicht mehr `planned` (z. B. abgelaufen oder schon gestartet) oder ist `expires_at` des Plans schon erreicht, endet der Probelauf mit Exit 3. Rolle, frische Zwei-Faktor-Bestätigung bzw. „gefährliches“ Token (Schritte `user`/`sudo`) prüft erst das Panel beim echten Start; der Probelauf braucht nur readonly. `--dry-run` lässt sich nicht mit `--wait`/`--follow` kombinieren.
- `--wait` fragt den Run im Abstand `--poll-interval` ab und gibt am Ende das Ergebnis aus; `--follow` (bei `run` und `runs log`) gibt stattdessen jede Statusänderung eines Schritts als Logzeile aus (`ZEIT SERVER #N SCHRITT ART STATUS [FEHLER]`), mit `-o json` als JSON-Zeile je Schritt (`PlaybookRunStep`). `--wait` und `--follow` schließen sich aus. Nicht erfolgreiche Runs liefern Exit 3. `runs log --follow` auf einen noch nicht gestarteten Run wartet, bis er gestartet wird oder abläuft. Den Rollout selbst zeigt `zenitdeck rollouts status ROLLOUT-ID`.
- `runs log` ohne `--follow` zeigt nur bereits begonnene Schritte; ausstehende Schritte zeigt `runs status` als Zahl und `runs get` einzeln.

## Rechte und gefährliche Aktionen

- Ein Token hat höchstens die Rolle seines Benutzers. API-Tokens bekommen nie WebSocket-Tickets (Terminal, Pod-Exec, Container-Logs/-Exec, Gameserver-Konsole).
- Aktionen, die in der Weboberfläche eine frische 2FA verlangen (z. B. Neustart nach Updates, Container/Stacks löschen, Gameserver löschen, Playbooks mit Schritten der Art `user`/`sudo`), gehen nur mit Tokens, die beim Anlegen in der Weboberfläche als „gefährlich“ markiert wurden. Bei `permission_denied` mit „fresh second factor“ zeigt die CLI einen entsprechenden Hinweis.
- Bei `unauthenticated` ist das Token falsch, abgelaufen oder widerrufen; `resource_exhausted` bedeutet, dass das Ratenlimit des Tokens oder der Quell-IP für fehlgeschlagene Anmeldungen erreicht ist (`api_tokens.rate_limit`, `api_tokens.failed_auth_rate_limit`); `unavailable` bedeutet, dass das Panel das Token gerade nicht prüfen kann (Datenbank nicht erreichbar) – später erneut versuchen.

## Exit-Codes

| Code | Bedeutung |
|------|-----------|
| 0 | Erfolg |
| 1 | Fehler (Panel-Antwort, Netzwerk, Konfiguration) |
| 2 | Aufruffehler (unbekannter Befehl, falsche Flags oder Argumente, fehlende Bestätigung) |
| 3 | beobachteter Job bzw. Playbook-Run endete nicht erfolgreich (`--wait`, `--follow`, `jobs watch`) bzw. `playbooks run --dry-run` auf einen Run, der nicht mehr gestartet werden kann |
