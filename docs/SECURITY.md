# ZenitDeck – Sicherheitskonzept und Bedrohungsmodell

> Status: **Entwurf zur Freigabe**. Ergänzt [ARCHITECTURE.md](ARCHITECTURE.md).

ZenitDeck hat per Design weitreichende Rechte auf allen verwalteten Servern und Clustern. Das Panel ist damit das wertvollste Angriffsziel der Infrastruktur. Dieses Dokument beschreibt, was geschützt wird, gegen wen, mit welchen Maßnahmen, und was bei einer Kompromittierung einzelner Komponenten passiert.

---

## 1. Schützenswerte Güter

| Gut | Wo | Schutz |
|---|---|---|
| Interne CA (Schlüssel) | Postgres, verschlüsselt | Envelope-Verschlüsselung, KEK außerhalb der DB |
| Aktions-Signaturschlüssel (Ed25519) | Postgres, verschlüsselt | wie oben, rotierbar, `key_id` |
| Release-Signaturschlüssel | **nicht** im Panel (CI-Secret bzw. offline) | Trennung vom Panel |
| Agent-Privatschlüssel | `/var/lib/zenitdeck/agent.key` (0600, root) | verlässt den Server nie |
| Cluster-Agent-Privatschlüssel | Kubernetes-Secret in `zenitdeck-system` | nur der Cluster-Agent-SA darf es lesen |
| Join-Tokens, S3-Zugänge, Helm-Values mit Secrets, Kanal-Zugänge (Telegram-Bot-Token, Discord-Webhook, SMTP) | Postgres, `_enc`-Spalten | Envelope-Verschlüsselung; nur schreibbar. Ein gespeichertes SMTP-Passwort wird beim Ändern von Host, Port, Sicherheitsmodus oder Benutzername nicht übernommen, sondern muss neu eingegeben werden (es könnte sonst an einen fremden Server gesendet werden). |
| Benutzer-Passwörter | Postgres | argon2id |
| TOTP-Secrets | Postgres | verschlüsselt |
| Session-, API-, kubeconfig-, Enroll-Tokens | Postgres | nur SHA-256-Hash gespeichert |
| Terminal-Aufzeichnungen | Postgres (S3-Ablage: geplant) | gzip-komprimiert, Envelope-verschlüsselt, Zugriff nur Admin, auditiert |
| Audit-Log | Postgres | append-only, Hash-Kette |

## 2. Akteure und Annahmen

- **Berechtigte Benutzer**: wenige Admins/Operatoren. Fehlbedienung ist realistischer als Böswilligkeit; daher Bestätigungen, Pläne vor Ausführung, Audit.
- **Externe Angreifer** im Internet: erreichen Panel-`:443` und `:8443`, nicht aber die Agents (keine offenen Ports).
- **Angreifer mit Zugriff auf einen einzelnen verwalteten Server** (z. B. kompromittierter Gameserver-Prozess, der root erlangt).
- **Angreifer mit Zugriff auf einen Kubernetes-Cluster** (z. B. kompromittierter Pod mit weitreichenden Rechten).
- **Netzwerk-Angreifer** zwischen Agent und Panel (MITM).

Annahmen: Die Panel-VM und ihr Betriebssystem werden vom Admin-Team sicher betrieben; Postgres ist nicht öffentlich erreichbar; der Master-Key liegt nicht in derselben Datensicherung wie die Datenbank.

## 3. Vertrauensgrenzen

```
 Internet ──┬─► :443  (Browser, kubectl, install.sh, Enroll, Import)   Grenze A
            └─► :8443 (Agents, nur mit gültigem Client-Zertifikat)     Grenze B
 Panel ────────► Postgres                                              Grenze C
 Panel ═══════► Node-Agent (root auf Server)                           Grenze D
 Panel ═══════► Cluster-Agent ──► kube-apiserver                       Grenze E
```

---

## 4. Maßnahmen

### 4.1 Transport und Identität der Agents

- **mTLS** für alle Agent-Verbindungen; TLS 1.3, nur moderne Cipher-Suites.
- Agents pinnen die ZenitDeck-CA (Fingerprint aus dem Installationsbefehl), kein System-Truststore → MITM auch mit öffentlich gültigem Zertifikat nicht möglich.
- Client-Zertifikate: 90 Tage, automatische Erneuerung, Schlüssel bleibt auf dem Gerät (CSR-Verfahren).
- Erneuerung nur unter Bedingungen, damit ein gestohlenes Zertifikat nicht beliebig verlängert oder ein fremder Schlüssel untergeschoben werden kann: Die CSR muss denselben öffentlichen Schlüssel wie das verbundene Zertifikat tragen, das Zertifikat muss im Erneuerungsfenster liegen (`agent.renewal_fraction` der Laufzeit, abzüglich `agent.renewal_slack`), und seit der letzten Ausstellung für den Agent muss `agent.renewal_min_interval` (Standard 1 h, geprüft gegen `agent_certs`, also auch über Panel-Neustarts hinweg) vergangen sein. Jede Ausstellung wird zusammen mit dem Audit-Eintrag `agent.cert_renew` in einer Transaktion geschrieben.
- **Widerruf**: Das Panel ist einziger Prüfer und prüft bei jedem Verbindungsaufbau die Seriennummer gegen `agent_certs.revoked_at` → Widerruf wirkt sofort, bestehende Verbindungen werden getrennt. Keine CRL-/OCSP-Verteilung nötig.
- **Vorgänger-Zertifikate**: Nach einer Erneuerung verbindet sich der Agent sofort mit dem neuen Zertifikat. Nimmt das Panel eine Verbindung mit einem Zertifikat an, widerruft es alle älteren Zertifikate desselben Agents (Audit `agent.cert_retire`). Ein entwendetes älteres Zertifikat kann daher nach der ersten Verbindung mit dem Nachfolger nicht mehr verwendet werden, auch wenn es formal noch gültig wäre.
- **Ablauf während der Verbindung**: Die Liveness-Prüfung trennt Verbindungen, deren Client-Zertifikat abgelaufen ist (`zenitdeck_agent_disconnects_total{reason="cert_expired"}`); eine einmal aufgebaute Verbindung überdauert das Zertifikat nicht.
- Fehler der Datenbank bei der Identitätsprüfung führen zu `unavailable`, nicht zu `permission_denied`: Ein vorübergehender Ausfall bringt Agents nicht dazu, eine Neuregistrierung zu empfehlen, und nur abgelehnte Zertifikate werden als solche gemeldet.
- **Widerruf aller Zertifikate eines Agents** (`ServerService.RevokeAgentCertificates`, nur Admin, frische 2FA, Eingabe des Servernamens, vom Backend geprüft): Widerruf und Audit-Eintrag `agent.cert_revoke` (mit Anzahl `revoked`) in einer Transaktion, danach wird die Verbindung getrennt. Der Server bleibt mit Labels, Metriken und Historie erhalten; ein falscher Name wird als `denied` auditiert.
- **Neu-Enrollment in einen bestehenden Server** (z. B. nach Neuinstallation oder Widerruf): `CreateEnrollToken` mit `server_id` (nur Admin, frische 2FA, Audit `enroll_token.create_reenroll`) erzeugt ein Token, das an den Server gebunden ist. Die Registrierung damit behält ID, Namen und Labels, widerruft in derselben Transaktion alle bisherigen Zertifikate, stellt das neue Zertifikat für die bestehende ID aus, ersetzt das Inventar und schreibt `agent.reenroll`; eine bestehende Verbindung wird getrennt. Ist der Server inzwischen gelöscht, schlägt die Registrierung mit `failed_precondition` fehl, und das Token bleibt unverbraucht (die Transaktion wird zurückgerollt).
- **CA-Rotation**: neue CA wird parallel ausgerollt (beide im Trust-Bundle der Agents), Agents erhalten neue Zertifikate, alte CA wird entfernt.

### 4.2 Signierte Aktionen und Replay-Schutz

- Jede Aktion an einen Agent ist mit Ed25519 signiert und enthält `agent_id`, `issued_at`, `expires_at` (≤ 60 s, bei Terminal-Öffnung ebenso), `nonce`. Die Ed25519-Signaturen sind domänensepariert (`proto/security/sign.go`, `cluster-agent/internal/tunnelauth`): `ActionEnvelope` (`\x00zenitdeck.agent.v1.ActionEnvelope\x00`), `SigningKeySet` (`\x00zenitdeck.agent.v1.SigningKeySet\x00`) und `TunnelHeader` (`\x00zenitdeck.clusteragent.v1.TunnelHeader\x00`) tragen jeweils ein eindeutiges Präfix, sodass Signaturen nicht zwischen Kontexten oder mit rohen Nachrichten austauschbar sind.
- Agent prüft Signatur, Ziel, Zeitfenster, Nonce-Eindeutigkeit (persistenter Cache) und lokale Policy, bevor er handelt. Der Cache (`agent/internal/nonce`) nutzt ein append-only JSONL-Journal (Version 2, Modus `0600`, geöffnet mit `O_NOFOLLOW|O_NONBLOCK|O_CLOEXEC`, `fsync` je Eintrag) mit atomarer Kompaktierung (temp-Datei + `fsync` + `rename` ab `2 * max(aktive Einträge, 64)` Datensätzen), Crash-Tail-Recovery (eine unvollständige Schlusszeile ohne `\n` wird ignoriert und beim nächsten Schreiben kompakt neu geschrieben) sowie automatischer Migration alter v1-Dateien.
- Der Signaturschlüssel ist vom TLS-Schlüssel getrennt: Wer nur die TLS-Verbindung übernimmt (z. B. durch einen Fehler im TLS-Stack), kann trotzdem keine Aktionen ausführen.
- Schlüsselrotation über `key_id`; Agents erhalten neue Public-Keys über den bestehenden, signierten Kanal (signiert mit dem alten Schlüssel). Umsetzung: `Welcome` und `SigningKeysUpdate` tragen ein `SignedKeySet` (an die `agent_id` gebunden, mit `issued_at` gegen Rollback); der Agent übernimmt es nur, wenn es mit einem bereits vertrauten Schlüssel signiert ist (ARCHITECTURE.md 3.3).
- **Rotation des Aktions-Signaturschlüssels** in zwei Phasen (`zenitdeck-panel keys rotate`), damit kein verbundener Agent eine Aktion ablehnt:
  1. `keys rotate --stage` erzeugt den neuen Schlüssel und speichert ihn verschlüsselt neben dem aktiven. Das laufende Panel übernimmt ihn spätestens nach `agent.signing_keys_reload_interval` (Standard 1 min, sofort per `SIGHUP`) und sendet allen verbundenen Agents per `SigningKeysUpdate` einen Satz aus altem und neuem Schlüssel, **signiert mit dem alten**. Später verbindende Agents erhalten ihn mit `Welcome`. Aktionen werden weiter mit dem alten Schlüssel signiert.
  2. `keys rotate --activate` (frühestens zwei Reload-Intervalle nach `--stage`, Bestätigung durch Eingabe der neuen `key_id`, alternativ `--confirm KEY_ID`) macht den neuen Schlüssel aktiv und entfernt den alten. Agents erhalten einen Satz nur mit dem neuen Schlüssel, signiert mit dem neuen, den sie seit Phase 1 kennen.
  Beide Schritte stehen im Audit-Log (`signing_key.stage`, `signing_key.activate`). Ein Agent, der während der gesamten Phase 1 offline war, kennt den neuen Schlüssel nicht und lehnt danach alle Aktionen und Schlüsselsätze ab; er muss neu registriert werden (`zenitdeck-agent enroll --force`). Die Phase 1 sollte daher so lange dauern, bis alle Agents verbunden waren (`zenitdeck_agents_connected`). Bei Verdacht auf Kompromittierung des Schlüssels gilt dasselbe Verfahren, mit kurzer Phase 1.
- Die ersten Schlüssel aus der Registrierung sind mit dem Schlüssel der gepinnten CA signiert (`RegisterResponse.signed_signing_keys`), damit ein MITM mit öffentlich gültigem Zertifikat während der Registrierung keine eigenen Signaturschlüssel einschleusen kann.
- Die Panel-Zeit aus `Welcome` ist nicht signiert. Der Agent wendet den daraus berechneten Uhren-Offset für das Zeitfenster signierter Aktionen nur bis `clock.max_correction_seconds` an (Standard 10 min) und lehnt Nonces ab, deren Ablauf nicht nach dem spätesten bereits entfernten Cache-Eintrag liegt. Wer nur den TLS-Kanal kontrolliert, kann so keine alte Aktion durch eine verstellte Zeit erneut ausführen lassen.
- Dasselbe gilt für Tunnel-Header an den Cluster-Agent (Impersonation-Angaben sind signiert).

### 4.3 Begrenzung des Node-Agents

- Nur typisierte Aktionen mit strikter Parametervalidierung (Unit-Namen per Regex, Paketnamen, Pfade kanonisiert und gegen `allowed_roots` geprüft, keine Shell-Interpolation – Prozesse werden mit Argument-Arrays gestartet).
- Freie Befehle nur im **Terminal-Modus**: explizite, signierte Aktion; nur Rolle Admin (konfigurierbar Operator); Sitzung vollständig aufgezeichnet; lokal per Policy abschaltbar.
- **Lokale Policy** in `/etc/zenitdeck/agent.json`: Fähigkeiten (`services` = Units und Journal, `packages`, `system` = Sysctl und Zeitsynchronisation, `terminal` mit der Liste `terminal_users` erlaubter Login-Benutzer, Dateimanager, Firewall, Benutzer, Kubernetes) und erlaubte Pfade. Das Panel kann sie **nicht** ändern. Damit kann z. B. ein besonders sensibler Server ohne Terminal und Dateimanager betrieben werden, auch wenn das Panel kompromittiert ist. Später hinzugekommene Fähigkeiten (`services`, `system` sowie aus Phase 3 `containers`, `gameservers` und `backups`) sind nur in einer Konfiguration ohne `policy`-Abschnitt (Neuinstallation) standardmäßig an; fehlen sie in einem vorhandenen `policy`-Abschnitt, bleiben sie aus, bis der Administrator sie ausdrücklich setzt (der Agent protokolliert das beim Start). Ein Agent-Update erweitert eine bestehende Policy so nie.
- **Phase-3-Fähigkeiten**: `containers` (Docker/Podman über den lokalen Engine-Socket, Compose-Stacks), `gameservers` (eigener Systembenutzer `zd-gs-<instanz>` und gehärtete Unit je Instanz), `backups` (Dateien und Datenbank-Dumps nach S3, restic oder eingebaute Verschlüsselung) und `clustertools` (Proxmox VE, Ceph, keepalived, Patroni, Redis Sentinel). `clustertools` ist auch bei Neuinstallationen standardmäßig **aus** und muss auf den betroffenen Knoten ausdrücklich eingeschaltet werden. Eine Aktion, deren Fähigkeit die Policy nicht kennt oder nicht erlaubt, lehnt der Agent ab (fail closed); dasselbe gilt für Daten-Streams (`CONTAINER_LOGS`, `CONTAINER_EXEC`, `GAMESERVER_CONSOLE`), deren Autorisierung über dieselbe Prüfung läuft.
- **Container und Compose**: Container mit dem Label aus `containers.protected` bzw. passenden Namen (Standard: der Agent selbst) können nicht verändert werden. Compose-Dokumente prüft der Agent vor `compose up` streng gegen `containers.compose_policy` (`agent/internal/containers/policy.go`): Das Dokument muss valides UTF-8-JSON ohne NUL und ohne Tabulatoren sein (keine YAML-Parser-Differenziale, doppelte Schlüssel werden abgelehnt); eine Allowlist (`allowedServiceKeys`) lehnt unbekannte und gefährliche Compose-Felder wie `provider`, `use_api_socket`, `models` oder `credential_spec` ab. Geprüfte Felder dürfen keine Compose-Interpolation (`$VAR`) enthalten; `driver` und `driver_opts` von Volumes werden streng typgeprüft (`string` bzw. Skalare). Privilegierte Container, Host-Namespaces, `cap_add`, Geräte, den Docker-/Podman-Socket, Bind-Mounts außerhalb von `allowed_bind_roots`, `build`/`env_file`/`extends` sowie `host`-Netzwerke (auch über `external` oder Aliasnamen) lehnt er standardmäßig ab. Namespaces und Volumes fremder Container (`volumes_from`, `pid`/`ipc`/`uts`/`cgroup`/`network_mode` mit `container:`) gelten wie Host-Zugriff: `volumes_from: container:…` nur mit `allow_privileged`, `container:`-Namespaces nur mit `allow_host_namespaces` bzw. `allow_host_network`; `service:`-Verweise müssen auf einen Dienst desselben Projekts zeigen. `driver_opts.device` lokaler Volumes muss bei Bind-Mounts (`o=bind`, `type: none`) und Block-Dateisystemen ein absoluter, erlaubter Host-Pfad sein (ein relativer Pfad würde relativ zum Arbeitsverzeichnis von dockerd, also `/`, aufgelöst). Direkt vor `compose up` prüft der Agent alle Host-Pfade ein zweites Mal mit aufgelösten Symlinks (`filepath.EvalSymlinks`, bei nicht existierenden Pfaden über den tiefsten existierenden Vorfahren): Bind-Quellen (relative gegen das Projektverzeichnis), `env_file`/`label_file`, `secrets`/`configs`-Dateien und der Build-Kontext müssen auch aufgelöst im Projektverzeichnis bzw. unter `allowed_bind_roots` liegen und dürfen weder `denied_host_paths`, den Engine-Socket noch das Elternverzeichnis des Projekts berühren; hängende Symlinks werden abgelehnt. Ein Container, der im Projektverzeichnis oder unter einer erlaubten Wurzel einen Symlink anlegt (`./evil -> /etc`), kann so einen späteren Bind-Mount nicht auf einen geschützten Host-Pfad umlenken. Das Panel wandelt das YAML des Benutzers vor dem Signieren in JSON um, damit Agent-Prüfung und Compose exakt dieselben Bytes sehen; dieselbe Analyse läuft vorher im Panel (Plan-Anzeige). `.env`-Werte von Stacks liegen nur envelope-verschlüsselt in der Datenbank (4.7) und erscheinen weder im Audit noch in Job-Daten. Container-Ereignisse (`die`, `restart`, `oom`, konfigurierbar in `containers.events`) meldet der Agent gedrosselt (`max_per_minute`) als Agent-Ereignisse; daraus erkennt das Panel Neustart-Schleifen (`alerts.container_restart_loop`; `die` und `restart` eines Neustarts innerhalb von `pair_window` zählen einmal).
- **Backups und SQL-Restore**: Backup-Quellen und Wiederherstellungsziele prüft der Agent (mit aufgelösten Symlinks) gegen `allowed_roots`/`restore_roots` sowie eine feste Standard-Ausschlussliste (`DefaultDeniedPaths` in `agent/internal/backups/config.go`: `/var/lib/zenitdeck`, `/etc/shadow`, `/etc/shadow-`, `/etc/gshadow`, `/etc/gshadow-`, `/etc/ssh/ssh_host_*_key`), die auch beim Durchlaufen übergeordneter Verzeichnisse greift (in `tar`, `restic` und Zielprüfungen). Extraktionen erfolgen über `os.Root`. SQL-Restores laufen durch einen Streaming-Lexer (`safeSQLRestoreReader` in `agent/internal/backups/dbdump.go`), der Client-Meta-Befehle außerhalb von SQL-Strings, Kommentaren und `COPY`-Datenblöcken ablehnt (u. a. `psql`-Meta-Befehle, Abschalten oder Ändern von `standard_conforming_strings` inkl. `set_config`, ungültige `COPY`-Abschlüsse sowie MySQL-/MariaDB-Clientbefehle wie `\!`). MariaDB-Restores übergeben `--sandbox`; TCP-Restores für MySQL/MariaDB starten mit `--no-defaults`, ohne Optionsdatei (`MYSQL_PWD` in der Umgebung) und unprivilegiert (`nobody`).
- Der Agent läuft als root (nötig für Pakete, Firewall, Benutzer), wird aber per systemd gehärtet, soweit es die Funktionen zulassen. Maßgeblich ist `deploy/systemd/zenitdeck-agent.service`; die Unit, die `install.sh` schreibt, muss damit übereinstimmen (Test `TestAgentUnitInSync` in `panel/internal/web`).
  - **Gesetzt**: `ProtectKernelModules=yes`, `ProtectClock=yes`, `LockPersonality=yes`, `RestrictRealtime=yes`, `SystemCallArchitectures=native`, `Restart=always`.
  - **Bewusst nicht gesetzt**:
    - `NoNewPrivileges`: Paket-Upgrades, Terminal-Sitzungen und das Selbst-Update starten privilegierte Hilfsprozesse (sudo, su, Paketmanager-Hooks).
    - `ProtectSystem`/`ProtectHome`: Der Agent schreibt in `/etc` (Firewall, Benutzer, Sysctl, Dateimanager innerhalb von `allowed_roots`) und `/home` (`authorized_keys`).
    - `ProtectKernelTunables`: wegen der Sysctl-Aktion.
    - `RestrictNamespaces`/`MemoryDenyWriteExecute`: Sie würden an k3s-/RKE2-Installer und Container-Runtimes vererbt, die über den Agent gestartet werden.
  - Die Begrenzung erfolgt stattdessen über typisierte, signierte Aktionen und die lokale Policy.
- **Units**: `services.systemd.protected_units` (Standard: die Agent-Unit) können über das Panel nicht gestoppt, neu gestartet oder deaktiviert werden. Der Agent prüft dabei nicht nur den angeforderten Namen, sondern alle Namen der Unit, die systemd auflöst (`Id` und `Names`, also auch Aliase und Symlinks wie `sshd.service` → `ssh.service`). Lassen sich die Namen nicht ermitteln, wird die Aktion abgelehnt (fail closed; im Panel FailedPrecondition). `ListUnits`/`GetUnit` melden geschützte Units mit `protected = true`, damit die Oberfläche die Schaltflächen sperren kann.
- **Sysctl**: Schlüssel, über die der Kernel Programme ausführt oder Interpreter registriert (z. B. `kernel.modprobe`, `kernel.core_pattern`, `kernel.poweroff_cmd`), stehen in `sysctl.deny` und werden weder gelesen noch geschrieben; eine Sysctl-Änderung kann so nicht zur Codeausführung als root werden. Zugriffe (`agent/internal/sysctl`) sind per Mutex serialisiert, öffnen Parameterdateien mit `O_NOFOLLOW|O_NONBLOCK` (kein Folgen von Symlinks, kein Blockieren auf Spezialdateien), validieren `sysctl.drop_in_path` gegen Traversal, Symlinks, Backslashes und Steuerzeichen und führen Rollbacks nach Teilfehlern unter `context.WithoutCancel` mit begrenztem Timeout (30 s) aus.
- **Zeitsynchronisation** (`agent/internal/timesync`): Mutationen sind per Mutex serialisiert; Befehlsausgaben sind über `limitedBuffer` begrenzt (Stdout 256 KiB, Stderr 64 KiB). Nach Konfigurationsfehlern läuft der Rollback-Neustart unter `context.WithoutCancel` mit begrenztem Timeout (`max(command_timeout, 30 s)`).
- **Cluster-Tools** (`agent/internal/clustertools`): Schreibende Operationen werden je Tool über eigene Locks serialisiert (`pveMu`, `cephMu`, `keepalivedMu`, `patroniMu`, `sentinelMu`, jeweils unter Beachtung von `ctx`). `keepalived`-Rollbacks laufen unter `context.WithoutCancel` mit begrenztem Timeout (höchstens 30 s). Befehlsausgaben sind auf `clustertools.max_output_bytes` (hart gedeckelt bei 4 MiB, `limitedBuffer`) begrenzt. Bekannte Geheimnisse sowie gängige Muster (`Authorization`, `auth_pass`, Schlüssel/Wert- und JSON-Secret-Felder) werden in Erfolgsausgaben, Fehlermeldungen und Logs durch `Redact`/`RedactText` geschwärzt.
- **Paketmanager** (`agent/internal/pkgmgr`): Der Validator für abschließende Modifikatoren (`hasTrailingModifier`) weist einzelne abschließende `-`/`+`-Steuerzeichen (und Folgen wie `pkg-++`/`pkg+++`) ab, lässt aber literale C++-Paketnamen wie `g++`, `gcc-c++`, `clang++` und `libstdc++6` zu. Paketlisten werden hinter dem Options-Trenner `--` übergeben (`apt-get install --only-upgrade --`, `apt-get install --`, `apt-get remove --`, `pacman -Rs --noconfirm --noprogressbar --`); verwaiste Arch-Pakete werden mit `pacman -Rs` (statt `-Rns`) entfernt. `SystemdRunRunner` überspringt neben Proxy-Zugangsdaten auch bloße Umgebungseinträge ohne `=`.
- **Terminal**: Das Panel stellt per `TerminalService.CreateTerminalTicket` (Rolle `terminal.min_role`, Standard Admin, plus frische 2FA) ein einmaliges Ticket aus (Standard 30 s gültig), gebunden an Benutzer, Sitzung, Server und Login-Benutzer. Der WebSocket `/ws/terminal` verlangt zusätzlich das Sitzungs-Cookie und `Origin` = `public_url`. Der Agent startet die Login-Shell nur für Benutzer aus `policy.terminal_users`; Leerlauf- und Maximaldauer begrenzen die Sitzung auf beiden Seiten. Wie bei API-Streams prüft das Panel die Sitzung hinter einem offenen Terminal alle `auth.stream_recheck_interval` erneut (Eingaben im Terminal zählen als Aktivität, reine Ausgabe nicht); nach Logout, Sperre, Ablauf, Verlust der 2FA oder Rollenentzug unter `terminal.min_role` endet die Shell sofort (Grund `session_ended`, Close-Code 4008). Die Terminal-Grenzen müssen innerhalb der Grenzen des Daten-Stream-Brokers liegen (`terminal.max_duration` ≤ `streams.max_duration`, `terminal.idle_timeout` ≤ `streams.idle_timeout`), sonst lehnt das Panel die Konfiguration ab. Aufzeichnungen (asciicast v2) sind nur für Admins abrufbar.
  Aufzeichnungsgrenze: Ab `terminal.max_recording_bytes` (Standard 64 MiB) wird die Ausgabe nicht mehr aufgezeichnet. Mit `terminal.on_recording_limit` = `input_only` (Standard) zeichnet das Panel Eingaben und Größenänderungen weiter auf (zusätzlich höchstens `terminal.max_recording_input_bytes`, Standard 4 MiB) und meldet dem Browser „recording truncated“; ist auch diese Reserve verbraucht, endet die Sitzung (Grund `recording_limit`, Close-Code 4009). Mit `end_session` endet die Sitzung sofort an der Grenze. Damit gibt es keine Terminal-Eingabe ohne Aufzeichnung.
  Aufbewahrung: Beendete Sitzungen werden samt Aufzeichnung nach `terminal.recording_retention` (Standard 365 Tage, `0` = unbegrenzt, sonst mindestens 24 h) gelöscht; die Bereinigung läuft alle `terminal.cleanup_interval` (Standard 1 h) in Portionen von `terminal.cleanup_batch_size` und schreibt einen Audit-Eintrag `terminal.recordings.cleanup` mit der Anzahl, wenn etwas gelöscht wurde. Offene Sitzungen werden nie gelöscht; das Audit-Log selbst ist nicht betroffen.
- **Firewall-Schutz vor Selbstaussperrung**: Änderungen werden mit `rollback_after` (Standard 60 s) angewendet; ohne Bestätigung über eine *neue* Verbindung zum Panel rollt der Agent automatisch zurück. Regeln, die Agent-Ausgang zum Panel, SSH oder (bei Nodes) Kubernetes-Ports blockieren würden, erzeugen eine Warnung bzw. Blockade im Plan.
  Umsetzung: `FirewallService.PlanFirewall` (Read-only) liefert die Warnungen (u. a. `ssh_blocked`, Panel-Endpunkt aus `firewall.panel_port`/`panel_addresses`, Kubernetes-Ports bei Nodes nach `firewall.kubernetes_node_labels` oder Cluster-Mitgliedschaft). `ApplyFirewall` verlangt Rolle Operator, bei Warnungen zusätzlich `force`, Eingabe des Servernamens und frische 2FA. Die Bestätigung nimmt der Agent nur über eine Verbindung mit höherer Verbindungsgeneration an; meldet er einen Rollback (Ereignis `firewall_rolled_back`), übernimmt das Panel das in den Apply-Status. Lokal kann der Administrator mit `zenitdeck-agent firewall-rollback` jederzeit auf die letzte bestätigte Regelmenge zurück.
- **Benutzer und SSH-Schlüssel**: Benutzer anlegen, ändern, löschen und sudo setzen erfordert Rolle Admin plus frische 2FA, auch als Playbook-Schritt (`user`, `sudo`): `RunPlaybook` prüft die Schrittarten des gespeicherten Plans und verlangt dann Admin plus frische 2FA statt Operator; Schlüssel aus der Bibliothek zuweisen und `authorized_keys` setzen Rolle Operator. Die Bibliothek nimmt nur öffentliche Schlüssel an (private Schlüssel werden abgelehnt, nicht gespeichert). Auf dem Server gilt zusätzlich die lokale Agent-Konfiguration: `accounts.protected_users` und `accounts.protected_groups` (root und jedes Konto mit UID 0 sind immer geschützt) können über ZenitDeck weder geändert noch gelöscht werden und erhalten weder Schlüssel noch sudo. sudo-Rechte schreibt der Agent als eigene Datei in `/etc/sudoers.d` (Modus 0440, vor dem Aktivieren mit `visudo -c` geprüft). In `authorized_keys` verwaltet er nur einen markierten ZenitDeck-Block; Einträge außerhalb bleiben unverändert.
- **Kubernetes**: Provisionierung (`ProvisioningService`) – Cluster anlegen, Nodes hinzufügen oder entfernen und etcd-Restore nur Admin, Upgrade und Snapshot Operator, jeweils mit Bestätigung des Plans; Entfernen und Upgrade drainen die Nodes vorher über den Cluster-Agent. Import und kubeconfig-Tokens (`KubernetesService`) mit frischer 2FA; der kubeconfig-Proxy unter `/k8s/clusters/` nimmt nur `zdk_`-Tokens an (Hash gespeichert) und leitet per Impersonation als `zenitdeck:user:<name>` mit Gruppe `zenitdeck:role:<rolle>` weiter. Pod-Exec (`/ws/k8s-exec`) folgt dem Terminal-Muster (einmaliges Ticket, `kubernetes_resources.exec.min_role`, frische 2FA); Secret-Klartext erfordert Rolle Operator und (Standard `reveal_fresh_mfa`) frische 2FA; Namespaces löschen frische 2FA und Eingabe des Namens. Helm-Values liegen nur für die Dauer ihres Jobs envelope-verschlüsselt in `helm_operation_values` und werden danach gelöscht; Repository-Zugangsdaten sind envelope-verschlüsselt. Helm-Abrufe (`panel/internal/k8s/helm/fetch.go`) schützen gegen SSRF und DNS-Rebinding (`isBlockedIP` + `newSafeDialContext` blockieren Loopback, Link-Local, RFC1918, ULA, Unspecified, Multicast, CGNAT, reserviertes IPv4, NAT64 sowie eingebettete IPv4-Formen und verbinden direkt gegen die geprüfte IP; max. 5 Weiterleitungen; Zugangsdaten nur an den Ursprung des Repositorys). Helm-Diffs (`panel/internal/k8s/helm/diff.go`) schwärzen `Secret`-Felder (`data`/`stringData`, auch verschachtelt in `List`/`SecretList`/`items`), sensitive Annotationen inkl. `last-applied-configuration` sowie nicht parsbare Manifest-Dokumente rekursiv mit dem konstanten Platzhalter `[REDACTED]` (kein Rückschluss auf Wert, Länge oder Hash).

### 4.4 Cluster-Agent: minimale Rechte

Der Cluster-Agent hält nur seinen eigenen ServiceAccount-Token und hat keine Geschäftslogik. Benutzeraktionen laufen impersoniert, Kubernetes setzt die RBAC des jeweiligen Benutzers durch und protokolliert ihn im Kubernetes-Audit-Log.

**Modus `readonly`:**

| Ressource | Verben | Zweck |
|---|---|---|
| `*` (alle API-Gruppen außer `secrets`) | `get`, `list`, `watch` | Explorer, Informer, Health |
| `groups` | `impersonate`, `resourceNames` = exakte ZenitDeck-Gruppen (`zenitdeck:role:*`) | RBAC des Benutzers durchsetzen |
| `users` | `impersonate` (derzeit **ohne** `resourceNames`, da RBAC keine Platzhalter kennt; der Agent nimmt nur `zenitdeck:user:*` aus einem signierten Header an – siehe Warnung unten und `cluster-agent.md` 4) | RBAC des Benutzers durchsetzen |
| `secrets` in `zenitdeck-system`, `resourceNames: [zenitdeck-cluster-agent]` | `get`, `update` (kein `patch`, `list`, `watch`) | eigenes Zertifikat speichern |

Bewusst nicht gewährt: `create` auf `selfsubjectaccessreviews` (die Berechtigungsprüfungen vor Live-Ansichten laufen impersoniert als Benutzer und werden mit dessen Identität autorisiert) sowie Impersonation von `serviceaccounts`, `uids` und `userextras`. Die Rollen erzeugt `panel/internal/k8s/importer`; Tests prüfen, dass der Lese-Rolle nie `secrets` oder andere Verben als `get`/`list`/`watch` zufallen und die Secret-Rolle genau `get`/`update` auf das eigene Secret hat. **Einschränkung im Modus `readonly`:** Weil `users` `impersonate` aktuell ohne `resourceNames` gewährt wird, kann ein **kompromittierter Cluster-Agent-Pod** mit Zugriff auf das ServiceAccount-Token den Agent umgehen und direkt gegen den kube-apiserver jeden beliebigen Benutzer (einschließlich an `cluster-admin` gebundener Benutzer) impersonieren (Abschnitt 5.3). Für strikte Isolierung gegen Pod-Kompromittierung muss `resourceNames` auf die exakten `zenitdeck:user:<name>`-Einträge begrenzt werden (`cluster-agent.md` 4).

In diesem Modus erhalten auch Admin-Benutzer nur `view`-Bindings; Schreibaktionen sind im UI deaktiviert.

**Modus `full`:**

- Wie `readonly`, plus eine ClusterRole `zenitdeck-rbac-manager`, die `bind`/`escalate` auf ClusterRoles und Verwaltung von (Cluster)RoleBindings mit Label `zenitdeck.io/managed=true` erlaubt, damit die RBAC-Abbildung (ARCHITECTURE 5.4) eingerichtet werden kann. Sie ist nicht an den SA gebunden, sondern an die Gruppe `zenitdeck:rbac-manager`, die der Agent nur auf einen signierten Tunnel-Header hin zusätzlich zum handelnden Benutzer impersoniert; diese Schreibvorgänge erscheinen im Kubernetes-Audit-Log als dieser Benutzer.
- **Ehrliche Einordnung**: Wer RoleBindings auf `cluster-admin` anlegen darf, ist effektiv cluster-admin-äquivalent. Der `full`-Modus ist also so mächtig wie Rancher's `cattle-cluster-agent`. Abgemildert wird das dadurch, dass der SA selbst nur liest und Bindings verwaltet; alle anderen Schreibvorgänge (Apply, Delete, Helm, Exec) laufen impersoniert und unterliegen damit der RBAC des Benutzers.
- Netzwerk: NetworkPolicy erlaubt nur Egress zum Panel und zum API-Server; Pod läuft non-root, read-only Root-FS, ohne Capabilities, `seccompProfile: RuntimeDefault`.

**Reverse-Proxy im Agent und Panel** (beide Enden: `cluster-agent/internal/kubeproxy` und `panel/internal/k8s/kubeproxy`, Details in cluster-agent.md 2):

- Hintergrund-Tunnel (`read_only_background`, ohne Impersonation, also mit den Rechten des SA) sind nur lesend und dürfen **keine core/v1-Secrets** lesen (einzeln, Liste, Watch, auch `/api/v1/watch/…`): Antwort 403 und Warnung im Log. Der SA darf sein eigenes Secret mit Privatschlüssel und Zertifikat lesen; es darf den Cluster nie über einen Tunnel verlassen.
- Beide Proxys löschen eingehende Identitäts- und Forwarding-Header case-insensitiv einschließlich **nicht-kanonischer** Map-Schlüssel direkt per `delete(h, k)` (`authorization`, `proxy-authorization`, `impersonate-*`, `x-remote-*`, `x-forwarded-*`, `forwarded`; im Panel-Proxy zusätzlich `cookie`). Ebenso strippen beide RFC-7230-Abschnitt-6.1-Hop-by-Hop-Header einschließlich aller über `Connection` nominierten Header (`stripHopByHopHeaders`; kanonisches `Upgrade`/`Connection: Upgrade` bleibt nur bei erlaubten Upgrades erhalten, `TE: trailers` nur sofern nicht nominiert).
- `101 Switching Protocols`-Antworten werden auf beiden Seiten strikt geprüft (`modifyResponse` / `checkUpgradeResponse`): nur bei autorisierten Upgrades, mit `Connection: upgrade`-Token und nicht-leerem, druckbarem ASCII-`Upgrade`-Header, der zum Request passt.
- Lesezugriffe werden nur mit kanonischem Pfad als solche erkannt: keine kodierten Zeichen, keine leeren, `.`- oder `..`-Segmente, keine Backslashes. Andere Pfade gelten als Schreibzugriff bzw. als Secret-Zugriff (fail closed), damit der API-Server keinen anderen Pfad auflösen kann als den geprüften.
- Request-Bodies sind begrenzt (16 MiB im Cluster-Agent; `kubernetes.proxy_max_request_bytes` im Panel-Proxy), Antwort 413 `RequestEntityTooLarge`; Upgrade-Streams (exec, attach, port-forward) sind davon nicht betroffen. Im Panel-Proxy fängt `maxBytesTracker` `*http.MaxBytesError` auch dann zuverlässig als 413 ab, wenn `http.Request.Write` den Fehler ohne `Unwrap` kapselt.
- Beide Enden entfernen `*url.Error`-Hüllen vor dem Logging (`unwrapURLError`) und protokollieren nur Methode und Pfad, nie die Query; Befehlszeilen und Argumente von Pod-Exec (die Geheimnisse enthalten können) landen damit weder bei Ablehnungen noch bei Fehlern zum API-Server im Log.

Die konkreten Manifeste erzeugt das Panel (`panel/internal/k8s/importer`, Golden-Files in `testdata/`); sie sind beim Import vor dem Anwenden einsehbar.

### 4.5 Authentifizierung und Autorisierung im Panel

- Passwörter mit argon2id (Parameter konfigurierbar), Mindestlänge 12, Prüfung gegen eine lokale Liste häufiger Passwörter.
- **2FA Pflicht** für alle lokalen Konten: **TOTP** (umgesetzt). **Geplant / noch nicht umgesetzt:** WebAuthn (Passkeys/Security-Keys) und optionales OIDC (Gruppen-Claim → Rolle; bei OIDC kann 2FA beim IdP liegen, konfigurierbar „zusätzlich lokal erzwingen“).
- Sessions serverseitig, Cookie `__Host-zd_session`, `HttpOnly`, `Secure`, `SameSite=Strict`; Idle-Timeout 30 min, absolute Laufzeit 12 h. Sensible Aktionen (gefährliche Aktionen, Terminal, Secret-Klartext, Benutzerverwaltung) erfordern eine **frische 2FA** (≤ 10 min).
- CSRF: `SameSite=Strict` + Prüfung von `Origin` + Connect-Protokoll-Header; WebSocket-Upgrades nur mit einmaligem Ticket.
- Rollen: Admin / Operator / Read-only, global und optional pro Kubernetes-Cluster bzw. logischem Cluster überschreibbar (die spezifischere Zuordnung gewinnt, kann aber die globale Rolle nur einschränken oder – explizit – erweitern). Prüfung zentral in einer Middleware je RPC, deklarativ in einer Berechtigungstabelle, mit Tests für jede RPC.
- API- und kubeconfig-Tokens: zufällig (≥ 256 bit), nur Hash gespeichert, Ablaufdatum Pflicht, widerrufbar, bei Benutzersperre sofort ungültig.
- **API-Tokens** (`zdp_…`, für die CLI `zenitdeck` und Automatisierung, `Authorization: Bearer`): Die wirksame Rolle ist das Minimum aus Token-Rolle und aktueller Rolle des Benutzers; Herabstufen des Benutzers stuft seine Tokens mit herab. Jede Verwendung wird im Audit mit `via_api_token` (Token-ID) und im Request-Log mit dem Attribut `api_token` (Token-ID) protokolliert, jedes Token hat ein eigenes Ratenlimit (`api_tokens.rate_limit`), und ein Request mit `Authorization`-Header wird nie zusätzlich über ein Session-Cookie authentifiziert (kein Rückfall auf die Sitzung). Einmalige Tickets für WebSockets (Terminal, Pod-Exec, Container-Logs/-Exec, Gameserver-Konsole) können mit API-Tokens nicht ausgestellt werden.
  **Entscheidung frische 2FA:** API-Tokens erfüllen keine frische 2FA. Ausnahme: Tokens mit dem Merkmal ‚gefährlich‘, die nur in einer Browser-Sitzung mit frischer 2FA erstellt werden können und höchstens `api_tokens.dangerous_max_ttl` (Standard 24 h) gültig sind. Ein Token kann kein gefährliches Token erzeugen.

### 4.6 Gefährliche Aktionen

Erfordern zweite Bestätigung mit **Eingabe des Namens** des Zielobjekts plus frische 2FA:

- Node aus Kubernetes-Cluster entfernen, Server aus ZenitDeck entfernen
- Kubernetes-Cluster zerstören (doppelte Bestätigung: Name + Wiederholung), abkoppeln
- Namespace löschen
- etcd-Restore
- Ceph-OSD löschen (Phase 3; vorher `out` und `safe-to-destroy`), Proxmox-Knoten aus dem Cluster entfernen und andere destruktive Cluster-Plugin-Pläne (`ClusterPluginService.ExecutePlan`: nur Admin, `confirm_name` = Clustername; das Proxmox-Root-Passwort eines Joins bleibt nur im Speicher des Panels und wird weder gespeichert noch protokolliert oder auditiert)
- Container entfernen, Compose-Stack löschen, Compose-Stack mit Volumes stoppen (`StopStack` mit `remove_volumes`, löscht die Volume-Daten), Gameserver-Instanz löschen, Backup wiederherstellen (überschreibt Daten auf dem Ziel)
- Backup-Job löschen (vernichtet den versiegelten Job-Schlüssel, alle Snapshots im Bucket werden unlesbar; nur Admin)
- Firewall-Regeln, die als potenziell aussperrend erkannt wurden
- CA- oder Signaturschlüssel-Rotation, Widerruf aller Agent-Zertifikate

Das Backend prüft die Bestätigung (Name im Request) und die frische 2FA (`Principal.FreshMFA` mit `auth.fresh_mfa_window`), nicht nur das Frontend. Fehlt die frische 2FA, antwortet das Panel mit `PermissionDenied` „fresh second factor required“ (die Web-Oberfläche startet daraufhin die erneute TOTP-Prüfung und wiederholt den Aufruf) und auditiert den Versuch mit Ergebnis `denied`. API-Tokens ohne das Merkmal ‚gefährlich‘ erfüllen diese Bedingung nie (4.5).

### 4.7 Verschlüsselung gespeicherter Geheimnisse

- **Envelope-Verschlüsselung**: Jeder Datensatz wird mit einem Data-Encryption-Key (AES-256-GCM, Zufalls-Nonce, Datensatz-ID als Associated Data) verschlüsselt. DEKs werden mit dem Key-Encryption-Key (KEK) verpackt.
- KEK-Quellen (Provider-Interface): Datei-Referenz (`secrets.master_key_file`, Standard) bzw. Env-Variable `ZENITDECK_MASTER_KEY` (**umgesetzt**). **Geplant / noch nicht umgesetzt:** HashiCorp Vault Transit sowie AWS-/GCP-KMS.
- Rotation: neuer KEK → DEKs neu verpacken (Daten nicht neu verschlüsseln); DEK-Rotation über Hintergrund-Job.
- Ohne KEK startet das Panel nicht (fail closed).

### 4.8 Missbrauchsschutz und Härtung des Panels

- Rate-Limits (Token-Bucket, in-memory, pro IP und pro Benutzer): Login, 2FA, Enrollment, Import-YAML, kubeconfig-Proxy-Authentifizierung, fehlgeschlagene API-Token-Authentifizierungen (`api_tokens.failed_auth_rate_limit`, Standard 20 sofort, dann eine je 6 s, pro IP bzw. /64; nur Fehlschläge verbrauchen das Budget, ist es erschöpft, lehnt das Panel Token-Anfragen dieser Adresse mit `resource_exhausted` ab, bevor die Datenbank abgefragt wird). Ein Datenbankfehler bei der Token-Prüfung gilt nicht als ungültiges Token: Das Panel antwortet mit `unavailable`, protokolliert den Fehler (ohne Token) und zählt ihn in `zenitdeck_api_token_authentications_total{result="unavailable"}`. IPv6-Clients werden pro /64 gezählt (ein Anschluss bekommt meist ein ganzes /64, sonst ließe sich das Limit durch Adresswechsel umgehen), IPv4 und IPv4-gemappte Adressen pro Adresse. Jeder Limiter verfolgt höchstens `*.rate_limit.max_keys` Schlüssel (Standard 100 000) und verdrängt bei Bedarf den am längsten nicht gesehenen (LRU); ein Angreifer mit vielen Adressen kann den Speicher daher nicht füllen.
- `http.trusted_proxies` wird beim Start geprüft: Jeder Eintrag muss eine IP-Adresse oder ein CIDR-Bereich sein (`10.0.0.300`, `foo` oder `10.0.0.0/33` sind Konfigurationsfehler, statt stillschweigend ignoriert zu werden).
- Konto-Sperre nach 5 Fehlversuchen (exponentiell wachsend), Benachrichtigung der Admins über die Alarm-Kanäle: Beim Übergang „nicht gesperrt → gesperrt“ (genau einmal je Sperre, auch bei parallelen Fehlversuchen; erneute Fehlversuche während der Sperre lösen nichts aus) sendet das Panel eine Nachricht an die Kanäle aus `alerts.security_notifications.channels` (Benutzername, IP des letzten Versuchs, Faktor Passwort/zweiter Faktor, Sperrende). Vorlage `alerts.templates.security_title`/`security_body` (deutscher Standard). Die Zustellung läuft über die Warteschlange des Alarm-Notifiers (Ratenbegrenzung, Wiederholungen, `zenitdeck_alert_notifications_total`) und blockiert den Login nicht; sie setzt `alerts.enabled` voraus, sonst warnt das Panel beim Start.
- Sicherheitsheader: `Strict-Transport-Security`, `Content-Security-Policy` (`default-src 'self'`, keine Inline-Skripte, `frame-ancestors 'none'`), `X-Content-Type-Options: nosniff`, `Referrer-Policy: no-referrer`, `Permissions-Policy`, `Cross-Origin-Opener-Policy: same-origin`.
- Eingabelimits (Request-Größe, Stream-Dauer, Anzahl gleichzeitiger Terminal-/Tunnel-Streams pro Benutzer). Umsetzung für API-Streams (z. B. Live-Metriken): Die Sitzung wird alle `auth.stream_recheck_interval` (Standard 1 min) erneut geprüft, ohne sie als aktiv zu zählen; nach Logout, Sperre des Benutzers, Rollenentzug oder Ablauf endet der Stream mit `Unauthenticated`. Streams enden spätestens nach `auth.max_stream_duration` (Standard 1 h, der Client verbindet neu); höchstens `auth.max_streams_per_user` (Standard 16) gleichzeitig.
- Kontosperre: Fehlversuche bei Passwort **und** zweitem Faktor zählen gemeinsam; die Sperrentscheidung fällt atomar in der Datenbank (parallele Fehlversuche können eine gesetzte Sperre nicht aufheben). Ein gesperrtes Konto nimmt auch über bereits offene, noch nicht bestätigte Sitzungen keinen Code an; diese Sitzungen werden beim Sperren gelöscht. Zusätzlich zum Limit pro IP gilt ein Limit für 2FA-Versuche pro Benutzer.
- Metrik-Eingang pro Server begrenzt (Paketgröße, Mindestabstand der Proben, Zeilenbudget als Token-Bucket), damit ein kompromittierter Server die Datenbank nicht füllen kann (siehe 5.2).
- Log-Einträge, die ein Agent auslösen kann, sind gedrosselt, damit ein kompromittierter Server das Panel-Log nicht fluten kann: verworfene Metrik-Proben höchstens einmal pro Server und `metrics.rejected_log_interval` (Standard 1 min, mit Zahl der unterdrückten Einträge), Agent-Events höchstens `agent.event_log_per_minute` (Standard 30) pro Verbindung und Minute mit anschließender Zusammenfassung `agent events suppressed`, Warnungen zu Erneuerungen, verworfenen Paketen und Ergebnissen unbekannter Aktionen höchstens einmal pro Minute und Verbindung. Zähler dafür liefert der Metrik-Listener (ARCHITECTURE.md 2.4).
- Nachrichten eines verbundenen Agents, die eine Datenbankschreibung auslösen, sind pro Verbindung begrenzt: höchstens ein Inventar pro `agent.inventory_min_interval` (Standard 30 s) und eine Zertifikatsanfrage pro `agent.cert_request_min_interval` (Standard 1 min). Häufigere Nachrichten werden ohne Datenbankzugriff verworfen, gezählt (`zenitdeck_agent_messages_dropped_total{kind}`) und höchstens einmal pro Minute und Verbindung gewarnt. Für Cluster-Agents gilt dasselbe: Heartbeats erreichen den Status höchstens alle halbe `kubernetes.heartbeat_interval`, Zertifikatsanfragen höchstens eine pro `agent.cert_request_min_interval`; verworfene zählt `zenitdeck_cluster_agent_messages_dropped_total{kind}`. Agent-Events werden nur innerhalb des Event-Budgets gespeichert, pro Server höchstens `agent.events_keep` (Standard 100, ältere werden beim Einfügen gelöscht), Art, Text und Attribute längenbegrenzt.
- Der Agent-Listener ist begrenzt: höchstens `agent.max_connections` offene TCP-Verbindungen (weitere warten im Backlog), der TLS-Handshake muss innerhalb von `agent.handshake_timeout` (Standard 10 s) abgeschlossen sein, höchstens `agent.max_streams_per_connection` gleichzeitige Streams pro Verbindung, Nachrichten höchstens `agent.max_message_bytes`; Keepalive nach `agent.keepalive_time`/`agent.keepalive_timeout`. Ein Client ohne gültiges Zertifikat kann so weder Verbindungen noch Speicher dauerhaft belegen.
- Datenbankzugriffe des Gateways laufen ohne globale Sperre: Statuswechsel eines Agents werden pro Agent serialisiert und durch `agent.db_timeout` begrenzt, damit eine hängende Zeile (z. B. eine Sperre) weder andere Agents noch Aktionen blockiert. Fehler zählt `zenitdeck_agent_db_errors_total{op}`.
- Zeichenketten von Clients und Agents (User-Agent, Agent-Version, Hostname, Fehlermeldungen von Agents, Audit-Felder) werden vor dem Speichern bereinigt: ungültiges UTF-8 wird zu U+FFFD, NUL-Zeichen werden entfernt, Längen werden ohne Zerschneiden eines Zeichens begrenzt. Ein Benutzername mit Steuerzeichen wird wie ein falsches Passwort abgelehnt (und auditiert), statt einen Datenbankfehler auszulösen.
- Registrierungsversuche über dem Rate-Limit werden mit `resource_exhausted` abgelehnt und je IP höchstens einmal pro `enroll.rate_limit_audit_interval` (Standard 1 min) als `agent.register` mit Ergebnis `denied` („rate limited“) auditiert.
- `panel/internal/setup` schwärzt Zugangsdaten in Diagnose-, Warn- und Fehlermeldungen (`scrub.go`: PostgreSQL-URLs, URL-Userinfo, sensitive Query-Parameter sowie Schlüssel/Wert-Zuweisungen) und öffnet Konfigurations-, Umgebungs- und Master-Key-Dateien mit `O_NOFOLLOW|O_NONBLOCK` (`readNoFollow`, `checkSecretFile`, `ReadRootOnlyEnv`), um Symlink-Angriffe und Blockieren auf FIFOs zu verhindern. Für `http.tls_key_file` nutzt `checkCert` bewusst `os.Stat`, damit certbot-Symlinks unter `/etc/letsencrypt/live/` unterstützt bleiben, während die Dateirechte des Ziels geprüft werden.
- Panel läuft als unprivilegierter Benutzer mit systemd-Härtung bzw. non-root-Container.
- Abhängigkeiten und Laufzeit: Go-Toolchain `go1.27.5` (`go.work` und Dockerfiles) sowie `golang.org/x/net v0.64.0` in allen vier Go-Modulen (`agent`, `cluster-agent`, `panel`, `proto`); `govulncheck`, `npm audit`, Renovate/Dependabot, reproduzierbare Builds, SBOM pro Release.

### 4.9 Audit

- Jede Aktion (UI, API, CLI, kubeconfig-Proxy-Schreibzugriffe, Workflows, Logins, fehlgeschlagene Logins, Berechtigungsverweigerungen) erzeugt einen Eintrag mit Akteur, IP, Ziel, Parametern (Secrets geschwärzt) und **Ergebnis**.
- Append-only: Jeder Eintrag enthält den Hash des vorherigen (Manipulation erkennbar). Trigger verhindern `UPDATE`, `DELETE` und – als Statement-Trigger – auch `TRUNCATE`. Getrennte Datenbankrollen (INSTALL.md 3.3; Standard bei Neuinstallationen mit `install-panel.sh --with-local-db` und Docker Compose): Die Migrationsrolle (`ZENITDECK_MIGRATION_DATABASE_URL`, nur in der root-eigenen `migrate.env`, nie in der Umgebung des systemd-Dienstes) besitzt das Schema; die Laufzeitrolle des Panels hat nur DML-Rechte, auf `audit_log` nur `SELECT`/`INSERT`, auf `goose_db_version` nur `SELECT`, nie `TRUNCATE` und kann weder Tabellen anlegen, ändern oder löschen noch die Trigger entfernen (Integrationstest `panel/internal/dbconn`, `zenitdeck-panel check` prüft es). Unter Docker Compose läuft `migrate` als eigener Einmal-Dienst (`migrate.env`, `panel` erhält nur `panel.env`); im Helm-Chart gilt dasselbe mit `migrations.enabled=true` und `migrationExistingSecret` bzw. `existingSecret.migrationDatabaseUrlKey` (nur im Init-Container `migrate`, nie im `panel`-Container). Einschränkung: Ohne `ZENITDECK_MIGRATION_DATABASE_URL` (bestehende Installationen mit einer Rolle) migriert das Panel mit seiner Laufzeitrolle, die dann Eigentümerin des Schemas ist und die Trigger entfernen könnte; wird `ZENITDECK_MIGRATION_DATABASE_URL` direkt an `serve` übergeben, kennt der Prozess beide Zugangsdaten (Schutz dann vor SQL-Injection, nicht vor einem kompromittierten Panel-Prozess). In allen Fällen schützt gegen ein kompromittiertes Panel zusätzlich die Hash-Kette zusammen mit einem Export bzw. regelmäßigen Backups außerhalb des Panels. `zenitdeck-panel audit verify` (`audit.Logger.Verify`) prüft die Kette keyset-paginiert in begrenzten Batches (`verifyBatchSize = 1000`, `WHERE id > $1 ORDER BY id ASC LIMIT $2`, mit Kontextabbruch-Prüfung) und meldet den ersten veränderten oder fehlenden Eintrag. **Geplant / noch nicht umgesetzt:** Optionaler Export an Syslog/externes System.
- Die Hash-Berechnung ist unabhängig von der Darstellung durch `jsonb` (Schlüsselreihenfolge, Leerraum, Escaping von `<>&`, große Ganzzahlen bleiben exakt). Felder werden vor dem Hashen bereinigt und begrenzt (Akteur, Ziel 256 Bytes, Fehler 1024 Bytes, jeder Detailwert 1024 Bytes). Fehlgeschlagene Audit-Schreibvorgänge zählt `zenitdeck_audit_write_failures_total`.
- Aktionen an Agents tragen eine Audit-ID (`ActionEnvelope.audit_id`), die vor dem Senden vergeben und im Audit-Eintrag (`details.audit_id`) gespeichert wird, bei Erfolg wie bei Fehler oder Zeitüberschreitung; Panel-Audit und lokales Aktionslog des Agents lassen sich so zuordnen.
- Lesende Journal-Abfragen (`QueryJournal`) werden als `service.journal.query` auditiert (Unit, Limit, Filter wie Priorität, Grep-Muster, Zeitraum und Boot, Anzahl der Einträge, Ergebnis und `audit_id`), weil Logs vertrauliche Daten enthalten können. Kann der Eintrag nach einer erfolgreichen Abfrage nicht geschrieben werden, liefert das Panel keine Daten aus (Internal).
- Der Agent führt ein lokales Aktionslog (journald), damit auch bei kompromittiertem Panel nachvollziehbar bleibt, was auf dem Server ausgeführt wurde.

### 4.10 Lieferkette und Installation

- Agent-Binaries und `install.sh` werden mit dem **Release-Schlüssel** signiert, der nicht im Panel liegt. Der Agent prüft Updates gegen den im Binary eingebetteten Release-Public-Key. → Ein kompromittiertes Panel kann **keine** manipulierten Agent-Binaries per Selbst-Update verteilen. (Das signierte Selbst-Update ist **umgesetzt**: `zenitdeck servers agent-update` bzw. Weboberfläche, `policy.self_update`, Rollback-Timer und doppelte Downgrade-Freigabe; siehe [INSTALL-AGENT.md 5.1](INSTALL-AGENT.md#51-selbst-update-über-das-panel-empfohlen). Für ältere Agents ohne Selbst-Update oder mit `policy.self_update: false` steht weiterhin `install.sh --upgrade` mit derselben Signaturprüfung bereit, INSTALL-AGENT.md 5.2.)
- Ein gemeinsames `SHA256SUMS` über alle Release-Assets (Panel, CLI, Agents, Releases-Tarball, Deploy-Bundle, Image-Referenzen) ist mit demselben Schlüssel signiert (`SHA256SUMS.sig`). `install-panel.sh`, `verify-release.sh` und `zenitdeck-panel releases import` prüfen zuerst den Fingerprint von `release.pub` gegen einen unabhängig bezogenen Wert, dann Signatur und Prüfsummen (INSTALL.md 2). `install-panel.sh` setzt `umask 077` in derselben Subshell wie die Dateiumleitung (atomare Erstellung von `migrate.env` mit `0600` und `panel.env` mit `0640` ohne lesbares Zeitfenster vor `chmod`, Bereinigung temporärer Dateien bei Fehlern) und isoliert das Agent-Tarball in einem eigenen Import-Verzeichnis, sodass `$work` auf `0700 root:root` bleibt. `verify-release.sh` validiert Fingerprints strikt als 64 Hex-Zeichen und ruft `sha256sum -- "$path"` mit Options-Trenner auf.
- `install.sh` enthält den Release-Public-Key und prüft Binary + `SHA256SUMS`-Signatur vor der Installation. Einschränkung: Das Script selbst kommt vom Panel. Gegen ein kompromittiertes Panel hilft die **geprüfte Installation** (RELEASES.md „Geprüfte Installation“): Das Script wird zuerst gespeichert, `bash install.sh --show-key` gibt den SHA-256-Fingerprint des eingebetteten Release-Keys aus, der mit dem unabhängig veröffentlichten Fingerprint verglichen wird; erst dann wird es ausgeführt. Das Panel zeigt den Fingerprint und den passenden Befehl beim Erzeugen eines Tokens an (`release_key_fingerprint`, `verified_install_command`), das ersetzt aber nicht den Vergleich mit einer Quelle außerhalb des Panels.
- Enroll-Tokens: single-use, TTL (Standard 1 h), gehasht, Rate-Limit, Audit. Offene Tokens sind auflistbar und können von Admins widerrufen werden (Audit `enroll_token.revoke`); verbrauchte und abgelaufene Tokens werden nach `enroll.token_retention` gelöscht.
- Cluster-Agent- und Panel-Image werden per Digest referenziert; die Digests stehen in den durch `SHA256SUMS` signierten Image-Referenzen. Bei öffentlichem Repository werden die Images zusätzlich mit cosign (keyless) signiert; bei privatem Repository entfällt das, damit der Repository-Name nicht im öffentlichen Sigstore-Log landet (RELEASES.md).

---

## 5. Kompromittierungsszenarien

### 5.1 Kompromittierung des Panels

**Annahme**: Angreifer hat Codeausführung im Panel-Prozess, DB-Zugriff und den KEK.

Folgen:
- Kann über signierte Aktionen auf **allen** verbundenen Servern alles tun, was die jeweilige lokale Agent-Policy erlaubt – mit aktiviertem Terminal effektiv root auf diesen Servern.
- Kann über den Tunnel alles tun, was der Cluster-Agent-SA darf: im `full`-Modus faktisch cluster-admin (über Impersonation beliebiger `zenitdeck:*`-Identitäten und Bindings), im `readonly`-Modus alle Nicht-Secret-Ressourcen lesen.
- Kann gespeicherte Geheimnisse entschlüsseln (Join-Tokens, S3-Zugänge, Kanal-Tokens, Helm-Values).
- Kann Audit-Einträge zwar nicht unbemerkt ändern, aber neue Aktionen ohne Audit ausführen.

Begrenzungen:
- **Keine manipulierten Agent-Binaries** (Release-Schlüssel liegt nicht im Panel).
- Lokale Agent-Policy kann nicht aufgeweicht werden; Server ohne Terminal/Dateimanager bleiben auf typisierte Aktionen beschränkt.
- Agent-Privatschlüssel liegen nicht im Panel.
- Auf `readonly`-Clustern lehnt der Agent Schreibzugriffe und Hintergrund-Secret-Reads ab (gilt gegenüber einem kompromittierten **Panel**, nicht gegen einen kompromittierten Cluster-Agent-Pod ohne `resourceNames` auf `users`, siehe 5.3).
- Lokale Aktionslogs auf den Servern und das Kubernetes-Audit-Log bleiben als unabhängige Spur.

Wiederherstellung: Panel neu aufsetzen, KEK, CA und Signaturschlüssel rotieren, alle Agent-Zertifikate widerrufen und Agents neu registrieren, alle Benutzer-, API- und kubeconfig-Tokens widerrufen, Kanal-/S3-/Join-Zugänge rotieren, impersonierte Aktionen im Kubernetes-Audit prüfen.

Vorbeugung: Panel auf eigener, gehärteter VM; `:443` optional nur über VPN/IP-Allowlist erreichbar (konfigurierbar), `:8443` öffentlich, aber nur mit Client-Zertifikat; Postgres nicht öffentlich; KEK getrennt von DB-Backups.

### 5.2 Kompromittierung eines Node-Agents / Servers

**Annahme**: Angreifer hat root auf einem verwalteten Server und damit Agent-Schlüssel und -Zertifikat.

Folgen:
- Kann sich gegenüber dem Panel als **dieser** Server ausgeben: falsche Metriken, falsches Inventar, gefälschte Aktionsergebnisse.
- Sieht alle Aktionen, die an diesen Server gehen (inkl. Parameter wie SSH-Public-Keys, Firewall-Regeln, Dateiinhalte bei Uploads an diesen Server).
- Bei Kubernetes-Nodes: Zugriff auf lokale Kubernetes-Daten des Nodes (wie bei jeder Node-Kompromittierung, unabhängig von ZenitDeck); auf Control-Plane-Nodes faktisch Cluster-Kompromittierung.

Begrenzungen:
- **Keine** Aktionen auf anderen Servern: Aktionen sind an `agent_id` gebunden und vom Panel signiert; der Agent besitzt keinen Signaturschlüssel.
- Kein Zugriff auf andere Agents, die Panel-API oder Benutzerdaten: Die Agent-Schnittstelle bietet nur Agent-RPCs; Antworten werden serverseitig validiert (Größenlimits, Schema), damit z. B. ein Inventar-Eintrag keine Injektion ins Frontend ermöglicht (Ausgaben werden im Frontend nie als HTML gerendert).
- Join-Tokens werden nur an Server geschickt, die gerade joinen, und nach dem Join (bei k3s/RKE2 wo möglich) rotiert.

Wiederherstellung: Zertifikat im Panel widerrufen (sofort wirksam), Server neu aufsetzen und neu registrieren; bei Kubernetes-Nodes Node entfernen und Join-Token rotieren.

### 5.3 Kompromittierung eines Cluster-Agents

**Annahme**: Angreifer kontrolliert den Cluster-Agent-Pod (Token des SA, Agent-Zertifikat).

Folgen:
- Hat die Kubernetes-Rechte des SA: im `full`-Modus faktisch cluster-admin **dieses** Clusters (über Impersonation bzw. Bindings). Im `readonly`-Modus gilt die Lesebeschränkung ohne Secrets nur für die eigene ClusterRole; **weil `impersonate` auf `users` derzeit ohne `resourceNames` vergeben wird (4.4, `cluster-agent.md` 4), kann ein kompromittierter `readonly`-Pod mit dem SA-Token jedoch direkt gegen den kube-apiserver beliebige Benutzer (einschließlich `cluster-admin`-gebundener Benutzer) impersonieren.** Erst die Einschränkung von `users` `impersonate` auf explizite `resourceNames` (`zenitdeck:user:<name>`) stellt echte Lesebeschränkung bei Pod-Kompromittierung her.
- Kann sich gegenüber dem Panel als dieser Cluster ausgeben: gefälschte Ressourcen-Daten und Watch-Events, die in der UI angezeigt werden.
- Sieht alle Kubernetes-Requests, die das Panel an diesen Cluster schickt (inkl. Helm-Values mit Secrets für diesen Cluster und Inhalte von Exec-Sitzungen).

Begrenzungen:
- Kein Zugriff auf andere Cluster oder Server (Bindung an `cluster_id`, keine Signaturschlüssel).
- Die vom Cluster-Agent gelieferten Daten werden vom Panel als **nicht vertrauenswürdig** behandelt: Größenlimits, kein HTML-Rendering, Antworten nur an den anfragenden Stream.
- kubeconfig-Tokens der Benutzer werden **nicht** an den Cluster-Agent weitergereicht (Panel authentifiziert, Agent sieht nur Impersonation-Angaben).
- Das eigene Secret kann der SA nur lesen und vollständig ersetzen (`get`, `update`), keine anderen Secrets lesen oder anlegen.

Wiederherstellung: Cluster-Agent-Zertifikat widerrufen, Deployment und Secret löschen, SA-Token-Secrets rotieren, Cluster neu importieren; Kubernetes-Audit-Log auf Aktionen des SA prüfen. Wenn der Pod kompromittiert wurde, ist meist ein tieferes Problem im Cluster zu untersuchen.

### 5.4 Weitere Szenarien (Kurzfassung)

| Szenario | Folge | Gegenmaßnahme |
|---|---|---|
| Diebstahl eines Admin-Passworts | ohne 2FA kein Login | 2FA Pflicht, Sperre, Alarm bei Login von neuer IP |
| Diebstahl eines kubeconfig-Tokens | Zugriff mit Rechten des Benutzers bis Ablauf | kurze TTL, Widerruf, Audit |
| Abgefangenes Enroll-Token | Angreifer registriert fremden Rechner als Server | TTL 1 h, single-use, Token vor Verwendung widerrufbar (`RevokeEnrollToken`), neuer Server erscheint im UI + Audit; Admin kann Zertifikat widerrufen |
| Manipuliertes `install.sh` vom kompromittierten Panel | fremdes Binary wird installiert | geprüfte Installation: Fingerprint des Release-Keys im Script (`--show-key`) gegen veröffentlichten Fingerprint prüfen |
| Gestohlenes älteres Agent-Zertifikat | Verbindung als Agent | Vorgänger werden bei der ersten Verbindung mit dem Nachfolger widerrufen; Ablauf trennt laufende Verbindungen |
| DB-Backup gestohlen (ohne KEK) | Metadaten, Hashes lesbar; Geheimnisse nicht | KEK getrennt sichern |
| MITM zwischen Agent und Panel | keine Wirkung | CA-Pinning, mTLS, signierte Aktionen |
| Replay einer abgefangenen Aktion | abgelehnt | Nonce + Zeitfenster + Ziel-Bindung |
| Böswilliger/fehlerhafter Helm-Chart | Workloads im Cluster | Plan/Diff vor Anwendung, impersoniert mit Benutzerrechten |

---

## 6. Restrisiken (bewusst akzeptiert)

- Das Panel ist ein zentraler Punkt mit sehr weitreichenden Rechten („Schlüssel zum Königreich“). Das ist für ein Verwaltungswerkzeug inhärent und wird durch lokale Agent-Policy, Release-Signatur-Trennung, `readonly`-Modus und Netzwerkabschottung des Panels begrenzt, nicht beseitigt.
- Der Node-Agent läuft als root. Eine Schwachstelle im Agent selbst (z. B. Parser) ist eine Root-Schwachstelle; Mitigation: kleine Angriffsfläche (keine eingehenden Ports, nur signierte Nachrichten werden ausgewertet), Fuzzing der Aktions-Parser, Go statt C.
- `install.sh` per `curl | bash` vertraut dem TLS-Zertifikat des Panels. Alternative mit vorab geprüftem Script ist dokumentiert.

## 7. Meldung von Sicherheitsproblemen

Internes Projekt: Sicherheitsprobleme direkt an das Admin-Team melden, nicht als öffentliches Issue.
