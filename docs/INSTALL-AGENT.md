# ZenitDeck – Agent installieren, aktualisieren und entfernen

Diese Anleitung richtet sich an Betreiber. Sie beschreibt, wie ein frisch installiertes Panel Agent-Releases bereitstellt, wie der Agent auf Linux-Servern installiert, aktualisiert und wieder entfernt wird und wie Release-Artefakte geprüft werden. Hintergründe: [RELEASES.md](RELEASES.md) (Verzeichnis-Layout, `install.sh`), [SECURITY.md](SECURITY.md) 4.3 (Agent-Unit, Härtung) und 4.10 (Release-Schlüssel), [ARCHITECTURE.md](ARCHITECTURE.md) 11 (Betrieb und Auslieferung).

## 1. Überblick

```
GitHub-Release (CI, signiert)                       Panel                          Server
──────────────────────────────    import    ───────────────────────    install.sh   ─────────────────────
zenitdeck-agent-releases-vX.tar.gz ───────▶ releases_dir/            ───────────────▶ /usr/local/bin/zenitdeck-agent
release.pub, SHA256SUMS(.sig)      prüft    ├── release.pub            prüft Signatur /etc/zenitdeck/agent.json
                                   Signatur └── agent/latest, vX/...   + Prüfsumme    /var/lib/zenitdeck/ (Identität)
```

- Das Panel **signiert nichts**. Es liefert nur Releases aus, die mit dem Release-Schlüssel der CI signiert sind (SECURITY.md 4.10).
- Solange `releases_dir` leer ist, antwortet das Panel auf `GET /install.sh` mit **503**. Nach der Panel-Installation muss deshalb zuerst ein Agent-Release importiert werden (Abschnitt 3).
- Versionen tragen das `v`-Präfix des Git-Tags, z. B. `v1.4.2`. Verzeichnisse, `agent/latest` und `--version` verwenden genau diese Schreibweise.

## 2. Fingerprint des Release-Schlüssels

Alle Prüfungen hängen am Fingerprint des Release-Schlüssels: SHA-256 über die DER-Kodierung von `release.pub`, geschrieben als `sha256:<64 hex>`.

```bash
openssl pkey -pubin -in release.pub -outform DER | sha256sum
```

Den erwarteten Wert **aus einer Quelle außerhalb des Panels** beschaffen (Release-Notes jedes Releases auf GitHub, interne Dokumentation, Ansible-Variable) und festhalten. Auf einem mit `install-panel.sh` installierten Panel steht der bei der Installation bestätigte Wert in `/etc/zenitdeck/release-key.fingerprint`. Der Wert ändert sich nur bei einer Schlüsselrotation (Abschnitt 3.4).

## 3. Agent-Releases im Panel bereitstellen

### 3.1 Import mit `zenitdeck-panel releases import`

```
zenitdeck-panel [--config FILE] releases import [--dir DIR]
        [--fingerprint sha256:HEX | --public-key FILE]
        [--rotate-key] [--replace] [--latest auto|keep|VERSION] QUELLE
zenitdeck-panel [--config FILE] releases status [--dir DIR]
```

`QUELLE` ist eines von

- dem Release-Asset `zenitdeck-agent-releases-<version>.tar.gz` (Datei),
- einer **https**-URL dieses Assets (Weiterleitungen nur auf https),
- einem bereits entpackten Verzeichnis mit `release.pub` und `agent/<version>/`.

Ablauf:

1. Tarball entpacken (nur reguläre Dateien und Verzeichnisse; absolute Pfade, `..`, Links und Gerätedateien werden abgewiesen) in ein temporäres Verzeichnis.
2. Vertrauensanker bestimmen: `--public-key`, sonst `--fingerprint` (muss zu `release.pub` der Quelle passen), sonst die bereits in `releases_dir` liegende `release.pub`. **Beim ersten Import ist `--fingerprint` oder `--public-key` Pflicht**; ohne Anker bricht der Befehl ab.
3. Für jede Version `SHA256SUMS.sig` gegen den Schlüssel prüfen, jede in `SHA256SUMS` gelistete Datei gegen ihre Prüfsumme und vorhandene `<datei>.sig` ebenfalls. Kopiert werden nur diese Dateien.
4. Erst wenn alles geprüft ist: Version in ein verstecktes Staging-Verzeichnis kopieren, Kopien erneut prüfen, per `rename` nach `agent/<version>/` verschieben, danach `release.pub` (nur beim ersten Import oder bei Rotation) und zuletzt `agent/latest` atomar ersetzen. Ein laufendes Panel sieht nie einen halb importierten Stand.

Der Import ist idempotent: Dieselbe Version ein zweites Mal zu importieren ändert nichts. Eine installierte Version mit **anderem** Inhalt wird nur mit `--replace` ersetzt. `--latest keep` lässt `agent/latest` unverändert (z. B. um eine neue Version erst mit `--version` auf einzelnen Servern zu testen); `--latest v1.4.2` setzt eine bestimmte, installierte Version.

Der Befehl braucht weder Datenbank noch Master-Key. `releases_dir` kommt aus `--dir`, sonst `ZENITDECK_RELEASES_DIR`, sonst `releases_dir` aus der Konfigurationsdatei, sonst `/var/lib/zenitdeck/releases`. Dateien werden mit `0644` (Binaries `0755`), Verzeichnisse mit `0755` angelegt; der Panel-Benutzer braucht nur Lesezugriff. `releases status` prüft alle Versionen erneut und endet mit Exit-Code 1, wenn `release.pub`, `agent/latest` oder eine Signatur fehlt bzw. nicht stimmt.

### 3.2 systemd-Installation (VM)

```bash
VERSION=v1.4.2
FP=sha256:…   # Fingerprint aus Abschnitt 2

sudo -u zenitdeck zenitdeck-panel --config /etc/zenitdeck/panel.json \
  releases import --fingerprint "$FP" \
  "https://github.com/zenit-hosting-de/zenitdeck/releases/download/$VERSION/zenitdeck-agent-releases-$VERSION.tar.gz"

sudo -u zenitdeck zenitdeck-panel --config /etc/zenitdeck/panel.json releases status
```

**Privates Repository:** Die GitHub-URL ist dann nur mit Token erreichbar, und `releases import` sendet kein Token. Das Asset deshalb über die API laden und den Dateipfad angeben (das Verzeichnis muss für `zenitdeck` lesbar sein, nicht unter `/root` oder `/home`):

```bash
read -rs GITHUB_TOKEN && export GITHUB_TOKEN
API=https://api.github.com/repos/zenit-hosting-de/zenitdeck
ID=$(curl -fsSL -H "Authorization: Bearer $GITHUB_TOKEN" "$API/releases/tags/$VERSION" |
  grep -oE '"(url|name)": *"[^"]*"' | grep -B1 "\"zenitdeck-agent-releases-$VERSION.tar.gz\"" | grep -oE '[0-9]+"$' | tr -d '"')
sudo install -d -m 0755 /var/tmp/zenitdeck-import
sudo curl -fsSL -H "Authorization: Bearer $GITHUB_TOKEN" -H "Accept: application/octet-stream" \
  -o /var/tmp/zenitdeck-import/agent-releases.tar.gz "$API/releases/assets/$ID"
sudo chmod 0644 /var/tmp/zenitdeck-import/agent-releases.tar.gz
sudo zenitdeck-panelctl releases import --fingerprint "$FP" /var/tmp/zenitdeck-import/agent-releases.tar.gz
```

Einfacher: `sudo --preserve-env=GITHUB_TOKEN zenitdeck-panel-install --version $VERSION` aktualisiert Panel und Agent-Release in einem Schritt (INSTALL.md 11).

Ohne Internetzugang des Panel-Hosts das Asset auf einem anderen Rechner laden, mit `deploy/install/verify-release.sh` prüfen (Abschnitt 7), kopieren und den Dateipfad statt der URL angeben. Wer das Panel mit `deploy/install/install-panel.sh` installiert, bekommt den ersten Import bereits dort; spätere Releases werden wie oben importiert.

### 3.3 Docker Compose und Helm

Das Panel-Image enthält `zenitdeck-panel`; der Import läuft im Container gegen das Releases-Volume:

```bash
docker compose exec panel zenitdeck-panel releases import --fingerprint "$FP" \
  "https://github.com/zenit-hosting-de/zenitdeck/releases/download/$VERSION/zenitdeck-agent-releases-$VERSION.tar.gz"
```

Für Kubernetes übernimmt der Init-Container `import-releases` des Charts das Release bei jedem Pod-Start (`releases.import.enabled=true`, `releases.import.version`, `releases.import.fingerprint`, optional `releases.import.url` für einen eigenen https-Spiegel; INSTALL.md 9). Bereits vorhandene, unveränderte Versionen werden übersprungen. Ohne Init-Container einmalig mit `kubectl exec deploy/<release>-zenitdeck -- zenitdeck-panel releases import …`; dann muss `releases_dir` ein PersistentVolume sein (`persistence.enabled=true`), sonst ist der Import nach jedem Pod-Neustart verloren.

### 3.4 Schlüsselrotation

Signiert die CI nach einer Rotation mit einem neuen Schlüssel, lehnt der Import das Release ab („release key differs from the pinned release.pub“). Nach Prüfung des neuen Fingerprints:

```bash
zenitdeck-panel releases import --rotate-key --fingerprint sha256:<neu> zenitdeck-agent-releases-v2.0.0.tar.gz
```

Ältere Versionen, die mit dem alten Schlüssel signiert sind, lassen sich danach nicht mehr verifizieren; `releases status` meldet sie als Fehler. Sie werden mit `rm -r <releases_dir>/agent/<version>` entfernt. Bereits installierte Agents laufen weiter; sie vertrauen dem in ihr Binary eingebetteten Schlüssel, bis sie auf eine mit dem neuen Schlüssel gebaute Version aktualisiert werden.

## 4. Agent installieren

### 4.1 Voraussetzungen auf dem Server

| Distribution | Mindestversion | Fehlende Pakete installieren |
| --- | --- | --- |
| Debian | 12 (bookworm) | `apt-get install -y curl openssl coreutils` |
| Ubuntu | 22.04 LTS | `apt-get install -y curl openssl coreutils` |
| RHEL, Rocky Linux, AlmaLinux, CentOS Stream, Oracle Linux | 9 | `dnf install -y curl openssl coreutils` |
| Fedora | 36 | `dnf install -y curl openssl coreutils` |
| Arch Linux | rolling | `pacman -S --needed curl openssl coreutils` |

- Architektur `amd64` (x86_64) oder `arm64` (aarch64).
- systemd als Init-System (keine Container ohne systemd, kein WSL ohne systemd).
- **OpenSSL ≥ 3.0**: Die Signaturprüfung nutzt `openssl pkeyutl -rawin` (rohes Ed25519). Debian 11, Ubuntu 20.04 und RHEL-Familie 8 haben OpenSSL 1.1 und werden abgelehnt. `--skip-distro-check` überspringt nur die Versionsprüfung der Distribution, nicht die OpenSSL-Prüfung.
- Ausgehend: HTTPS zum Panel (`public_url`, Standard 443/8080) und zum Agent-Endpunkt (8443, mTLS).
- Das Script installiert **keine Pakete** selbst. Fehlt etwas, nennt es den passenden Befehl.
- Andere Distributionen (z. B. Linux Mint mit `ID_LIKE=ubuntu`) erzeugen nur eine Warnung und werden wie die Basis-Distribution behandelt; sie sind nicht getestet.

Vorab prüfen, ohne etwas zu ändern (kein root nötig):

```bash
curl -fsSL -o install.sh https://deck.example.org/install.sh
bash install.sh --preflight
```

### 4.2 Registrierungstoken

Im Panel unter *Server → Server hinzufügen* ein Token erzeugen. Das Panel zeigt den fertigen Befehl mit `--token` und dem CA-Fingerprint `--ca` (Pinning der internen Agent-CA) sowie den geprüften Ablauf mit `release_key_fingerprint`. Tokens sind kurzlebig und nur einmal verwendbar.

### 4.3 Installation

Einzeiler (vertraut dem Panel, das `install.sh` ausliefert):

```bash
curl -fsSL https://deck.example.org/install.sh | sudo bash -s -- --token zdt_… --ca sha256:…
```

Geprüfte Installation (empfohlen, RELEASES.md „Geprüfte Installation“):

```bash
curl -fsSL -o install.sh https://deck.example.org/install.sh
bash install.sh --show-key          # muss dem Fingerprint aus Abschnitt 2 entsprechen
read -rs ZENITDECK_ENROLL_TOKEN && export ZENITDECK_ENROLL_TOKEN
sudo --preserve-env=ZENITDECK_ENROLL_TOKEN bash install.sh --ca sha256:…
unset ZENITDECK_ENROLL_TOKEN
```

Das Token steht so nur in der Umgebung und nie in einer Befehlszeile (`sudo env VAR=…` zeigt es in `/proc/<pid>/cmdline`, vgl. INSTALL.md 10.3).

Das Script

1. prüft Argumente, root, Distribution, Architektur, benötigte Befehle, OpenSSL-Version und systemd,
2. lädt `zenitdeck-agent-linux-<arch>`, `SHA256SUMS` und `SHA256SUMS.sig` ausschließlich per https (`--allow-http` nur für Testumgebungen ohne TLS),
3. prüft die Signatur gegen den eingebetteten Release-Schlüssel und die Prüfsumme des Binaries; bei einem Fehler wird die Ausgabe von OpenSSL angezeigt und nichts installiert,
4. installiert `/usr/local/bin/zenitdeck-agent` und `/etc/systemd/system/zenitdeck-agent.service` (identisch mit `deploy/systemd/zenitdeck-agent.service`), setzt auf SELinux-Systemen die Kontexte mit `restorecon`,
5. registriert den Agent (`zenitdeck-agent enroll`, Token nur in der Umgebung) und startet `zenitdeck-agent.service`.

Schlägt die Registrierung bei einer Erstinstallation fehl, entfernt das Script Binary und Unit wieder. Bei einer erneuten Registrierung (`--force`) stellt es das vorherige Binary und die vorherige Unit wieder her und startet den Agent erneut.

| Option | Wirkung |
| --- | --- |
| `--version vX.Y.Z` | bestimmte Version statt `agent_version`/`agent/latest` des Panels |
| `--force` | registrierten Host neu registrieren (neue Identität, z. B. nachdem der Server im Panel gelöscht wurde) |
| `--skip-if-enrolled` | registrierter Host: nichts ändern und mit Exit-Code 0 enden (für Ansible, cloud-init) |
| `--skip-distro-check` | ältere/unbekannte Distribution trotzdem versuchen (OpenSSL 3 vorausgesetzt) |
| `--allow-http` | Panel-URL mit `http://` zulassen (nur Tests) |

### 4.4 Erneut ausführen

Ein erneuter Aufruf des Installationsbefehls auf einem registrierten Host bricht ohne Änderung mit Fehler ab und nennt `--upgrade` bzw. `--force`. Für Automatisierung, die denselben Befehl wiederholt ausführt, `--skip-if-enrolled` anhängen.

### 4.5 Panel und Agent auf demselben Host

Agent und Panel nutzen beide `/etc/zenitdeck` und `/var/lib/zenitdeck`. Der Agent legt `/var/lib/zenitdeck` mit `0700 root` an; das Panel (Benutzer `zenitdeck`) kann dann `releases_dir` unterhalb davon nicht mehr lesen. Auf einem gemeinsamen Host `releases_dir` des Panels nach `/var/lib/zenitdeck-panel/releases` legen (`releases_dir` in `panel.json`, `StateDirectory=zenitdeck-panel/releases` und `ReadWritePaths=/var/lib/zenitdeck-panel/releases` in einem Drop-in für `zenitdeck-panel.service`) und den Import dorthin wiederholen. `install.sh --uninstall --purge` lässt ein Verzeichnis `releases` unter `/var/lib/zenitdeck` und `/etc/zenitdeck/panel.json` in jedem Fall stehen.

## 5. Agent aktualisieren

Zwei Wege, beide behalten die Identität (Schlüssel, Zertifikat, `agent.json`); ein Token ist nicht nötig. Vorher das neue Release im Panel importieren (Abschnitt 3); `agent/latest` zeigt danach auf die neue Version.

### 5.1 Selbst-Update über das Panel (empfohlen)

```bash
zenitdeck servers agent-update web-1 web-2                 # auf agent/latest
zenitdeck servers agent-update --label env=prod --version v1.4.3 --wait
zenitdeck servers agent-update web-1 --version v1.4.2 --allow-downgrade   # Downgrade, siehe unten
```

API: `UpdateService.UpdateAgents` (Rolle *operator*, auditiert als `agent.update`). Das Panel legt je Server einen Job `updates.agent` an (in `ListJobs`/`WatchJob` sichtbar, je Server höchstens einer gleichzeitig). Übersprungen und im Ergebnis begründet werden Server, die die Zielversion schon haben, nicht verbunden sind, ein Downgrade ohne `allow_downgrade` bräuchten oder kein Selbst-Update melden (Capability `self_update` fehlt: `policy.self_update` aus oder Agent zu alt). Eine unbekannte Server-ID lässt die ganze Anfrage scheitern, bevor ein Job angelegt wird.

Ablauf auf dem Server (signierte Aktion `agent_update`, ARCHITECTURE.md 11):

1. Der Agent lädt `zenitdeck-agent-linux-<arch>` und `.sig` von `<panel.enroll_url>/releases/agent/<version>/` (HTTPS mit denselben Vertrauensregeln wie bei der Registrierung; die URL baut der Agent selbst, das Panel nennt nur die Version).
2. Er prüft die Ed25519-Signatur gegen den **im laufenden Agent eingebetteten** Release-Key (ein kompromittiertes Panel kann kein eigenes Binary unterschieben), startet das neue Binary probeweise mit `version` und verlangt exakt die angeforderte Version.
3. Er sichert das laufende Binary als `/usr/local/bin/zenitdeck-agent.bak`, schreibt `/var/lib/zenitdeck/self-update.json` und stellt einen Rollback-Timer (persistente Units `/etc/systemd/system/zenitdeck-agent-rollback-<id>.{timer,service}`, Timer aktiviert mit `OnActiveSec=<confirm_timeout>`; nur wenn die Unit-Dateien nicht geschrieben werden können, ein transienter Timer per `systemd-run`), ersetzt das Binary atomar (rename), meldet das Ergebnis und beendet sich mit Exit-Code 75; systemd (`Restart=always` der Unit) startet das neue Binary.
4. Das neue Binary bestätigt das Update, sobald es sich wieder mit dem Panel verbunden hat (erstes `Welcome`): Zustandsdatei weg, Timer gestoppt, Event `agent_update_confirmed`. Der Job endet erfolgreich, wenn der Server mit der neuen Version im `Hello` zurück ist.
5. Verbindet sich das neue Binary nicht innerhalb von `self_update.confirm_timeout_seconds` (Standard 300 s), startet der Timer das alte Binary (`.bak`) mit `self-update-rollback`: es kopiert `.bak` zurück, startet die Unit neu und meldet nach dem Reconnect `agent_update_rolled_back`. Der Job endet dann mit Fehler („rolled back“). Nach Bestätigung oder Rollback werden die Rollback-Units entfernt. Der persistente Timer überlebt einen Reboot im Bestätigungsfenster (nach dem Boot beginnt die Frist neu), auch wenn das neue Binary sofort abstürzt. Startet das neue Binary mit noch unbestätigtem Update und ist kein Timer aktiv (z. B. transienter Fallback nach Reboot), stellt es ihn mit der ursprünglichen Frist (mindestens 60 s) neu. `install.sh --upgrade` und `--uninstall` brechen ein ausstehendes Selbst-Update ab (Timer, Units und `self-update.json` werden entfernt), damit kein später Rollback das neu installierte Binary überschreibt; `--uninstall` entfernt auch `zenitdeck-agent.bak`.

Ende-zu-Ende-Test auf echten systemd-Hosts (Docker, Debian 12 und Rocky 9; Update, Rollback eines defekten Releases, Rollback über einen Reboot, `install.sh --upgrade`/`--uninstall`): `make test-agent-selfupdate` (`deploy/test/agent-selfupdate-test.sh`).

Voraussetzungen und Grenzen:

- Agent läuft als systemd-Dienst (die Unit aus `install.sh` hat `Restart=always`); ohne systemd lehnt der Agent das Update ab.
- Lokale Policy `policy.self_update` (Standard bei Neuinstallationen `true`). Ein bestehender `policy`-Abschnitt ohne diesen Schlüssel lässt das Selbst-Update **aus** (wie bei allen später hinzugekommenen Fähigkeiten); einmalig `"self_update": true` setzen und den Agent neu starten. Der erste Wechsel auf eine Version mit Selbst-Update geht daher noch über `install.sh --upgrade` (5.2).
- **Downgrade**: braucht im Panel `allow_downgrade` plus frischen zweiten Faktor **und** lokal `self_update.allow_downgrade: true` in `agent.json` (Standard `false`). Als Downgrade gilt auch eine Zielversion ohne semantische Version (z. B. `nightly`), wenn der laufende Agent eine Release-Version hat; von einem Entwicklungs-Build (`dev`) aus ist nichts ein Downgrade. So kann auch ein kompromittiertes Panel keine alte, signierte, aber verwundbare Version einspielen. Ohne lokale Freigabe: Downgrade per `install.sh --upgrade --version …` auf dem Server.
- Weitere Einstellungen (`agent.json`, Abschnitt `self_update`): `binary_path` (leer = laufendes Binary), `unit` (Standard `zenitdeck-agent.service`), `download_timeout_seconds` (600), `max_binary_bytes` (128 MiB).
- Ist das Panel während der Bestätigungsfrist nicht erreichbar, wird auch ein funktionierendes neues Binary zurückgerollt (sicherer Standard); das Update danach einfach wiederholen.
- Eine unbestätigte Firewall-Änderung wird beim Neustart des Agents wie sonst auch zurückgerollt; Selbst-Updates nicht während einer Firewall-Änderung starten.

### 5.2 `install.sh --upgrade`

Für Agents ohne Selbst-Update (ältere Versionen, `policy.self_update` aus) oder wenn das Panel den Agent nicht erreicht:

```bash
curl -fsSL https://deck.example.org/install.sh | sudo bash -s -- --upgrade
# oder gezielt: … --upgrade --version v1.4.3
```

Ablauf: Signatur und Prüfsumme prüfen; ist das Binary bereits installiert, nur Unit aktualisieren und sicherstellen, dass der Dienst läuft (idempotent). Sonst altes Binary sichern, Dienst stoppen, neues Binary und Unit installieren, starten und **15 Sekunden** beobachten. Beendet sich der Agent in dieser Zeit, stellt das Script das vorherige Binary und die vorherige Unit wieder her, startet den alten Agent und endet mit Fehler (Ursache: `journalctl -u zenitdeck-agent`).

Für viele Server dasselbe Kommando per SSH/Ansible ausführen, zuerst auf einer kleinen Gruppe (z. B. mit `--version` und `releases import --latest keep`). Hinweise zu neuen Policy-Schlüsseln nach einem Update: RELEASES.md „Upgrade-Hinweise“.

Rückkehr zu einer älteren Version: `… --upgrade --version v1.4.2`, sofern diese Version noch in `releases_dir` liegt.

## 6. Agent entfernen

1. Im Panel den Server löschen. Damit wird sein Agent-Zertifikat widerrufen; ein weiterlaufender Agent kann sich nicht mehr verbinden.
2. Auf dem Server:
   ```bash
   curl -fsSL https://deck.example.org/install.sh | sudo bash -s -- --uninstall
   ```
   Stoppt und deaktiviert `zenitdeck-agent.service`, entfernt Unit und Binary, lädt systemd neu. `/etc/zenitdeck/agent.json` und die Identität in `/var/lib/zenitdeck` bleiben erhalten.
3. Vollständig entfernen:
   ```bash
   curl -fsSL https://deck.example.org/install.sh | sudo bash -s -- --uninstall --purge
   ```
   Entfernt zusätzlich `agent.json`, Identität, Schlüssel, Nonce-Cache und Caches in `/var/lib/zenitdeck`, `/run/zenitdeck`, `/var/tmp/zenitdeck-pacman-db` sowie die Drop-ins `/etc/sysctl.d/90-zenitdeck.conf`, `/etc/chrony.d/zenitdeck.conf`, `/etc/chrony/conf.d/zenitdeck.conf` und `/etc/systemd/timesyncd.conf.d/90-zenitdeck.conf`.

Bewusst **nicht** entfernt werden

- verwaltete Workloads und ihre Daten unter `/var/lib/zenitdeck/{compose,gameservers,backups,k8sprov,clustertools}` (Container, Gameserver-Units und -Benutzer laufen weiter),
- Firewall-Regeln, Benutzerkonten, installierte Pakete und Kubernetes-Knoten,
- ein `releases`-Verzeichnis und `/etc/zenitdeck/panel.json` eines Panels auf demselben Host.

Bereits angewendete Sysctl- und Zeitsynchronisations-Einstellungen gelten bis zum nächsten Neustart (bzw. `sysctl --system`, Neustart von chrony/timesyncd). Wartet eine Firewall-Änderung noch auf Bestätigung (`zenitdeck-fw-rollback-*.timer`), bricht die Deinstallation ab: erst im Panel bestätigen oder den automatischen Rollback abwarten.

Die Deinstallation ist idempotent und funktioniert auch auf einem Host, auf dem nichts (mehr) installiert ist. Ohne erreichbares Panel lassen sich dieselben Schritte manuell ausführen:

```bash
sudo systemctl disable --now zenitdeck-agent
sudo rm -f /etc/systemd/system/zenitdeck-agent.service /usr/local/bin/zenitdeck-agent
sudo systemctl daemon-reload
# optional (entspricht --purge, Workload-Verzeichnisse vorher sichern):
sudo rm -f /etc/zenitdeck/agent.json /var/lib/zenitdeck/identity.json /var/lib/zenitdeck/agent.key
```

## 7. Release-Artefakte prüfen (Panel, CLI, Tarball)

Jedes GitHub-Release enthält ein gemeinsames `SHA256SUMS` über alle Assets, die Signatur `SHA256SUMS.sig` (rohes Ed25519 mit dem Release-Schlüssel) und `release.pub`. Prüfung vor der Installation, z. B. des Panel-Binaries und der CLI:

```bash
VERSION=v1.4.2
BASE=https://github.com/zenit-hosting-de/zenitdeck/releases/download/$VERSION
for f in release.pub SHA256SUMS SHA256SUMS.sig zenitdeck-panel-linux-amd64 zenitdeck-cli-linux-amd64; do
  curl --proto '=https' -fsSLO "$BASE/$f"
done
curl --proto '=https' -fsSLO "https://raw.githubusercontent.com/zenit-hosting-de/zenitdeck/$VERSION/deploy/install/verify-release.sh"
less verify-release.sh                  # kurz, POSIX sh: lesen, bevor man ihm vertraut
sh verify-release.sh -f sha256:… zenitdeck-panel-linux-amd64 zenitdeck-cli-linux-amd64
```

`deploy/install/verify-release.sh` vergleicht den Fingerprint von `release.pub` mit dem erwarteten Wert, prüft die Signatur von `SHA256SUMS` und die Prüfsummen der angegebenen Dateien und ändert nichts. Manuell:

```bash
openssl pkey -pubin -in release.pub -outform DER | sha256sum            # = erwarteter Fingerprint
openssl pkeyutl -verify -pubin -inkey release.pub -rawin -in SHA256SUMS -sigfile SHA256SUMS.sig
sha256sum -c --ignore-missing SHA256SUMS
```

Container-Images (Panel, Cluster-Agent) werden per Digest referenziert; die Digests stehen in `zenitdeck-panel-image.txt` und `zenitdeck-cluster-agent-image.txt` (beide in `SHA256SUMS`, also durch den Release-Schlüssel abgedeckt). Bei öffentlichem Repository sind sie zusätzlich mit cosign (keyless, GitHub OIDC) signiert; bei privatem Repository entfällt die cosign-Signatur (RELEASES.md). Prüfung bei öffentlichem Repository:

```bash
cosign verify "$(cat zenitdeck-cluster-agent-image.txt)" \
  --certificate-identity-regexp '^https://github.com/zenit-hosting-de/zenitdeck/\.github/workflows/release\.yml@' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

Der Inhalt von `zenitdeck-cluster-agent-image.txt` (`ghcr.io/…/zenitdeck-cluster-agent@sha256:…`) ist der Wert für `kubernetes.cluster_agent_image` in `panel.json` (docs/cluster-agent.md).

## 8. Fehlersuche

| Meldung | Ursache und Abhilfe |
| --- | --- |
| `install.sh is unavailable …` (HTTP 503) | `releases_dir` leer oder `agent/latest` fehlt: Abschnitt 3, `zenitdeck-panel releases status`. |
| `no trusted release key` beim Import | Erster Import ohne `--fingerprint`/`--public-key`. |
| `release key mismatch` | Tarball mit anderem Schlüssel signiert als erwartet: Herkunft prüfen; nur nach geprüfter Rotation `--rotate-key`. |
| `version already installed with different content` | Gleiche Version, anderer Inhalt: Herkunft prüfen, ggf. `--replace`. |
| `OpenSSL 1.1… cannot verify Ed25519` | Distribution zu alt (Abschnitt 4.1). |
| `systemd is not running as init system` | Container/WSL ohne systemd: nicht unterstützt. |
| `curl: (60) SSL certificate problem` | Panel nutzt das interne CA-Zertifikat für die Web-Oberfläche; ein öffentlich vertrauenswürdiges Zertifikat oder einen TLS-terminierenden Reverse Proxy einrichten (Panel-Installationsanleitung). |
| `this host is already enrolled` | `--upgrade` (Binary aktualisieren) oder `--force` (neu registrieren). |
| `the upgraded agent stopped within 15s` | Neue Version startet nicht; alte Version läuft wieder. `journalctl -u zenitdeck-agent -b` prüfen. |
