# Gameserver

ZenitDeck installiert und betreibt Gameserver (Minecraft Java, Palworld, Valheim, Rust) als
gehärtete systemd-Dienste auf den verwalteten Servern.

## Bausteine

| Teil | Ort | Aufgabe |
| --- | --- | --- |
| Spielvorlagen | `proto/gamecatalog` (`templates/*.json`, eingebettet) | Einstellungen mit Typ/Grenzen, Ports, Installer (SteamCMD oder Minecraft), Startbefehl, Konfigurationsdateien, Konsole. Agent und Panel validieren mit demselben Code. Zusätzliche Vorlagen: `template_dir` (JSON, gleiche Validierung, unbekannte Felder werden abgelehnt). |
| Agent | `agent/internal/gameservers`, Handler `agent/internal/actions/gameservers` (Capability `gameservers`) | Nutzer `zd-gs-<instanz>` (nologin, ohne Home-Login), Verzeichnis `/srv/zenitdeck/gameservers/<instanz>`, Unit `zd-gs-<instanz>.service`, Installation, Update, Start/Stop, Konsole, Build-Abfrage. |
| Panel | `panel/internal/gameservers` (Registry, Jobs, Update-Prüfung), `panel/internal/gameserversapi` (Connect-API, Konsole-WebSocket) | Tabelle `gameserver_instances` (Migration 00019), Jobs `gameservers.install/update/uninstall/update_check`. |
| Frontend | `panel-frontend/src/app/features/gameservers` | Liste, Anlage-Assistent, Detailseite mit Aktionen, Update mit Auftragsfortschritt, Konsole, Einstellungen, Löschen mit Namensbestätigung. |

## Ablauf

1. `CreateInstance` prüft Name, Vorlage, Werte, Port-Kollisionen und das Instanzlimit pro Server
   (Advisory-Lock je Server), legt die Zeile an (`installing`) und reiht `gameservers.install` ein,
   alles in einer Transaktion mit dem Audit-Eintrag.
2. Geheime Werte (z. B. RCON-Passwort) liegen nur versiegelt im Job-Payload (AAD
   `gameservers.install:<job-id>`); in der Panel-Datenbank stehen nur ihre Schlüssel. Fehlende
   Geheimnisse erzeugt der Agent.
3. Der Agent installiert als Instanz-Nutzer: SteamCMD (`+force_install_dir`, `+app_update <appid>
   [-beta] [validate]`) bzw. Minecraft `server.jar` über das Mojang-Manifest mit SHA-1-Kette
   (Manifest → Versions-JSON → JAR, nur erlaubte HTTPS-Hosts). Konfigurationsdateien werden mit
   `os.Root` geschrieben (keine Symlink-Ausbrüche).
4. Die Unit läuft als Instanz-Nutzer mit `NoNewPrivileges`, `ProtectSystem=strict`,
   `ReadWritePaths` nur auf das Instanzverzeichnis, `ProtectHome`, `PrivateTmp`, `PrivateDevices`,
   den `Protect*`-Kernel-Optionen, `RestrictNamespaces`, `RestrictSUIDSGID`,
   `RestrictAddressFamilies` und leerem `CapabilityBoundingSet` (Golden-Dateien in
   `agent/internal/gameservers/testdata`). Der Startbefehl wird aus der Vorlage gerendert und
   systemd-gequotet, nie über eine Shell ausgeführt.
5. Die Update-Prüfung (Job, alle `update_check.interval`) fragt pro Instanz den Build ab: SteamCMD
   `app_info_print` (Build-ID des Branches) gegen `appmanifest_<appid>.acf`, Minecraft neueste
   Release-Version gegen die installierte.
6. Install, Update und Deinstallation werden nach einem Panel-Neustart nicht wiederholt (Ausgang
   auf dem Agent unbekannt). Endet ihr Job, ohne dass der Handler den Zustand gesetzt hat
   (Neustart, abgebrochener Job, gelöschter Job), setzt das Panel die Instanz beim nächsten Lesen
   oder Ändern auf `install_failed`, `update_failed` bzw. `uninstall_failed` mit dem Hinweis
   „outcome unknown“; sie bleibt so bedienbar bzw. löschbar.

## Konsole

- `SendConsoleCommand`: ein Befehl, eine Zeile druckbarer Zeichen, höchstens
  `console.max_command_bytes`, auditiert (Text gekürzt auf 200 Byte plus SHA-256).
- Live: `CreateConsoleTicket` (Einmal-Ticket `zdgt_…`, an Sitzung, IP und Nutzer gebunden,
  `console.ticket_ttl`) und WebSocket `/ws/gameservers/console`. Der Datenweg ist ein Agent-Stream
  mit Zweck `STREAM_PURPOSE_GAMESERVER_CONSOLE`, autorisiert durch eine signierte
  `GameserverAction.console`. Ausgabe: Journal der Unit. Eingabe: Textnachricht
  `{"type":"input","data":"<befehl>"}`, jede einzeln geprüft und als
  `gameserver.console.input` auditiert. Ende: `gameserver.console.end` mit Grund und Dauer.
- Konsolentypen der Vorlagen: `rcon` (Source RCON), `webrcon` (Rust), `stdin` (FIFO in
  `console_dir`, root-eigen, nicht im Instanzverzeichnis), `none` (Valheim: nur Log).

## Rollen und Audit

`ListTemplates`, `ListInstances`, `GetInstance` ab `readonly`; alle anderen Aufrufe ab `operator`,
Konsole zusätzlich ab `gameservers.console.min_role`. Jeder ändernde Aufruf wird mit Ergebnis
auditiert (`gameserver.create`, `.update_settings`, `.start`, `.stop`, `.restart`,
`.update_game`, `.check_updates`, `.delete`, `.console_command`, `.console_ticket.create`,
`.console.start/input/end`). Einstellungen erscheinen im Audit nur als Schlüssel.

`DeleteInstance` ist eine gefährliche Aktion (SECURITY.md 4.6): Neben `confirm_name` (Name der
Instanz) verlangt das Backend eine frische 2FA (`auth.fresh_mfa_window`). Ohne sie antwortet es
mit `PermissionDenied` „fresh second factor required“ und auditiert `gameserver.delete` mit
Ergebnis `denied`; API-Tokens brauchen dafür das Merkmal ‚gefährlich‘.

## Voraussetzungen auf dem Server

- SteamCMD (absoluter Pfad in `gameservers.steamcmd_path`) für Palworld, Valheim, Rust.
- Java-Laufzeit (`gameservers.java_path`) für Minecraft; der Agent installiert kein Java.
- Firewall-Regeln für die Spielports. Der RCON-Port von Minecraft lauscht auf allen Schnittstellen
  (Minecraft bietet keine Bind-Adresse für RCON) und sollte per Firewall gesperrt bleiben.
