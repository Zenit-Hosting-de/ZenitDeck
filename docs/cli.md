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
| `servers agent-update [SERVER]... [--label k=v]... [--version VERSION] [--allow-downgrade] [--wait]` | signiertes Agent-Selbst-Update starten (mind. ein `SERVER` oder `--label`; Standard: `agent/latest`; `--allow-downgrade` nur mit gefährlichem Token und lokalem `self_update.allow_downgrade: true`, [INSTALL-AGENT.md 5.1](INSTALL-AGENT.md#51-selbst-update-über-das-panel-empfohlen)) |
| `services list SERVER [--pattern GLOB]... [--state STATE]...`, `services restart SERVER UNIT` | systemd-Units |
| `updates plan [--server SERVER]... [--label k=v]... [--packages]` | ausstehende Updates |
| `updates apply SERVER [--mode all\|security\|names] [--package NAME]... [--reboot never\|if-required\|always] [--autoremove] [--wait]` | Updates installieren (Neustart nur mit gefährlichem Token) |
| `clusters list`, `rollouts status [ROLLOUT-ID] [--cluster ID] [--active]` | logische Cluster und gestaffelte Rollouts |
| `alerts list [--state …]... [--server SERVER] [--limit N]`, `alerts ack ALERT-ID [--comment TEXT]` | Alarme |
| `jobs watch JOB-ID` | einem Job bis zum Ende folgen |
| `k8s clusters list`, `kubeconfig get CLUSTER [--file PATH\|-] [--force] [--ttl DURATION] [--name NAME] [--exec]`, `kube-credential --cluster ID [--ttl DURATION] [--no-cache]` | Kubernetes, kubeconfig-Proxy, exec-Credential-Plugin für kubectl |
| `tokens list [--all] [--include-ended]`, `tokens create --name NAME [--role …] [--expires …]`, `tokens revoke TOKEN-ID` | persönliche API-Tokens |
| `playbooks list` | Playbooks mit Aktionsarten, eingebaut/destruktiv |
| `playbooks show PLAYBOOK [--definition]` | Playbook mit Parametern (Typ, Pflicht, Standardwert) und Schritten (Art, Bedingung, Fehlerverhalten); `--definition` gibt nur die Definition als JSON aus |
| `playbooks create --file PATH\|-` | Playbook aus einer YAML- oder JSON-Definition anlegen (admin) |
| `playbooks update PLAYBOOK --file PATH\|- [--allow-rename]` | Definition eines eigenen Playbooks ersetzen (admin; eingebaute nicht) |
| `playbooks delete PLAYBOOK --confirm-name NAME` | eigenes Playbook löschen (admin; eingebaute nicht) |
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
# eigene Definitionen (admin):
zenitdeck playbooks show server-haerten --definition > vorlage.json   # als Ausgangspunkt
zenitdeck playbooks create --file ntp-setup.yaml
zenitdeck playbooks update ntp-setup --file ntp-setup.yaml
zenitdeck playbooks delete ntp-setup --confirm-name ntp-setup
```

- `PLAYBOOK` ist die ID oder der Name. Genau ein Ziel ist nötig: `--server` (wiederholbar, ID oder Name), `--label` (wiederholbar, alle müssen passen) oder `--cluster` (optional mit `--role`).
- `--param name=value` wird anhand der Definition typisiert: `int` und `bool` werden geprüft, `list`-Parameter sammeln jeden Wert (einmal pro Eintrag angeben), `string`/`enum` werden unverändert übergeben. Unbekannte Parameter sind ein Aufruffehler; die eigentliche Validierung macht das Panel.
- Die Plan-ID ist die Run-ID. Destruktive Playbooks brauchen `--confirm-name` mit dem Playbook-Namen; ohne oder mit falschem Namen bricht die CLI ab, bevor etwas gestartet wird (Exit 2).
- `run --dry-run` lädt den gespeicherten Plan, prüft `--confirm-name` und die Strategie-Flags genauso wie ein echter Start und gibt Plan und Strategie aus, startet aber nichts (kein `RunPlaybook`). Ist der Run nicht mehr `planned` (z. B. abgelaufen oder schon gestartet) oder ist `expires_at` des Plans schon erreicht, endet der Probelauf mit Exit 3. Rolle, frische Zwei-Faktor-Bestätigung bzw. „gefährliches“ Token (Schritte `user`/`sudo`) prüft erst das Panel beim echten Start; der Probelauf braucht nur readonly. `--dry-run` lässt sich nicht mit `--wait`/`--follow` kombinieren.
- `--wait` fragt den Run im Abstand `--poll-interval` ab und gibt am Ende das Ergebnis aus; `--follow` (bei `run` und `runs log`) gibt stattdessen jede Statusänderung eines Schritts als Logzeile aus (`ZEIT SERVER #N SCHRITT ART STATUS [FEHLER]`) und jede Änderung des Run-Status (`ZEIT run RUN-ID: STATUS`). Mit `-o json` ist jede Zeile ein JSON-Objekt (JSON Lines): ein Schritt als `PlaybookRunStep` (`{"server_id": …, "status": "PLAYBOOK_STEP_STATUS_…", …}`), eine Änderung des Run-Status als `GetPlaybookRunResponse` ohne Schritte und Plan (`{"run": {"id": …, "status": "PLAYBOOK_RUN_STATUS_…", "rollout_id": …}}`); unterscheiden lassen sich beide am Schlüssel `run`. Die letzte Zeile ist immer der Endstatus des Runs. `--wait` und `--follow` schließen sich aus. Nicht erfolgreiche Runs liefern Exit 3. `runs log --follow` auf einen noch nicht gestarteten Run wartet, bis er gestartet wird oder abläuft. Den Rollout selbst zeigt `zenitdeck rollouts status ROLLOUT-ID`.
- `runs log` ohne `--follow` zeigt nur bereits begonnene Schritte; ausstehende Schritte zeigt `runs status` als Zahl und `runs get` einzeln.
- `create`/`update` lesen die Definition aus `--file` (`-f`; `-` = Standardeingabe, höchstens 4 MiB). Dateien mit `.json` müssen JSON sein, `.yaml`/`.yml` YAML; sonst (und bei `-`) wird JSON versucht und dann YAML. YAML wird streng nach JSON umgewandelt (doppelte Schlüssel sind ein Fehler; YAML 1.1: `yes`/`no`/`on`/`off` werden zu `true`/`false`, solche Zeichenketten also in Anführungszeichen setzen; nur das erste Dokument zählt). Die CLI prüft vor dem Senden nur, dass die Definition ein Objekt mit gültigem `name` ist (Exit 2); die eigentliche Prüfung (Schema, Aktionen, Grenzen) macht das Panel. Format: [playbooks.md](playbooks.md#definition).
- `update` ersetzt die ganze Definition. Weicht `name` der Datei vom bisherigen Namen ab, bricht die CLI ohne `--allow-rename` ab. `delete` verlangt immer `--confirm-name` mit dem Playbook-Namen. Eingebaute Playbooks weist die CLI bei `update`/`delete` schon vor der Anfrage ab (Exit 2); `show NAME --definition` liefert eine Kopie als Ausgangspunkt für ein eigenes Playbook.

## Rechte und gefährliche Aktionen

- Ein Token hat höchstens die Rolle seines Benutzers. API-Tokens bekommen nie WebSocket-Tickets (Terminal, Pod-Exec, Container-Logs/-Exec, Gameserver-Konsole).
- Aktionen, die in der Weboberfläche eine frische 2FA verlangen (z. B. Neustart nach Updates, Agent-Downgrade per `servers agent-update --allow-downgrade`, Container/Stacks löschen, Gameserver löschen, Playbooks mit Schritten der Art `user`/`sudo`), gehen nur mit Tokens, die beim Anlegen in der Weboberfläche als „gefährlich“ markiert wurden. Bei `permission_denied` mit „fresh second factor“ zeigt die CLI einen entsprechenden Hinweis.
- Bei `unauthenticated` ist das Token falsch, abgelaufen oder widerrufen; `resource_exhausted` bedeutet, dass das Ratenlimit des Tokens oder der Quell-IP für fehlgeschlagene Anmeldungen erreicht ist (`api_tokens.rate_limit`, `api_tokens.failed_auth_rate_limit`); `unavailable` bedeutet, dass das Panel das Token gerade nicht prüfen kann (Datenbank nicht erreichbar) – später erneut versuchen.
- **Strenge Prüfung statischer kubeconfigs:** Im Standardmodus (ohne `--exec`) prüft `kubeconfig get` die vom Panel gelieferte kubeconfig streng und schreibt sie kanonisch neu (YAML), damit kein ungeprüfter Inhalt durchrutscht (`panel/cmd/zenitdeck/kube.go`). Abgelehnt werden insbesondere `exec` und `auth-provider` unter `users[].user`, lokale Dateipfad-Felder (`certificate-authority` unter `clusters[].cluster` sowie `client-certificate`, `client-key` und `tokenFile` unter `users[].user`), Multi-Dokument-YAML, doppelte Schlüssel (auch bei abweichender Groß-/Kleinschreibung), unbekannte Felder, nicht unterstützte `apiVersion`/`kind`, unsichere Tokens/Steuerzeichen und Dokumente über 1 MiB. Dieselbe Prüfung läuft in `kube-credential` beim Extrahieren des `zdk_`-Tokens; nur `kubeconfig get --exec` erzeugt lokal selbst einen `exec`-Eintrag auf `zenitdeck kube-credential`.

## Ausgabe und Terminal-Sicherheit

Texte aus dem Panel (Namen, Beschreibungen, Labels, Fehlermeldungen von Panel und Agents, Job-Meldungen) gelten als nicht vertrauenswürdig. In der Tabellen- und Textausgabe (auch bei `--wait`/`--follow`, `jobs watch` und in Fehlermeldungen auf stderr) entfernt die CLI daraus alle Steuerzeichen (C0 einschließlich ESC, DEL, C1 einschließlich des 8-Bit-CSI U+009B) sowie Unicode-Bidi-Steuerzeichen (U+202A–U+202E, U+2066–U+2069, U+200E/U+200F, U+061C); Zeilenumbrüche und Tabs in einem Feld werden zu einem Leerzeichen, ungültiges UTF-8 zu U+FFFD. Umlaute und andere Unicode-Zeichen bleiben erhalten. So können Escape-Sequenzen (Farben, Bildschirm löschen, Fenstertitel, OSC 52 in die Zwischenablage, Hyperlinks) weder ausgeführt werden noch Tabellenzeilen vortäuschen. `playbooks show --definition` schreibt solche Zeichen als JSON-Escape (`\u001b`), die Definition bleibt also gleichwertig. Die JSON-Ausgabe (`-o json`, auch die JSON-Zeilen von `--follow` und `jobs watch`) enthält die Daten unverändert; Steuer- und Bidi-Zeichen stehen dort nur als JSON-Escape (`\u001b`, `\u009b`, `\u202e`), nie roh. Nicht gefiltert werden Dateien bzw. Datenströme für andere Programme: `kubeconfig get --file -` und `kube-credential`.

## Exit-Codes

| Code | Bedeutung |
|------|-----------|
| 0 | Erfolg |
| 1 | Fehler (Panel-Antwort, Netzwerk, Konfiguration) |
| 2 | Aufruffehler (unbekannter Befehl, falsche Flags oder Argumente, fehlende Bestätigung, ungültige oder fehlende Definitionsdatei, eingebautes Playbook bei `update`/`delete`) |
| 3 | beobachteter Job bzw. Playbook-Run endete nicht erfolgreich (`--wait`, `--follow`, `jobs watch`, `servers agent-update --wait`) bzw. `playbooks run --dry-run` auf einen Run, der nicht mehr gestartet werden kann |
