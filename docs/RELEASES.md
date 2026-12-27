# ZenitDeck – Releases erstellen und verteilen

Releases werden mit einem Klick in GitHub Actions gebaut und signiert (Abschnitt *Release erstellen*). Das Panel verteilt signierte Agent-Releases an `install.sh` und an das Agent-Selbst-Update (INSTALL-AGENT.md 5.1). Es **signiert nichts selbst**: Der Release-Schlüssel liegt als GitHub-Actions-Secret in der CI (SECURITY.md 4.10), das Panel übernimmt nur fertige, signierte Artefakte mit `zenitdeck-panel releases import` (INSTALL-AGENT.md 3). Installation und Betrieb für Admins: [INSTALL.md](INSTALL.md) (Panel) und [INSTALL-AGENT.md](INSTALL-AGENT.md) (Agents).

## Release erstellen

Drei Schritte, die ersten beiden nur einmal:

1. **Release-Schlüssel erzeugen** (einmalig, auf einem vertrauenswürdigen Rechner):
   ```bash
   make release-key                                   # Standard: ~/zenitdeck-release-key
   make release-key RELEASE_KEY_DIR=/media/usb/zenitdeck-key   # oder ein anderes Verzeichnis außerhalb des Repositorys
   ```
   Das Ziel schreibt `release.key` (geheim, Modus 0600) und `release.pub`, zeigt den **Fingerprint** (`sha256:…`) und den nächsten Schritt an. Ein vorhandener Schlüssel wird nie überschrieben. `release.key` offline sichern (z. B. Passwortmanager oder verschlüsselter Datenträger): Wer ihn hat, kann Agent-Updates für alle Server signieren; geht er verloren, ist eine Schlüsselrotation nötig.
2. **Secret anlegen** (einmalig): im Repository unter *Settings → Secrets and variables → Actions → New repository secret* den Namen `RELEASE_SIGNING_KEY` und als Wert den Inhalt von `release.key` (eine base64-Zeile) eintragen. Alternativ mit der GitHub-CLI:
   ```bash
   gh secret set RELEASE_SIGNING_KEY < ~/zenitdeck-release-key/release.key
   ```
   Mehr ist nicht einzurichten: Public-Key und Fingerprint leitet die Pipeline aus dem Secret ab (`zenitdeck-release-sign pubkey`), es gibt keine Variable `RELEASE_PUBLIC_KEY` mehr.
3. **Release starten**: *Actions → Release → Run workflow*, Branch `main`, Feld `version` z. B. `v1.4.2` (Vorabversionen: `v1.4.2-rc.1`). Alternativ ein Tag pushen: `git tag v1.4.2 && git push origin v1.4.2`.

Was die Pipeline (`.github/workflows/release.yml`) dann tut:

1. **Preflight**: prüft, dass das Secret gesetzt und ein gültiger Schlüssel ist (sonst bricht sie nach wenigen Sekunden mit genau einer Fehlermeldung ab, die sagt, was wo einzutragen ist), dass die Version die Form `vX.Y.Z[-pre]` hat, das Tag noch nicht existiert und der Commit auf dem Default-Branch liegt. Der Fingerprint steht in der Zusammenfassung des Laufs.
2. **CI als Gate**: der komplette CI-Workflow (`ci.yml`, als wiederverwendbarer Workflow aufgerufen) läuft auf genau diesem Commit. Nur wenn alle Jobs grün sind, wird gebaut. Die CI bekommt das Secret nicht.
3. **Bauen und signieren**: Agents mit eingebettetem Produktions-Public-Key, Panel, CLI, Releases-Tarball, Deploy-Bundle, SBOMs; Images `ghcr.io/<owner>/zenitdeck-panel` und `…/zenitdeck-cluster-agent` (multi-arch, per Digest referenziert). Ein gemeinsames `SHA256SUMS` über alle Assets wird mit dem Release-Schlüssel signiert und vor der Veröffentlichung mit `verify-release.sh` gegen den Fingerprint geprüft.
4. **Veröffentlichen**: Bei *Run workflow* legt die Pipeline das Tag erst jetzt an (auf dem geprüften Commit), danach das GitHub-Release. Die Release-Notes enthalten den Fingerprint und den fertigen Installationsbefehl für eine neue Panel-VM (`install-panel.sh --public-url … --key-fingerprint …`, INSTALL.md).

Hinweise:

- **Environment `release`**: Die signierenden Jobs laufen im Environment `release`. GitHub legt es beim ersten Lauf automatisch an, es muss nicht vorbereitet werden. Wer mag, schränkt es später unter *Settings → Environments → release* ein (*Deployment branches and tags*: `main` und Tags `v*`; optional *Required reviewers*, die dann jeden signierenden Job freigeben). Für die strengste Variante das Secret statt als Repository-Secret als Environment-Secret von `release` anlegen, dann können nur Läufe, die diese Regeln erfüllen, den Schlüssel lesen.
- **Privates Repository**: Downloads von Release-Assets und Images brauchen eine Anmeldung. Assets: `gh release download v1.4.2 --repo <owner>/<repo>` oder ein Token mit Lesezugriff (Fine-grained: *Contents: read*) für `install-panel.sh` (`ZENITDECK_GITHUB_TOKEN`, INSTALL.md). Images: `echo "$TOKEN" | docker login ghcr.io -u <github-user> --password-stdin` mit einem Personal Access Token (classic) mit `read:packages`; alternativ das Package unter *Organisation → Packages → zenitdeck-panel → Package settings → Change visibility* öffentlich machen (die Binaries und das Release bleiben privat). Die Pipeline pusht mit dem `GITHUB_TOKEN` des Laufs (`packages: write`); falls die Organisation das Anlegen von Packages einschränkt, unter *Organisation → Settings → Packages* erlauben.
- **cosign**: Keyless-Signaturen landen mit Repository- und Workflow-Namen im öffentlichen Sigstore-Transparenzlog. Für private Repositorys überspringt die Pipeline deshalb `cosign sign`/`attest`; die Image-Digests sind trotzdem über das signierte `SHA256SUMS` (`zenitdeck-panel-image.txt`, `zenitdeck-cluster-agent-image.txt`) abgesichert. Öffentliche Repositorys signieren zusätzlich mit cosign.
- **Fehlgeschlagener Lauf**: Bei *Run workflow* entsteht vor dem letzten Schritt kein Tag; einfach erneut starten. Ein veröffentlichtes Release wird nie neu gebaut: Fehler mit einer neuen Patch-Version beheben.
- **Schlüsselrotation**: neuen Schlüssel erzeugen (`make release-key RELEASE_KEY_DIR=…` in ein leeres Verzeichnis), Secret ersetzen, Release bauen, auf den Panels `releases import --rotate-key` (INSTALL-AGENT.md 3). Bereits installierte Agents vertrauen weiter dem alten Key, bis sie aktualisiert sind.

### Assets und lokaler Test

Das GitHub-Release enthält die Agent-Binaries, die Panel-Binaries, die CLI `zenitdeck` für Linux, macOS und Windows (`zenitdeck-cli-<os>-<arch>[.exe]`), `install-panel.sh` und `verify-release.sh` (auch einzeln, damit eine neue VM nur eine Datei laden muss), den Releases-Tarball `zenitdeck-agent-releases-<version>.tar.gz`, das Deploy-Bundle `zenitdeck-panel-deploy-<version>.tar.gz` (Units und Skripte für `install-panel.sh` und Docker Compose), SBOMs, die Image-Referenzen (`zenitdeck-panel-image.txt`, `zenitdeck-cluster-agent-image.txt`, per Digest), `release.pub` sowie `SHA256SUMS` und `SHA256SUMS.sig` (`deploy/release/sign-release-assets.sh`). Prüfen mit `verify-release.sh -f sha256:<fingerprint> <datei>…` (INSTALL-AGENT.md 7). Lokal erzeugt `make dist` denselben Satz mit dem Entwicklungsschlüssel aus `.dev/release-key/` (nie veröffentlichen).

Signaturen sind rohe Ed25519-Signaturen über die ganze Datei; manuell nachvollziehbar mit

```bash
openssl pkey -pubin -in release.pub -outform DER | sha256sum          # Fingerprint
openssl pkeyutl -verify -pubin -inkey release.pub -rawin -in SHA256SUMS -sigfile SHA256SUMS.sig
zenitdeck-release-sign pubkey --key-file release.key --fingerprint   # Fingerprint aus dem privaten Schlüssel
```

### Bereitstellung auf dem Panel-Host

`install-panel.sh` übernimmt die Agent-Releases bei Installation und Update automatisch. Manuell:

```bash
zenitdeck-panel releases import --fingerprint sha256:<fingerprint> \
  https://github.com/zenit-hosting-de/zenitdeck/releases/download/v1.4.2/zenitdeck-agent-releases-v1.4.2.tar.gz
```

Der Import prüft Fingerprint, Signatur und jede Prüfsumme, übernimmt die Version atomar und setzt `agent/latest` zuletzt (INSTALL-AGENT.md 3). `release.pub` wird nur bei einer Schlüsselrotation geändert (`--rotate-key`). Bei einem privaten Repository die Datei vorher mit `gh release download` laden und den lokalen Pfad angeben.

## Verzeichnis

Konfiguration: `releases_dir` (JSON) bzw. `ZENITDECK_RELEASES_DIR`, Standard `/var/lib/zenitdeck/releases`.

```
<releases_dir>/
├── release.pub                      # Ed25519-Public-Key der Releases (PEM, "PUBLIC KEY")
└── agent/
    ├── latest                       # enthält nur die Versionsnummer, z. B. "v1.4.2\n"
    └── <version>/                   # z. B. v1.4.2
        ├── zenitdeck-agent-linux-amd64
        ├── zenitdeck-agent-linux-arm64
        ├── SHA256SUMS               # sha256sum-Format: "<hex>  <dateiname>"
        └── SHA256SUMS.sig           # Ed25519-Signatur (64 Byte, roh) über SHA256SUMS
```

- Versionen müssen `^[0-9A-Za-z][0-9A-Za-z._+-]{0,63}$` entsprechen.
- Ausgeliefert wird unter `GET /releases/<pfad>` ausschließlich **reguläre Dateien** unterhalb von `releases_dir`: kein Verzeichnis-Listing, keine versteckten Dateien (`.…`), keine `..`-Segmente; Symlinks, die aus dem Verzeichnis herausführen, werden abgewiesen (`os.Root`).
- Das Verzeichnis muss für den Panel-Benutzer nur lesbar sein. Neue Releases werden ohne Neustart erkannt.

## install.sh

`GET /install.sh` wird pro Anfrage aus `panel/internal/web/install.sh.tmpl` erzeugt mit

- der Panel-URL (`public_url`),
- der Standard-Agent-Version (`agent_version`; `latest` wird über `agent/latest` aufgelöst; überschreibbar mit `--version`),
- dem Inhalt von `release.pub` (wird als Ed25519-Key validiert und kanonisch neu kodiert).

Fehlt `release.pub` (oder ist ungültig) bzw. lässt sich die Version nicht auflösen, antwortet das Panel mit **503** und einer Erklärung. Ein Script, das das Binary nicht prüfen könnte, wird nie ausgeliefert.

Ablauf des Scripts (`curl -fsSL https://deck/install.sh | sudo bash -s -- --token zdt_… --ca sha256:…`):

1. Argumente prüfen (`--token`, `--ca`, optional `--version`, `--force` oder `--skip-if-enrolled`), root erforderlich. Weitere Modi: `--upgrade` (vorhandene Identität behalten, kein Token, Rückfall auf das alte Binary, wenn der neue Agent nicht läuft), `--uninstall [--purge]`, `--preflight` (nur prüfen), `--show-key`; `--skip-distro-check` und `--allow-http` (nur Entwicklung) lockern Prüfungen. Ist der Host bereits registriert (`/var/lib/zenitdeck/identity.json`), bricht das Script ohne `--force` hier ab, ohne den laufenden Agent anzufassen (mit `--skip-if-enrolled` mit Exit-Code 0, für Konfigurationsmanagement); mit `--force` wird neu registriert (z. B. nachdem der Server im Panel gelöscht wurde). Weiter: Distribution (Debian ≥ 12, Ubuntu ≥ 22.04, RHEL-Familie ≥ 9, Fedora, Arch; Details INSTALL-AGENT.md 4.1), Architektur `amd64`/`arm64`, laufendes systemd, benötigt `curl`, `sha256sum`, `openssl` (≥ 3.0 wegen `-rawin`, sonst Abbruch vor dem Download), `systemctl`; fehlende Befehle werden mit dem passenden Paketbefehl gemeldet.
2. `zenitdeck-agent-linux-<arch>`, `SHA256SUMS`, `SHA256SUMS.sig` aus `/releases/agent/<version>/` laden, nur über https.
3. Signatur prüfen: `openssl pkeyutl -verify -pubin -inkey release.pub -rawin -in SHA256SUMS -sigfile SHA256SUMS.sig`.
4. Checksumme des Binaries gegen `SHA256SUMS` prüfen.
5. Nach `/usr/local/bin/zenitdeck-agent` installieren, `/etc/systemd/system/zenitdeck-agent.service` schreiben (identisch mit `deploy/systemd/zenitdeck-agent.service`; gesetzte und bewusst weggelassene Härtungsoptionen mit Begründung in SECURITY.md 4.3).
6. `zenitdeck-agent enroll --panel <url> --ca <fingerprint> [--force]` mit dem Token (aus `--token` oder bereits aus `ZENITDECK_ENROLL_TOKEN`) in `ZENITDECK_ENROLL_TOKEN` (nicht in der Prozessliste), danach `systemctl daemon-reload` und `systemctl enable --now zenitdeck-agent` (Unit startet `zenitdeck-agent run`). Schlägt die Registrierung fehl, stellt das Script das vorherige Binary wieder her und startet den zuvor laufenden Agent erneut; bei einer Erstinstallation werden Binary und Unit wieder entfernt.

Für maximale Sicherheit kann das Script statt vom Panel aus dem GitHub-Release bezogen und der eingebettete Public-Key mit dem veröffentlichten verglichen werden (SECURITY.md 6).

## Geprüfte Installation

Der Einzeiler vertraut dem Panel, das `install.sh` ausliefert. Wer das nicht will (SECURITY.md 4.10), prüft den im Script eingebetteten Release-Key, bevor das Script mit root-Rechten läuft:

1. Den Fingerprint des Release-Keys aus einer Quelle außerhalb des Panels beschaffen (z. B. Release-Seite im Repository oder interne Dokumentation). Er wird so berechnet:
   ```bash
   openssl pkey -pubin -in release.pub -outform DER | sha256sum
   ```
   und als `sha256:<hex>` angegeben.
2. Das Script speichern, nicht direkt an `bash` übergeben:
   ```bash
   curl -fsSL -o install.sh https://deck/install.sh
   ```
3. Den eingebetteten Key anzeigen; es wird nichts installiert und kein root benötigt:
   ```bash
   bash install.sh --show-key
   ```
   Die Ausgabe muss exakt dem Fingerprint aus Schritt 1 entsprechen. Andernfalls abbrechen.
4. Optional das Script lesen: Es lädt nur Dateien unter `/releases/agent/<version>/` und prüft sie vor der Installation gegen diesen Key.
5. Ausführen, das Token über Umgebung statt über Befehlszeilenargumente (vermeidet Leaks über `/proc/<pid>/cmdline`, vgl. INSTALL.md 10.3):
   ```bash
   read -rs ZENITDECK_ENROLL_TOKEN && export ZENITDECK_ENROLL_TOKEN
   sudo --preserve-env=ZENITDECK_ENROLL_TOKEN bash install.sh --ca sha256:…
   unset ZENITDECK_ENROLL_TOKEN
   ```

Beim Erzeugen eines Tokens liefert das Panel den Fingerprint (`release_key_fingerprint`) und diese Befehle fertig ausgefüllt (`verified_install_command`). Der Fingerprint kommt dann allerdings vom Panel selbst; die Prüfung schützt nur, wenn er mit einer unabhängigen Quelle verglichen wird. Die systemd-Unit, die das Script schreibt, und ihre Härtungsoptionen beschreibt SECURITY.md 4.3.

## Upgrade-Hinweise

- **Agent-Update**: Das signierte Selbst-Update ist umgesetzt (`zenitdeck servers agent-update` bzw. Weboberfläche; prüft die Ed25519-Signatur gegen den im laufenden Agent eingebetteten Release-Key, legt einen Rollback-Timer an und erzwingt für Downgrades sowohl `allow_downgrade` mit frischer 2FA im Panel als auch lokal `self_update.allow_downgrade: true`; INSTALL-AGENT.md 5.1). Vorher die neue Version mit `releases import` ins Panel übernehmen. Ältere Agents ohne Selbst-Update oder mit `policy.self_update = false` (fehlt der Schlüssel in einem bestehenden `policy`-Abschnitt, bleibt er aus) werden weiterhin per `install.sh --upgrade` aktualisiert (INSTALL-AGENT.md 5.2).

- **Sicherheitshärtung auf diesem Stand** (Details in [SECURITY.md](SECURITY.md)):
  - Backup-SQL-Restore mit Streaming-SQL-Filter, `--no-defaults`, MariaDB `--sandbox` und unprivilegierter Ausführung für TCP-Restores sowie fester Ausschlussliste (`DefaultDeniedPaths` inkl. `/var/lib/zenitdeck`).
  - Strengere Compose-Policy (ausschließlich JSON ohne Tabs, Service-Schlüssel-Allowlist, Verbot von `$VAR`-Interpolation in geprüften Feldern, strenge Typprüfung für `driver`/`driver_opts`, `external`/`host`-Netzwerkprüfungen).
  - Helm-SSRF-Schutz (Blockieren privater/reservierter/eingebetteter IP-Bereiche und DNS-Rebinding) sowie rekursive Schwärzung von Secret-Feldern und sensitiven Annotationen in Helm-Diffs.
  - Domänenseparierte Ed25519-Signaturen für `ActionEnvelope`, `SigningKeySet` und `TunnelHeader` (Hinweis: Panel und Node-/Cluster-Agents müssen gemeinsam aktualisiert werden; gemischte Stände werden abgelehnt).
  - Go-Toolchain `go1.27.5` (`go.work` und Dockerfiles) und `golang.org/x/net v0.64.0` in allen vier Go-Modulen.
  - Getrennte Migrationszugangsdaten: eigener Einmal-Dienst `migrate` mit `migrate.env` unter Docker Compose sowie `migrations.enabled`, `existingSecret.migrationDatabaseUrlKey` und `migrationExistingSecret` im Helm-Chart (der laufende `panel`-Container erhält `ZENITDECK_MIGRATION_DATABASE_URL` nicht).
  - Phase-II-Härtung (`audit`, `agent`, `kubeproxy`, `setup`, Skripte): keyset-paginiertes `audit.Logger.Verify` (`verifyBatchSize = 1000`); Mutex-Serialisierung, `context.WithoutCancel`-Rollback mit begrenztem Timeout, begrenzte Ausgaben und Secret-Schwärzung in `sysctl`, `timesync` und `clustertools`; append-only Nonce-Journal v2 (JSONL mit atomarer Kompaktierung und Crash-Tail-Recovery); `pkgmgr` (`--`-Trenner, `pacman -Rs`, Guard für abschließende Modifikatoren mit Ausnahme literaler C++-Pakete wie `g++`, `gcc-c++`, `clang++`, `libstdc++6`); beidseitige kubeproxy-Härtung (`cluster-agent` und `panel`: Löschen nicht-kanonischer `impersonate-*`/`x-remote-*`-Header, RFC-7230-Hop-by-Hop-Stripping, strikte `101`-Upgrade-Prüfung, `maxBytesTracker` für `413`); `setup`-Secret-Scrubbing (`scrub.go`) und `O_NOFOLLOW|O_NONBLOCK` (mit erhaltenem Symlink-Support für certbot `tls_key_file`); `install-panel.sh` (`umask 077` in der Redirect-Subshell für atomare `0600`/`0640`-Dateien) sowie `verify-release.sh` (strikte 64-Hex-Fingerprint-Prüfung und `sha256sum --`).
  - Frontend-Performance und -Zuverlässigkeit: begrenzte `Intl`-Caches, `onVisibleInterval`, 100 % `OnPush`, `content-visibility: auto`, kanonisches `isSafePattern`, entfernte tote Routendateien sowie Wave-10B-Korrekturen (Details in [ARCHITECTURE.md](ARCHITECTURE.md) 2.5).
  - Hinweis zu Roadmaps: `WebAuthn`, `OIDC`, `Vault`/`KMS`, S3-Ablage für Terminal-Aufzeichnungen und Audit-Syslog-Export sind weiterhin geplant und noch nicht umgesetzt (SECURITY.md).

- **Datenbank-Migration `00021_retention_indexes.sql`**: Große Installationen sollten `zenitdeck-panel` vor `zenitdeck-panel migrate` stoppen, da die nicht-konkurrenten `CREATE INDEX`-Anweisungen auf `terminal_sessions`, `sessions` und `api_tokens` `SHARE`-Locks setzen und Schreibzugriffe bis zum Abschluss blockieren.

- **Lokale Policy (`agent.json`)**: Die Fähigkeiten `policy.services` (Units und Journal) und `policy.system` (Sysctl, Zeitsynchronisation) kamen nach der ersten Version hinzu. Ein Agent, dessen `agent.json` bereits einen `policy`-Abschnitt ohne diese Schlüssel hat (z. B. von `enroll` geschrieben oder vorab restriktiv angelegt), lässt sie nach dem Update **aus** und meldet beim Start `capability disabled … key=policy.services`. Zum Freischalten die Schlüssel ausdrücklich auf `true` setzen und den Agent neu starten (SECURITY.md 4.3).
- **Phase 3 (`containers`, `gameservers`, `backups`, `clustertools`)**: Für die neuen Fähigkeiten gilt dasselbe. Bestehende `policy`-Abschnitte ohne diese Schlüssel lassen sie aus; `clustertools` ist auch bei Neuinstallationen aus und wird nur auf Proxmox-, Ceph- oder HA-Knoten eingeschaltet. Container-Ereignisse (Neustart-Schleifen-Alarm) meldet der Agent nur mit `policy.containers = true`.
