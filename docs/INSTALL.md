# ZenitDeck – Panel installieren und betreiben

Diese Anleitung richtet sich an Betreiber. Sie beginnt mit dem **Schnellstart** (ein Befehl auf einer frischen VM). Danach folgen die Einzelheiten: Installation auf einer eigenen VM (systemd, empfohlen), mit Docker Compose und mit dem Helm-Chart, TLS, der erste Administrator, Backup und Wiederherstellung, Updates und die Deinstallation. Agents (Installation, Update, Entfernen, Prüfen von Release-Artefakten) beschreibt [INSTALL-AGENT.md](INSTALL-AGENT.md). Hintergründe: [ARCHITECTURE.md](ARCHITECTURE.md) 2.4 (Listener) und 11 (Betrieb und Auslieferung), [SECURITY.md](SECURITY.md) 4.7 (Master-Key), 4.9 (Audit), 4.10 (Lieferkette), [RELEASES.md](RELEASES.md) (Releases erstellen, Verzeichnis der Agent-Releases).

## Schnellstart (5 Minuten)

Voraussetzungen:

- Frische VM mit **Debian 12, Ubuntu 22.04/24.04 oder RHEL/Rocky/Alma 9** (`amd64` oder `arm64`), root-Zugang.
- Ein DNS-Name (z. B. `deck.example.org`), der auf die VM zeigt. Eingehend erreichbar: **80 und 443** (Web-Oberfläche, Let's Encrypt) und **8443** (Agents).
- Es muss ein veröffentlichtes Release geben ([RELEASES.md](RELEASES.md), „Release erstellen“).

**1. Script holen:**

```bash
curl --proto '=https' -fsSLO https://github.com/zenit-hosting-de/zenitdeck/releases/latest/download/install-panel.sh
less install-panel.sh                                  # lesen, bevor es mit root-Rechten läuft
```

Das Script ist im signierten `SHA256SUMS` jedes Releases gelistet (`verify-release.sh`, INSTALL-AGENT.md 7).

**2. Installieren** – ein Befehl:

```bash
sudo bash install-panel.sh --public-url https://deck.example.org --with-local-db --caddy
```

Das Script fragt zweimal nach:

1. **Fingerprint des Release-Schlüssels** (`sha256:…`): mit dem Fingerprint in den Release-Notes des Releases auf GitHub vergleichen und mit `yes` bestätigen. Er wird in `/etc/zenitdeck/release-key.fingerprint` festgehalten; jedes spätere Update muss mit demselben Schlüssel signiert sein. Wer den Wert vorher kennt, übergibt ihn mit `--key-fingerprint sha256:…` und wird nicht gefragt.
2. **Erster Administrator**: Benutzername, Passwort (zweimal), danach werden TOTP-URL und -Secret **einmalig** angezeigt – sofort in die Authenticator-App übernehmen.

Die Release-Notes jedes Releases enthalten denselben Befehl fertig ausgefüllt mit `--version` und `--key-fingerprint`; damit entfällt die erste Rückfrage.

Am Ende steht eine Zusammenfassung mit URL, Agent-Port, Ablageort von Secrets und Backups und den nächsten Schritten.

**3. Loslegen.** `https://deck.example.org` öffnen, anmelden, dann **Server → „Server hinzufügen“**: Die Oberfläche zeigt den Einzeiler, der den Agent auf einem Server installiert ([INSTALL-AGENT.md](INSTALL-AGENT.md) 4). **Den Master-Key `/etc/zenitdeck/master.key` jetzt offline sichern** (Abschnitt 10.1).

Was der Befehl tut:

| Schritt | Einzelheiten |
|---|---|
| Release bestimmen | neuestes Release über die GitHub-API (`--version vX.Y.Z` für ein bestimmtes); nur bei einem privaten Fork wird ein Token aus `GITHUB_TOKEN`/`ZENITDECK_GITHUB_TOKEN` gebraucht (wird nicht gespeichert). |
| Prüfen | Fingerprint von `release.pub` (Bestätigung, `--key-fingerprint` oder gepinnter Wert), Ed25519-Signatur von `SHA256SUMS`, Prüfsumme jedes Assets (Abschnitt 2) |
| `--with-local-db` | PostgreSQL 16 und TimescaleDB aus den Paketquellen der Hersteller (PGDG, Timescale; Schlüssel-Fingerprints im Script fest hinterlegt), `shared_preload_libraries`, Rolle und Datenbank mit Zufallspasswort, `CREATE EXTENSION timescaledb` vor der ersten Migration (Abschnitt 3 beschreibt dasselbe von Hand) |
| `--caddy` | Caddy aus der offiziellen Paketquelle (Debian/Ubuntu: Cloudsmith, RHEL: COPR `@caddy/caddy`) als Reverse-Proxy auf 443 mit automatischem Let's-Encrypt-Zertifikat; Port 8443 bleibt direkt am Panel (Abschnitt 5.1). Optional `--acme-email`. |
| Installieren | Systembenutzer, Binary, Units, Hilfsprogramme, `zenitdeck-panel init` (Konfiguration, Master-Key), Import des signierten Agent-Releases, Migration, Start, Healthcheck, Firewall (firewalld/ufw, falls aktiv) |
| Admin | `zenitdeck-panelctl admin create` interaktiv (`--admin-user NAME` setzt den Namen, `--no-admin` überspringt) |

Ohne `--caddy`, `--behind-proxy` oder `--tls-cert` fragt das Script, wie das Panel zu einem Zertifikat kommt. Ohne `--with-local-db` erwartet es die Datenbank-URL in `ZENITDECK_DATABASE_URL` (Abschnitt 4.1).

**Update:** `sudo zenitdeck-panel-install` – dieselben Prüfungen gegen den gepinnten Schlüssel, Backup, Migration, Neustart (Abschnitt 11).

**Docker statt systemd:** Docker mit Compose-Plugin muss installiert sein (Abschnitt 8). Dann:

```bash
sudo bash install-panel.sh --compose --public-url https://deck.example.org --caddy
```

**Ohne Rückfragen** (Automatisierung): `--key-fingerprint sha256:…` und entweder `--no-admin` oder `ZENITDECK_ADMIN_PASSWORD` in der Umgebung (Benutzername per `--admin-user NAME`, sonst `admin`); ohne Terminal bricht das Script ab, statt einem unbestätigten Schlüssel zu vertrauen (`--yes-trust-fingerprint` erzwingt es ausdrücklich).

## 1. Überblick

| Betriebsart | Wann | Abschnitt |
|---|---|---|
| **VM mit systemd** (ein Binary) | Empfohlen. Das Panel hängt nicht vom Kubernetes-Cluster ab, den es verwaltet. | 4 |
| Docker Compose (Panel + TimescaleDB) | Einzelner Docker-Host, Test- und kleine Installationen | 8 |
| Helm-Chart | Betrieb in einem **separaten** Management-Cluster (nie in einem Cluster, den das Panel selbst verwaltet) | 9 |

Ports:

| Port | Zweck | Erreichbar für |
|---|---|---|
| `8080/tcp` (`http.listen`) | Web-UI, API, Registrierung, `GET /install.sh`, `/releases/` | Browser, CLI, zu installierende Server. Hinter einem Reverse-Proxy nur `127.0.0.1`. |
| `8443/tcp` (`agent.listen`) | Agent-Gateway (mTLS) | Alle verwalteten Server und Cluster-Agents. **Nur TCP-/SNI-Passthrough**, nie TLS-terminierend. |
| `127.0.0.1:9100` (`telemetry.listen`) | Prometheus-Metriken ohne Authentifizierung | Nur lokal (Scraper auf dem Host) |

Voraussetzungen:

- Linux `amd64` oder `arm64` mit systemd. Getestet: Debian 12, Ubuntu 22.04/24.04, RHEL/Rocky/Alma 9, Fedora, Arch. OpenSSL ≥ 3.0 (Prüfung der Ed25519-Signaturen).
- PostgreSQL ≥ 16 mit der Erweiterung **TimescaleDB 2.x** (Abschnitt 3), auf derselben VM oder getrennt.
- 2 vCPU, 2 GiB RAM, 20 GiB Platte für eine kleine Installation (bis einige hundert Server); die Datenbank wächst mit Metriken (`metrics.retention_*`).
- Ein DNS-Name für das Panel (z. B. `deck.example.org`) und ein TLS-Zertifikat dafür (Abschnitt 5).

Die Werkzeuge zu dieser Anleitung liegen in `deploy/`:

| Datei | Zweck |
|---|---|
| `deploy/install/install-panel.sh` | Installation und Update auf einer VM (prüft Signatur und Prüfsummen) |
| `deploy/install/zenitdeck-panelctl` | Admin-Befehle mit Benutzer, Konfiguration und Secrets des Dienstes ausführen |
| `deploy/install/zenitdeck-panel-backup`, `…-restore` | Backup/Wiederherstellung (Datenbank + Konfiguration) |
| `deploy/install/uninstall-panel.sh` | Deinstallation |
| `deploy/systemd/zenitdeck-panel.service`, `zenitdeck-panel-backup.{service,timer}` | systemd-Units |
| `deploy/compose/compose.yaml`, `setup.sh` | Docker Compose |
| `deploy/helm/zenitdeck/` | Helm-Chart |

Die Panel-Befehle selbst (`zenitdeck-panel help`): `serve`, `migrate`, `init`, `check`, `healthcheck`, `admin create`, `audit verify`, `keys …`, `releases import|status`, `gen-master-key`, `version`.

## 2. Release-Schlüssel und Artefakte prüfen

Alle Binaries, das Deploy-Bundle und die Agent-Releases sind mit dem Release-Schlüssel der CI signiert (SECURITY.md 4.10). Der **Fingerprint des Release-Schlüssels** (`sha256:<hex>`) steht in den Release-Notes jedes Releases und ändert sich nur bei einer Schlüsselrotation. Er muss aus einer Quelle außerhalb des Downloads stammen: Release-Seite im Repository (angemeldet, über HTTPS) oder interne Dokumentation.

`install-panel.sh` behandelt ihn so:

- `--key-fingerprint sha256:…` angegeben: `release.pub` muss genau diesen Fingerprint haben.
- Sonst bei einer bestehenden Installation: der bei der ersten Installation gepinnte Wert (`/etc/zenitdeck/release-key.fingerprint`, bei Compose `release-key.fingerprint` im Compose-Verzeichnis, sonst `release.pub` in `releases_dir`). Ein anderer Schlüssel bricht ab.
- Sonst (erste Installation): Das Script zeigt den Fingerprint und verlangt die Eingabe `yes` nach dem Vergleich mit den Release-Notes (Trust on first use). Ohne Terminal bricht es ab, außer mit `--yes-trust-fingerprint`.

Für `releases import --fingerprint` (manuelle Imports) denselben Wert verwenden; `cat /etc/zenitdeck/release-key.fingerprint` zeigt ihn.

Manuelle Prüfung (z. B. für eine Installation ohne Script):

```bash
VERSION=v1.4.2
BASE=https://github.com/zenit-hosting-de/zenitdeck/releases/download/$VERSION
for f in release.pub SHA256SUMS SHA256SUMS.sig zenitdeck-panel-linux-amd64 zenitdeck-panel-deploy-$VERSION.tar.gz; do
  curl --proto '=https' -fsSLO "$BASE/$f"
done
openssl pkey -pubin -in release.pub -outform DER | sha256sum     # muss dem notierten Fingerprint entsprechen
openssl pkeyutl -verify -pubin -inkey release.pub -rawin -in SHA256SUMS -sigfile SHA256SUMS.sig
sha256sum -c --ignore-missing SHA256SUMS
```

`deploy/install/verify-release.sh` fasst diese Schritte zusammen (INSTALL-AGENT.md 7); es prüft den Fingerprint strikt als 64 Hex-Zeichen (groß oder klein, nach Kleinschreibung normiert) und ruft `sha256sum -- "$path"` mit Options-Trenner auf. Das Panel-Image wird per Digest referenziert; der Digest steht in `zenitdeck-panel-image.txt` (in `SHA256SUMS`). Bei öffentlichem Repository ist es zusätzlich mit cosign signiert.

## 3. PostgreSQL und TimescaleDB vorbereiten

`install-panel.sh --with-local-db` erledigt diesen Abschnitt auf Debian 12, Ubuntu 22.04/24.04 und der RHEL-9-Familie vollständig (Datenbank auf derselben VM, Verbindung über `127.0.0.1` mit Zufallspasswort in `/etc/zenitdeck/panel.env`). Die folgenden Schritte gelten für eine getrennte Datenbank, andere Distributionen oder die Einrichtung von Hand.

Das Panel braucht PostgreSQL ≥ 16. Ohne TimescaleDB läuft es weiter, speichert Metriken dann aber in normalen Tabellen (keine Kompression, keine Aufbewahrung der 1m/1h-Aggregate). **Wichtig:** Die Erweiterung muss vor dem ersten Start des Panels in der Datenbank angelegt sein. Die Migrationen entscheiden beim ersten Lauf, ob Hypertables oder normale Tabellen angelegt werden; eine nachträgliche Umstellung gibt es nicht.

### 3.1 Pakete

Paketquellen nur mit signierten Schlüsseln einbinden (keine `curl | sh`-Installer). Den Schlüssel herunterladen, seinen Fingerprint mit dem auf der Herstellerseite veröffentlichten vergleichen und dann erst eintragen.

Debian 12 / Ubuntu 22.04+ (Repository der PostgreSQL-Entwickler und von Timescale):

```bash
sudo apt-get install -y curl gnupg ca-certificates lsb-release
curl -fsSL https://www.postgresql.org/media/keys/ACCC4CF8.asc -o /tmp/pgdg.asc
gpg --show-keys /tmp/pgdg.asc            # Fingerprint prüfen
sudo gpg --dearmor -o /usr/share/keyrings/pgdg.gpg /tmp/pgdg.asc
echo "deb [signed-by=/usr/share/keyrings/pgdg.gpg] https://apt.postgresql.org/pub/repos/apt $(lsb_release -cs)-pgdg main" \
  | sudo tee /etc/apt/sources.list.d/pgdg.list

curl -fsSL https://packagecloud.io/timescale/timescaledb/gpgkey -o /tmp/timescale.asc
gpg --show-keys /tmp/timescale.asc       # Fingerprint prüfen
sudo gpg --dearmor -o /usr/share/keyrings/timescaledb.gpg /tmp/timescale.asc
# Debian: .../timescaledb/debian/, Ubuntu: .../timescaledb/ubuntu/
echo "deb [signed-by=/usr/share/keyrings/timescaledb.gpg] https://packagecloud.io/timescale/timescaledb/$(. /etc/os-release; echo "$ID")/ $(lsb_release -cs) main" \
  | sudo tee /etc/apt/sources.list.d/timescaledb.list

sudo apt-get update
sudo apt-get install -y postgresql-16 timescaledb-2-postgresql-16 timescaledb-tools
```

RHEL/Rocky/Alma 9: Paketquelle der PostgreSQL-Entwickler (`pgdg-redhat-repo`), `sudo dnf -qy module disable postgresql`, dann `postgresql16-server`; TimescaleDB aus `https://packagecloud.io/timescale/timescaledb/el/9/$basearch` (Paket `timescaledb-2-postgresql-16`). Hinweis: `install-panel.sh --with-local-db` setzt für PGDG `gpgcheck=1` und `repo_gpgcheck=1`, für das TimescaleDB-Repository auf packagecloud hingegen `gpgcheck=0` und `repo_gpgcheck=1` (Metadaten-Signatur wird gegen den per Fingerprint geprüften und importierten Schlüssel verifiziert, einzelne RPM-Pakete werden dort derzeit nicht per `gpgcheck` geprüft; `deploy/install/install-panel.sh`). Bei manueller Einrichtung denselben Schlüssel-Fingerprint prüfen und mindestens `repo_gpgcheck=1` (oder `gpgcheck=1`, sofern die bezogenen RPMs signiert sind) verwenden. Initialisieren mit `sudo /usr/pgsql-16/bin/postgresql-16-setup initdb`.

Arch: `sudo pacman -S postgresql timescaledb` (aktuelle PostgreSQL-Hauptversion, ≥ 16 genügt), danach `initdb` laut Arch-Wiki.

**Datenbank auf einem anderen Server:** Auf der Panel-VM wird trotzdem der PostgreSQL-Client gebraucht (`pg_dump`/`psql` für `zenitdeck-panel-backup`, `-restore` und das Backup vor `install-panel.sh --upgrade`), und zwar mindestens in der Hauptversion des Servers. Debian 12 liefert nur `pg_dump` 15, das einen 16er-Server ablehnt (`server version mismatch`). Deshalb dieselbe PGDG-Paketquelle wie oben einbinden und nur den Client installieren: `sudo apt-get install -y postgresql-client-16` (RHEL-Familie: `postgresql16`, Arch: `postgresql-libs` reicht nicht, Paket `postgresql`). `install-panel.sh` warnt, wenn `pg_dump` fehlt oder älter als 16 ist.

### 3.2 Konfiguration

```bash
sudo timescaledb-tune --quiet --yes        # setzt shared_preload_libraries = 'timescaledb' und Speicherwerte
sudo systemctl restart postgresql
```

Ohne `timescaledb-tune`: in `postgresql.conf` `shared_preload_libraries = 'timescaledb'` eintragen und neu starten.

### 3.3 Rollen und Datenbank

Empfohlen sind zwei Rollen: `zenitdeck` besitzt Datenbank und Schema und wendet nur die Migrationen an, `zenitdeck_app` ist die Laufzeitrolle des Panels mit reinen DML-Rechten (`SELECT`, `INSERT`, `UPDATE`, `DELETE`, Sequenzen). Eine SQL-Injection oder ein kompromittierter Panel-Prozess kann damit keine Tabellen anlegen, ändern, leeren oder löschen und die Trigger des Audit-Logs nicht entfernen. `install-panel.sh --with-local-db` (Abschnitt 4.1) und `setup.sh` (Docker Compose, Abschnitt 8) richten das bei Neuinstallationen so ein.

Als Superuser (`sudo -u postgres psql`):

```sql
CREATE ROLE zenitdeck LOGIN PASSWORD '…';          -- Eigentümer/Migrationen; langes Zufallspasswort, z. B. openssl rand -hex 32
CREATE ROLE zenitdeck_app LOGIN PASSWORD '…';      -- Laufzeitrolle des Panels (eigenes Zufallspasswort)
CREATE DATABASE zenitdeck OWNER zenitdeck;
REVOKE ALL ON DATABASE zenitdeck FROM PUBLIC;
GRANT CONNECT ON DATABASE zenitdeck TO zenitdeck_app;
\c zenitdeck
CREATE EXTENSION IF NOT EXISTS timescaledb;         -- vor dem ersten Start des Panels!
```

- `ZENITDECK_DATABASE_URL` nennt `zenitdeck_app` (in `/etc/zenitdeck/panel.env`, liest der Dienst).
- `ZENITDECK_MIGRATION_DATABASE_URL` nennt `zenitdeck` (in `/etc/zenitdeck/migrate.env`, `root:root 0600`). Nur `zenitdeck-panelctl migrate|check` und `zenitdeck-panel-backup`/`-restore` lesen diese Datei, der Panel-Dienst nicht. `zenitdeck-panel init` schreibt sie, wenn die Variable gesetzt ist.
- Das Passwort des Eigentümers ist für den Benutzer `zenitdeck` nie lesbar, auch nicht während einer Migration: `zenitdeck-panelctl migrate|check` startet `zenitdeck-panel … --run-as zenitdeck` als root (Capability-Bounding-Set nur `CAP_SETUID CAP_SETGID`). Das Programm liest `migrate.env` selbst, wechselt vor jedem weiteren Schritt zu `zenitdeck` und bleibt „non-dumpable“: Die URL steht weder in der Prozessumgebung noch in argv oder den Unit-Eigenschaften (`systemctl show`), und ein kompromittierter Panel-Prozess (gleiche UID) kann sie nicht aus `/proc/<pid>/environ` oder dem Speicher lesen. `migrate.env` muss `root` gehören und darf für Gruppe und andere keine Rechte haben, sonst brechen `migrate` und `check` mit einem Fehler ab. Die Variable gehört nie in `panel.env` (für `zenitdeck` lesbar); `check` warnt in diesem Fall.
- `zenitdeck-panel migrate` verbindet sich mit der Migrationsrolle, wendet die Migrationen und die TimescaleDB-Richtlinien (Retention, Kompression; nur der Eigentümer darf sie ändern) an und gibt danach der Laufzeitrolle ihre Rechte (`GRANT … ON ALL TABLES/SEQUENCES`, Standardrechte für neue Objekte; `goose_db_version` nur lesend; nie `TRUNCATE`). Der Befehl ist idempotent. `install-panel.sh` ruft ihn bei Installation und Update vor dem Start auf.
- Unter Docker Compose (Abschnitt 8) läuft `zenitdeck-panel migrate` in einem eigenen Einmal-Dienst `migrate`, der `migrate.env` liest; der `panel`-Container erhält nur `panel.env` (`ZENITDECK_DATABASE_URL`) und kennt die URL des Eigentümers nicht. Im Helm-Chart (Abschnitt 9) gilt dasselbe mit `migrations.enabled=true` und `migrationExistingSecret` (bzw. `existingSecret.migrationDatabaseUrlKey`). Wird `ZENITDECK_MIGRATION_DATABASE_URL` dennoch direkt beim Start von `serve` gesetzt, migriert `serve` zuerst mit der Migrationsrolle und läuft dann mit der Laufzeitrolle (der Prozess kennt dann beide Passwörter; die Trennung schützt dort nur vor SQL-Injection, nicht vor einem kompromittierten Panel-Prozess).
- Die Hintergrundjobs von TimescaleDB (Continuous Aggregates, Retention, Kompression) laufen als Eigentümer `zenitdeck`; neue Chunks gehören ebenfalls ihm, auch wenn die Laufzeitrolle die Zeilen schreibt.
- Werden Metrik-Aufbewahrungszeiten (`metrics.*`) geändert, braucht das die Migrationsrolle: erst `zenitdeck-panelctl migrate`, dann `systemctl restart zenitdeck-panel`. Ohne diesen Schritt bricht der Start mit `permission denied`/`must be owner` und einem Hinweis ab.

`zenitdeck-panel check` (Abschnitt 6) prüft beide Rollen: Die Laufzeitrolle darf kein Superuser sein, keine Tabellen besitzen, nicht Mitglied der Eigentümerrolle sein (`GRANT zenitdeck TO zenitdeck_app` hebt die Trennung auf) und im Schema nichts anlegen dürfen; fehlende Rechte meldet es mit dem Hinweis auf `migrate`.

**Eine Rolle (bisheriges Verhalten):** Ohne `ZENITDECK_MIGRATION_DATABASE_URL` besitzt die Rolle aus `ZENITDECK_DATABASE_URL` Datenbank und Tabellen und migriert bei jedem Start selbst. Bestehende Installationen laufen unverändert so weiter. Umstellung einer bestehenden Installation (Eigentümer bleibt `zenitdeck`):

```bash
sudo -u postgres psql -c "CREATE ROLE zenitdeck_app LOGIN" \
  -c "REVOKE ALL ON DATABASE zenitdeck FROM PUBLIC" -c "GRANT CONNECT ON DATABASE zenitdeck TO zenitdeck_app"
sudo -u postgres psql -c '\password zenitdeck_app'      # Passwort ohne Echo setzen (nicht in der Prozessliste)
# migrate.env (root:root 0600) mit der bisherigen URL als ZENITDECK_MIGRATION_DATABASE_URL anlegen:
sudo sh -c 'umask 077; sed -n "s/^ZENITDECK_DATABASE_URL=/ZENITDECK_MIGRATION_DATABASE_URL=/p" /etc/zenitdeck/panel.env > /etc/zenitdeck/migrate.env'
# in /etc/zenitdeck/panel.env ZENITDECK_DATABASE_URL auf zenitdeck_app (neues Passwort) umstellen, dann:
sudo zenitdeck-panelctl migrate && sudo zenitdeck-panelctl check && sudo systemctl restart zenitdeck-panel
```

Die Manipulationserkennung des Audit-Logs beruht zusätzlich auf der Hash-Kette (`audit verify`), nicht nur auf Rechten der Rolle (SECURITY.md 4.9).

Verbindung (`ZENITDECK_DATABASE_URL`):

- Datenbank auf derselben VM: Unix-Socket ohne Passwort, `postgres:///zenitdeck?host=/run/postgresql` (in `pg_hba.conf` `local zenitdeck zenitdeck peer`; der Systembenutzer `zenitdeck` entspricht der Rolle). Mit getrennten Rollen braucht die Laufzeitrolle eine Zuordnung (`pg_ident.conf`, `zenitdeck` → `zenitdeck_app`) oder ein Passwort; `install-panel.sh --with-local-db` nutzt Passwörter über `127.0.0.1`.
- Getrennter Datenbankserver: TLS mit Prüfung des Servers, `postgres://zenitdeck:PASSWORT@db.example.org:5432/zenitdeck?sslmode=verify-full&sslrootcert=/etc/zenitdeck/db-ca.pem` und in `pg_hba.conf` nur `hostssl … scram-sha-256` für die Panel-Adresse. Sonderzeichen im Passwort URL-kodieren.

`zenitdeck-panel check` (Abschnitt 6) zeigt PostgreSQL-Version, TimescaleDB und Schema-Version an.

## 4. Installation auf einer VM (systemd)

### 4.1 Mit `install-panel.sh`

Das Script liegt im Repository und im Deploy-Bundle jedes Releases; nach der Installation zusätzlich als `/usr/local/sbin/zenitdeck-panel-install` (aus dem geprüften Bundle, für Updates). Es bestimmt das Release, prüft Fingerprint, Signatur und Prüfsummen, legt Benutzer, Verzeichnisse und Units an, erzeugt Konfiguration und Master-Key (`zenitdeck-panel init`), importiert das signierte Agent-Release, migriert die Datenbank, startet den Dienst und legt den ersten Administrator an. Erneut ausgeführt ändert es nichts an bestehender Konfiguration und aktualisiert nur auf ein neueres Release. Herunterladen wie im Schnellstart.

Mit einer bestehenden Datenbank (Abschnitt 3) kommt die URL aus der Umgebung, nicht von der Kommandozeile (Prozessliste, Shell-Historie):

```bash
read -rs ZENITDECK_DATABASE_URL && export ZENITDECK_DATABASE_URL
sudo --preserve-env=ZENITDECK_DATABASE_URL bash install-panel.sh \
  --public-url https://deck.example.org --caddy
unset ZENITDECK_DATABASE_URL
```

Die URL steht so nur in der Umgebung und nie in einer Befehlszeile (`sudo env VAR=…` zeigt sie in `/proc/<pid>/cmdline`, vgl. Abschnitt 10.3). Mit getrennten Rollen (Abschnitt 3.3) zusätzlich `ZENITDECK_MIGRATION_DATABASE_URL` (Eigentümer) auf dieselbe Weise einlesen, exportieren und mit `--preserve-env=ZENITDECK_DATABASE_URL,ZENITDECK_MIGRATION_DATABASE_URL` übergeben (anschließend `unset ZENITDECK_MIGRATION_DATABASE_URL`); das Script schreibt sie atomar nach `/etc/zenitdeck/migrate.env` (`root:root 0600`), sofern die Datei noch fehlt. Sowohl `migrate.env` (`0600`) als auch `panel.env` (`0640`) erzeugt `install-panel.sh` mit `umask 077` in derselben Subshell wie die Dateiumleitung (kein lesbares Zeitfenster vor `chmod`, temporäre Datei wird bei Fehlern gelöscht); das Agent-Tarball wird beim Import über ein separates temporäres Import-Verzeichnis bereitgestellt, sodass `$work` auf `0700 root:root` bleibt.

| Option | Wirkung |
|---|---|
| `--public-url URL` | öffentliche HTTPS-Adresse (nur bei der ersten Installation) |
| `--version vX.Y.Z` | bestimmtes Release statt des neuesten |
| `--key-fingerprint sha256:…` | erwarteter Release-Schlüssel (Abschnitt 2); ohne: gepinnter Wert bzw. Rückfrage |
| `--yes-trust-fingerprint` | ersten Schlüssel ohne Rückfrage annehmen (nur wenn der Kanal anderweitig gesichert ist) |
| `--with-local-db` | PostgreSQL 16 + TimescaleDB auf der VM einrichten (Abschnitt 3); Neuinstallationen bekommen die Rollen `zenitdeck` (Eigentümer, `migrate.env`) und `zenitdeck_app` (Laufzeit, `panel.env`) mit Zufallspasswörtern (Abschnitt 3.3) |
| `--caddy [--acme-email ADRESSE]` | Caddy als Reverse-Proxy mit Let's Encrypt (Abschnitt 5.1) |
| `--behind-proxy` | eigener Reverse-Proxy auf derselben VM, Panel auf `127.0.0.1:8080` (Abschnitt 5.1) |
| `--tls-cert F --tls-key F` | eigenes Zertifikat (Abschnitt 5.2; beide Dateien müssen für `zenitdeck` lesbar sein, sonst bricht das Script vor dem Start ab) |
| `--admin-user NAME`, `--no-admin` | Name des ersten Administrators bzw. keinen anlegen |
| `--compose [--compose-dir DIR]` | Docker Compose statt systemd (Abschnitt 8) |
| `--from-dir DIR`, `--base-url URL` | bereits heruntergeladene Assets (offline) bzw. eigener HTTPS-Spiegel |
| `--repo OWNER/NAME` | anderes GitHub-Repository (Fork, Spiegel) |
| `--skip-backup`, `--no-start` | kein Backup vor einem Update bzw. nur installieren, nicht starten |

Ohne Datenbank-URL und ohne `--with-local-db` bleibt der Dienst gestoppt und das Script nennt die nächsten Schritte. Danach den Master-Key sichern (Abschnitt 10.1).

### 4.2 Manuell

```bash
# 1. Binary prüfen (Abschnitt 2) und installieren
sudo install -m 0755 zenitdeck-panel-linux-amd64 /usr/local/bin/zenitdeck-panel

# 2. Systembenutzer
sudo groupadd --system zenitdeck
sudo useradd --system --gid zenitdeck --home-dir /var/lib/zenitdeck --no-create-home \
  --shell "$(command -v nologin)" zenitdeck

# 3. Konfiguration, Master-Key, Releases-Verzeichnis (bestehende Dateien bleiben unverändert)
read -rs ZENITDECK_DATABASE_URL && export ZENITDECK_DATABASE_URL
sudo --preserve-env=ZENITDECK_DATABASE_URL zenitdeck-panel --config /etc/zenitdeck/panel.json \
  init --public-url https://deck.example.org --behind-proxy --group zenitdeck --user zenitdeck
unset ZENITDECK_DATABASE_URL

# 4. Units und Hilfsprogramme aus dem Deploy-Bundle (zenitdeck-panel-deploy-<version>.tar.gz)
sudo install -m 0644 systemd/zenitdeck-panel.service systemd/zenitdeck-panel-backup.service \
  systemd/zenitdeck-panel-backup.timer /etc/systemd/system/
sudo install -m 0755 install/zenitdeck-panelctl install/zenitdeck-panel-backup install/zenitdeck-panel-restore /usr/local/sbin/
sudo systemctl daemon-reload

# 5. Agent-Release importieren (INSTALL-AGENT.md 3), prüfen, starten. Die URL funktioniert nur bei einem
#    öffentlichen Repository; sonst das Asset mit Token laden und den Dateipfad angeben (INSTALL-AGENT.md 3.2).
sudo zenitdeck-panelctl releases import --fingerprint "$FP" \
  "https://github.com/zenit-hosting-de/zenitdeck/releases/download/$VERSION/zenitdeck-agent-releases-$VERSION.tar.gz"
sudo zenitdeck-panelctl check
sudo systemctl enable --now zenitdeck-panel zenitdeck-panel-backup.timer
```

`init` schreibt nur die einsatzspezifischen Werte; alle anderen Schlüssel haben Standardwerte (vollständige Referenz: `deploy/config/panel.example.json`). Weitere Optionen: `--http-listen`, `--agent-listen`, `--agent-endpoint host:port` (wenn Agents einen anderen Namen/Port erreichen als die Web-Oberfläche), `--trusted-proxy CIDR`, `--releases-dir`, `--env-file`, `--master-key-file`.

### 4.3 Verzeichnisse und Rechte

| Pfad | Besitzer, Modus | Inhalt |
|---|---|---|
| `/usr/local/bin/zenitdeck-panel` | `root:root 0755` | Panel-Binary (Frontend eingebettet) |
| `/etc/zenitdeck/` | `root:zenitdeck 0750` | Konfiguration |
| `/etc/zenitdeck/panel.json` | `root:zenitdeck 0640` | Konfiguration ohne Secrets |
| `/etc/zenitdeck/panel.env` | `root:zenitdeck 0640` | `ZENITDECK_DATABASE_URL` (EnvironmentFile) |
| `/etc/zenitdeck/migrate.env` | `root:root 0600` | `ZENITDECK_MIGRATION_DATABASE_URL` des Schema-Eigentümers (optional, Abschnitt 3.3; nur `zenitdeck-panelctl migrate\|check` und Backup) |
| `/etc/zenitdeck/master.key` | `root:zenitdeck 0640` | Master-Key (KEK), `secrets.master_key_file` |
| `/etc/zenitdeck/release-key.fingerprint` | `root:root 0644` | gepinnter Release-Schlüssel für Updates (Abschnitt 2) |
| `/etc/zenitdeck/tls/` | `root:zenitdeck 0750` | eigenes Zertifikat (optional) |
| `/var/lib/zenitdeck/releases/` | `zenitdeck:zenitdeck 0750` | signierte Agent-Releases (`releases_dir`) |
| `/var/backups/zenitdeck/` | `root:root 0700` | Backups (Abschnitt 10) |
| `/usr/local/sbin/zenitdeck-panel-install` | `root:root 0755` | `install-panel.sh` aus dem geprüften Release (Updates) |

Der Dienst läuft als `zenitdeck` mit `ProtectSystem=strict`, `NoNewPrivileges`, privatem `/tmp` und Systemaufruf-Filter (Unit-Datei). Er kann die Konfiguration und den Master-Key nur lesen. `zenitdeck-panel check` meldet Secret-Dateien, die für alle lesbar oder für die Gruppe schreibbar sind, als Fehler.

Der Master-Key steht in einer eigenen Datei statt in `panel.env`, damit er nicht in der Prozessumgebung liegt. `ZENITDECK_MASTER_KEY` in der Umgebung funktioniert weiterhin (z. B. Kubernetes), `check` warnt dann.

### 4.4 Admin-Befehle ausführen

Befehle wie `migrate`, `admin create`, `audit verify`, `keys …` brauchen die Datenbank-URL aus `panel.env` und den Master-Key. `zenitdeck-panelctl` führt sie über `systemd-run` als Benutzer `zenitdeck` mit demselben EnvironmentFile aus wie der Dienst, ohne die Secrets in eine Shell zu laden (`migrate` und `check` starten als root und wechseln nach dem Lesen von `migrate.env` zu `zenitdeck`, Abschnitt 3.3). Für `admin create` ohne Terminal wird `ZENITDECK_ADMIN_PASSWORD` über eine Pipe übergeben (`admin create --password-stdin`), nicht als Umgebungsvariable der Unit:

```bash
sudo zenitdeck-panelctl check
sudo zenitdeck-panelctl audit verify
sudo zenitdeck-panelctl keys show
```

Dateien, die als Argument übergeben werden (z. B. ein Release-Tarball), müssen für `zenitdeck` lesbar sein und dürfen nicht unter `/root` oder `/home` liegen.

### 4.5 Panel und Agent auf demselben Host

Ein Node-Agent auf der Panel-VM legt seinen privaten Schlüssel in `/var/lib/zenitdeck` ab und setzt das Verzeichnis auf `0700 root`. Der Panel-Dienst kann dann `releases_dir` nicht mehr lesen. Für diesen Fall `releases_dir` auf `/var/lib/zenitdeck-panel/releases` setzen (`init --releases-dir` oder `panel.json`) und per `systemctl edit zenitdeck-panel` überschreiben:

```ini
[Service]
StateDirectory=
StateDirectory=zenitdeck-panel/releases
ReadWritePaths=
ReadWritePaths=/var/lib/zenitdeck-panel/releases
```

## 5. TLS

Browser, die CLI und der `install.sh`-Einzeiler (`curl … | sudo bash`) brauchen auf Port 8080/443 ein Zertifikat, dem sie vertrauen. Port 8443 (Agents) verwendet immer die interne CA des Panels; dort darf nichts terminieren. Das Panel bringt **keinen eingebauten ACME-Client** mit; Zertifikate kommen von einem Reverse-Proxy oder einem externen ACME-Client.

### 5.1 Reverse-Proxy (empfohlen)

Das Panel lauscht mit `init --behind-proxy` nur auf `127.0.0.1:8080` und spricht dort HTTP (`http.insecure: true`, `http.trusted_proxies`: Loopback). Der Proxy terminiert TLS auf 443, holt das Zertifikat per ACME und leitet weiter. Anforderungen: WebSocket-Upgrades (`/ws/…`, `/k8s/clusters/`), lange Leerlaufzeiten (Terminal, Exec, Streams: ≥ 1 h), Request-Größe ≥ 16 MiB (`kubernetes.proxy_max_request_bytes`), `X-Forwarded-For` setzen. `public_url` ist die HTTPS-Adresse des Proxys.

`install-panel.sh --caddy` richtet genau das ein: Caddy aus der offiziellen Paketquelle (Signaturschlüssel per Fingerprint geprüft), `/etc/caddy/Caddyfile` wie unten mit dem Namen aus `--public-url`, Panel mit `--behind-proxy`. Das Script ersetzt nur eine Caddyfile, die noch dem Paket-Standard entspricht oder von ihm stammt (Kommentar `Managed by zenitdeck install-panel.sh`); eine eigene Caddyfile bleibt unangetastet und das Script bricht mit einem Hinweis ab. Let's Encrypt braucht einen öffentlichen DNS-Eintrag und erreichbare Ports 80/443; Zustand: `journalctl -u caddy`.

Caddy von Hand (`/etc/caddy/Caddyfile`, Zertifikat automatisch per ACME):

```
deck.example.org {
	request_body {
		max_size 16MB
	}
	reverse_proxy 127.0.0.1:8080 {
		flush_interval -1
		transport http {
			read_timeout 1h
			write_timeout 1h
		}
	}
}
```

nginx (Zertifikat z. B. per certbot):

```nginx
map $http_upgrade $connection_upgrade { default upgrade; '' close; }
server {
    listen 443 ssl;
    listen [::]:443 ssl;
    http2 on;
    server_name deck.example.org;
    ssl_certificate     /etc/letsencrypt/live/deck.example.org/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/deck.example.org/privkey.pem;
    client_max_body_size 16m;
    location / {
        proxy_pass http://127.0.0.1:8080;
        proxy_http_version 1.1;
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto https;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection $connection_upgrade;
        proxy_read_timeout 3600s;
        proxy_send_timeout 3600s;
        proxy_buffering off;
    }
}
```

Port 8443 bleibt direkt am Panel. Soll auch er über den Proxy-Host laufen, nur als TCP-Passthrough (nginx `stream { server { listen 8443; proxy_pass 127.0.0.1:8443; } }`, dann `agent.listen` auf `127.0.0.1:8443`).

### 5.2 Eigenes Zertifikat im Panel

`init --tls-cert … --tls-key …` bzw. `http.tls_cert_file`/`http.tls_key_file`. Das Panel lädt erneuerte Dateien ohne Neustart (`http.tls_reload_interval`, Standard 1 min). Mit certbot:

Der private Schlüssel von certbot (`/etc/letsencrypt/live/…/privkey.pem`, `root:root 0600`) ist für den Dienstbenutzer nicht lesbar. Deshalb eine Kopie unter `/etc/zenitdeck/tls` ablegen, die ein Deploy-Hook bei jeder Erneuerung aktualisiert. Die Gruppe `zenitdeck` vorher anlegen; `install-panel.sh` verwendet eine vorhandene Gruppe. (`zenitdeck-panel check` prüft `http.tls_key_file` bewusst per `os.Stat`, folgt also Symlinks wie unter `/etc/letsencrypt/live/` und bewertet die Rechte der Zieldatei.)

```bash
sudo certbot certonly --standalone -d deck.example.org     # Port 80 muss erreichbar sein
getent group zenitdeck >/dev/null || sudo groupadd --system zenitdeck
sudo install -d -m 0750 -o root -g zenitdeck /etc/zenitdeck /etc/zenitdeck/tls
sudo install -d -m 0755 /etc/letsencrypt/renewal-hooks/deploy
sudo tee /etc/letsencrypt/renewal-hooks/deploy/zenitdeck >/dev/null <<'EOF'
#!/bin/sh
set -eu
case "$RENEWED_LINEAGE" in */deck.example.org) ;; *) exit 0 ;; esac
install -m 0644 -o root -g zenitdeck "$RENEWED_LINEAGE/fullchain.pem" /etc/zenitdeck/tls/fullchain.pem
install -m 0640 -o root -g zenitdeck "$RENEWED_LINEAGE/privkey.pem"   /etc/zenitdeck/tls/privkey.pem
EOF
sudo chmod 0755 /etc/letsencrypt/renewal-hooks/deploy/zenitdeck
sudo env RENEWED_LINEAGE=/etc/letsencrypt/live/deck.example.org /etc/letsencrypt/renewal-hooks/deploy/zenitdeck   # erste Kopie
```

Danach `install-panel.sh … --tls-cert /etc/zenitdeck/tls/fullchain.pem --tls-key /etc/zenitdeck/tls/privkey.pem`.

Port 443 statt 8080 (`http.listen ":443"`) braucht `CAP_NET_BIND_SERVICE`, per `systemctl edit zenitdeck-panel`:

```ini
[Service]
CapabilityBoundingSet=CAP_NET_BIND_SERVICE
AmbientCapabilities=CAP_NET_BIND_SERVICE
PrivateUsers=no
```

Alternativ 8080 lassen und 443 per Firewall-Weiterleitung (`nft`/`firewalld`) auf 8080 lenken.

### 5.3 Zertifikat der internen CA (nur Test)

Ohne Zertifikat und ohne Proxy liefert das Panel auf 8080 ein Zertifikat seiner internen CA aus. Browser warnen, `curl` und damit der `install.sh`-Einzeiler brechen ab. Für Tests die CA-Datei exportieren und `curl --cacert` bzw. die Trust-Stores der Clients verwenden; `zenitdeck-panel check` warnt in diesem Modus.

### 5.4 Firewall

Eingehend nur 443 (bzw. 8080) und 8443 öffnen; 9100 und die Datenbank nicht. Beispiel nftables-Ausschnitt: `tcp dport { 443, 8443 } accept`. Die Datenbank auf einem getrennten Server nur für die Panel-Adresse freigeben.

## 6. Prüfen: `zenitdeck-panel check`

```bash
sudo zenitdeck-panelctl check            # VM
docker compose exec panel zenitdeck-panel check
```

Geprüft werden: Rechte von `panel.json`, `panel.env`, `migrate.env` und Master-Key (mit `O_NOFOLLOW|O_NONBLOCK`, Symlinks und Nicht-reguläre Dateien wie FIFOs werden abgelehnt; Ausnahme ist `http.tls_key_file`, das für certbot per `os.Stat` auf das Ziel geprüft wird), gültiger Master-Key, TLS-Modus, Zertifikat (Name, Ablauf < 14 Tage), Agent-Releases (`install.sh` lieferbar), PostgreSQL-Version, TimescaleDB-Erweiterung, Schema-Version gegenüber dem Binary. Diagnose- und Fehlermeldungen von `panel/internal/setup` schwärzen erkannte Zugangsdaten (`scrub.go`). Der Befehl schreibt nichts. Exit-Code 1 bei Fehlern; Warnungen (`warn`) brechen nicht ab. `--skip-db` lässt die Datenbank aus.

`zenitdeck-panel healthcheck` fragt `GET /healthz` des lokalen Listeners ab (200 = Datenbank erreichbar) und dient als Container-Healthcheck.

## 7. Erster Administrator

Es gibt **keinen Standardbenutzer und kein Standardpasswort**. Den ersten Administrator legt ein Befehl an, der direkten Zugriff auf Datenbank und Master-Key braucht (also nur der Betreiber des Hosts). `install-panel.sh` ruft ihn am Ende der ersten Installation interaktiv auf (Benutzername wird abgefragt; `--admin-user`, `--no-admin`). Von Hand:

```bash
sudo zenitdeck-panelctl admin create --username alice --role admin --display-name "Alice"
docker compose exec panel zenitdeck-panel admin create --username alice --role admin
kubectl -n zenitdeck exec -it deploy/zenitdeck -- zenitdeck-panel admin create --username alice --role admin
```

- Das Passwort wird zweimal ohne Echo abgefragt (mindestens die von `auth` geforderte Länge). Die Alternative `ZENITDECK_ADMIN_PASSWORD` nur in Automatisierung verwenden: Sie landet sonst in Shell-Historie und Prozessumgebung.
- TOTP ist Pflicht. Der Befehl gibt **einmalig** die `otpauth://`-URL und das Secret aus; beides sofort in die Authenticator-App übernehmen. Die Ausgabe nicht in Logs oder Tickets kopieren (bei `kubectl exec`/`docker compose exec` landet sie nur im Terminal, nicht im Container-Log).
- Weitere Benutzer legt ein Admin in der Oberfläche an. Der Befehl ist im Audit-Log als `user.create` (Akteur `cli`) sichtbar.

## 8. Docker Compose

`deploy/compose/` enthält `compose.yaml` (Panel + `timescale/timescaledb`, PostgreSQL 16) und `setup.sh`. Das Panel-Image ist distroless und läuft als UID 65532 mit schreibgeschütztem Dateisystem; die Datenbank ist nur im internen Netz erreichbar.

**Image aus einem privaten Repository:** Die Images unter `ghcr.io/zenit-hosting-de/` erben die Sichtbarkeit des Repositorys. Entweder einmalig auf dem Docker-Host anmelden – mit einem **klassischen** Token mit dem Recht `read:packages` (Fine-grained Tokens unterstützen die Container-Registry nicht):

```bash
read -rs CR_PAT && printf '%s' "$CR_PAT" | sudo docker login ghcr.io -u <github-benutzer> --password-stdin; unset CR_PAT
```

oder das Paket in GitHub öffentlich machen (Organisation → Packages → `zenitdeck-panel` → Package settings → Change visibility). Die Release-Assets enthalten den Digest (durch `SHA256SUMS` signiert); cosign-Signaturen gibt es nur bei öffentlichem Repository.

**Mit `install-panel.sh` (empfohlen, ein Befehl):**

```bash
sudo bash install-panel.sh --compose --public-url https://deck.example.org --caddy
```

Das Script prüft das Release wie bei der VM-Installation, legt `compose.yaml`, `setup.sh` und sich selbst in `/opt/zenitdeck` ab (`--compose-dir`), ruft `setup.sh` auf, fixiert das Image auf den signierten Digest aus `zenitdeck-panel-image.txt`, startet die Container (`docker compose up -d --wait`), importiert das Agent-Release und legt den ersten Administrator an. `--caddy` installiert Caddy auf dem Host (Panel nur auf `127.0.0.1:8080`), `--behind-proxy` überlässt den Proxy dem Betreiber. Update: `sudo bash /opt/zenitdeck/install-panel.sh --compose` (Datenbank-Dump nach `/opt/zenitdeck/backups`, neues Image, Agent-Import). Eigene Änderungen an `compose.yaml` gehören in `compose.override.yaml`, weil das Script `compose.yaml` bei Updates ersetzt.

**Von Hand:**

```bash
sudo cp -r deploy/compose /opt/zenitdeck && cd /opt/zenitdeck       # oder aus dem Deploy-Bundle des Releases
sudo ./setup.sh --version v1.4.2 --public-url https://deck.example.org --behind-proxy   # oder --tls
sudo docker compose up -d --wait
# Agent-Release: Asset zenitdeck-agent-releases-v1.4.2.tar.gz nach ./import legen (chmod 0644)
sudo docker compose exec panel zenitdeck-panel releases import --fingerprint "$FP" /import/zenitdeck-agent-releases-v1.4.2.tar.gz
sudo docker compose exec panel zenitdeck-panel check
sudo docker compose exec panel zenitdeck-panel admin create --username alice --role admin
```

`setup.sh` legt einmalig an (bestehende Dateien bleiben): `secrets/master_key` (UID 65532, `0400`), `secrets/db_password` (Eigentümer `zenitdeck`, UID 70, `0400`), `secrets/db_app_password` (Laufzeitrolle `zenitdeck_app`, UID 70, `0400`), `initdb/10-zenitdeck-app-role.sh` (legt `zenitdeck_app` beim ersten Start des leeren Datenbank-Volumes an), `panel.env` (`ZENITDECK_DATABASE_URL` mit `zenitdeck_app`, `0600`), `migrate.env` (`ZENITDECK_MIGRATION_DATABASE_URL` mit `zenitdeck`, `0600`), `panel.json` (UID 65532, `0640`) und `.env` (Image-Version, veröffentlichte Ports). In `compose.yaml` läuft vor `panel` ein eigener Einmal-Dienst `migrate` (`restart: "no"`, Befehl `migrate`), der `panel.env` und `migrate.env` erhält, Migrationen und TimescaleDB-Richtlinien anwendet und der Laufzeitrolle reine DML-Rechte gibt (Abschnitt 3.3). `panel` wartet auf `migrate` (`condition: service_completed_successfully`) und erhält **nur** `panel.env` – `ZENITDECK_MIGRATION_DATABASE_URL` gelangt nie in den laufenden Panel-Container. Das Image sollte per Digest festgelegt werden: `setup.sh --version v1.4.2 --image ghcr.io/…/zenitdeck-panel@sha256:…` (Inhalt von `zenitdeck-panel-image.txt`) schreibt `ZENITDECK_IMAGE` und `ZENITDECK_VERSION=v1.4.2@sha256:…`; `install-panel.sh --compose` tut das automatisch. Ein erneuter Aufruf mit `--version` ändert nur diese Zeilen in `.env`. Bestehende Setups von vor der Trennung in `migrate.env` verschiebt `setup.sh` `ZENITDECK_MIGRATION_DATABASE_URL` automatisch aus `panel.env` nach `migrate.env` (und legt für Ein-Rollen-Setups eine leere `migrate.env` sowie `secrets/db_app_password` an, weshalb vor `docker compose up` nach einem Update immer `setup.sh` ausgeführt werden sollte). Umstellen von einer auf zwei Rollen wie in Abschnitt 3.3 beschrieben (Rolle per `docker compose exec db psql -U zenitdeck`).

TLS: `--behind-proxy` veröffentlicht 8080 nur auf `127.0.0.1` und vertraut dem Compose-Netz `ZENITDECK_EDGE_SUBNET` als Proxy; der Proxy läuft auf dem Host (Abschnitt 5.1). `--tls` erwartet `tls/fullchain.pem` und `tls/privkey.pem` (lesbar für UID 65532). Ohne beides gilt Abschnitt 5.3.

Den Tarball lädt man bei einem privaten Repository mit Token über die API (`install-panel.sh --compose` erledigt das); bei einem öffentlichen genügt die Download-URL des Assets. Ohne laufendes Panel: `docker compose run --rm --no-deps panel releases import --fingerprint "$FP" /import/<datei>`.

## 9. Kubernetes mit Helm

Nur in einem Cluster betreiben, den dieses Panel **nicht** verwaltet (ARCHITECTURE.md 11). PostgreSQL mit TimescaleDB ist nicht Teil des Charts (Abschnitt 3 oder ein Operator).

```bash
kubectl create namespace zenitdeck
umask 077
openssl rand -base64 32 > master.key                    # sicher aufbewahren (Abschnitt 10.1)
read -rs DBURL
kubectl -n zenitdeck create secret generic zenitdeck-panel \
  --from-literal=database-url="$DBURL" --from-file=master-key=master.key
unset DBURL

helm install zenitdeck deploy/helm/zenitdeck -n zenitdeck \
  --set image.digest=sha256:… \
  --set config.public_url=https://deck.example.org \
  --set config.agent.endpoint=deck.example.org:8443 \
  --set persistence.enabled=true \
  --set releases.import.enabled=true \
  --set releases.import.version=v1.4.2 \
  --set releases.import.fingerprint="$FP" \
  --set networkPolicy.enabled=true \
  --set ingress.enabled=true --set ingress.className=nginx
```

- Der Master-Key wird standardmäßig als Datei eingehängt (`existingSecret.masterKeyAsFile: true`, `ZENITDECK_MASTER_KEY_FILE`), nicht als Umgebungsvariable.
- **Getrennte Migrationsrolle (Abschnitt 3.3):** Mit `migrations.enabled=true` führt ein Init-Container `migrate` (`zenitdeck-panel migrate`) Migrationen, TimescaleDB-Richtlinien und DML-Rechte-Grants vor dem Start von `panel` aus (Ressourcen über `migrations.resources`, Standard: Requests `50m`/`128Mi`, Limit `512Mi`). `ZENITDECK_MIGRATION_DATABASE_URL` wird ausschließlich dem Init-Container übergeben – **nie** dem laufenden `panel`-Container. Dafür gibt es zwei Optionen:
  - **Eigenes Secret (empfohlen):** `migrationExistingSecret.name` (Schlüssel `migrationExistingSecret.databaseUrlKey`, Standard `migration-database-url`). Der `panel`-Container teilt damit gar kein Secret-Objekt mit der Eigentümerrolle. Hat Vorrang vor `existingSecret.migrationDatabaseUrlKey`.
  - **Schlüssel im bestehenden Secret:** `existingSecret.migrationDatabaseUrlKey` (z. B. `migration-database-url` in `existingSecret.name`).
  Beispiel mit eigenem Secret:
  ```bash
  read -rs MIGURL
  kubectl -n zenitdeck create secret generic zenitdeck-panel-migrate \
    --from-literal=migration-database-url="$MIGURL"
  unset MIGURL
  # bei helm install/upgrade zusätzlich:
  # --set migrations.enabled=true --set migrationExistingSecret.name=zenitdeck-panel-migrate
  ```
- `persistence.enabled=true` wird für den Betrieb empfohlen: Ohne PersistentVolume liegt `releases_dir` in einem `emptyDir` und ist nach jedem Pod-Neustart leer (`install.sh` antwortet dann mit 503, bis wieder importiert wurde).
- Agent-Release: Mit `releases.import.enabled` übernimmt der Init-Container `import-releases` bei jedem Start das signierte Release (`releases.import.version` oder eine eigene https-URL in `releases.import.url`; der Pod braucht dafür Ausgang zu GitHub bzw. zum Spiegel). Unveränderte Versionen werden übersprungen. Ohne den Init-Container von Hand:
  ```bash
  kubectl -n zenitdeck exec deploy/zenitdeck -- zenitdeck-panel releases import --fingerprint "$FP" \
    https://github.com/zenit-hosting-de/zenitdeck/releases/download/v1.4.2/zenitdeck-agent-releases-v1.4.2.tar.gz
  ```
- Der Agent-Port braucht einen L4-LoadBalancer bzw. TCP-/SNI-Passthrough (Service `…-agent`), die Ingress nur für 8080 (Annotationen für WebSockets und Body-Größe siehe `values.yaml`).
- Erster Administrator: Abschnitt 7. Prüfen: `kubectl -n zenitdeck exec deploy/zenitdeck -- zenitdeck-panel check`.
- `networkPolicy.enabled=true` legt eine NetworkPolicy an, die eingehend nur 8080 (optional nur von `networkPolicy.httpFrom`, z. B. dem Ingress-Controller) und 8443 zulässt; der Metrik-Port nur von `networkPolicy.metricsFrom`, wenn er veröffentlicht ist. Sie wirkt nur mit einem CNI, das NetworkPolicies durchsetzt.

## 10. Backup und Wiederherstellung

### 10.1 Was gesichert werden muss

| Was | Warum | Wie |
|---|---|---|
| Datenbank | Server, Benutzer, Audit-Log, Jobs, Metriken, **versiegelt**: interne CA, Signierschlüssel, alle Zugangsdaten | `zenitdeck-panel-backup` (täglich per Timer), `pg_dump` |
| **Master-Key** | Ohne ihn sind CA, Signierschlüssel und alle Secrets in der Datenbank unbrauchbar: alle Agents müssten neu registriert werden. | **Einmalig, getrennt von den Datenbank-Backups**: offline, Passwort-Safe, Tresor |
| `panel.json`, `panel.env`, `tls/` | Konfiguration | im Backup enthalten (`config.tar.gz`, ohne Master-Key) |
| `releases_dir` | wiederherstellbar per `releases import` | optional (`--with-releases`) |

Datenbank-Dump und Master-Key nie am selben Ort ablegen: Wer beides hat, kann alle gespeicherten Geheimnisse entschlüsseln (SECURITY.md 4.7).

```bash
sudo install -m 0400 /etc/zenitdeck/master.key /media/usb/zenitdeck-master.key   # Beispiel: Offline-Kopie
```

### 10.2 VM

`zenitdeck-panel-backup.timer` erstellt täglich `/var/backups/zenitdeck/<Zeitstempel>/` mit `panel.dump` (pg_dump, Custom-Format), `config.tar.gz`, `meta.txt` (Versionen von Panel, PostgreSQL, TimescaleDB, Schema) und `SHA256SUMS` und behält die letzten 14. `pg_dump` muss mindestens die Hauptversion des Servers haben. Optionen per `systemctl edit zenitdeck-panel-backup.service` (`--keep 30`, `--dest`, `--with-releases`). Die Backups zusätzlich verschlüsselt auf ein anderes System kopieren (z. B. restic oder borg).

```bash
sudo systemctl start zenitdeck-panel-backup.service     # sofort
sudo journalctl -u zenitdeck-panel-backup
```

### 10.3 Wiederherstellung (VM)

1. Neue VM nach Abschnitt 3 und 4 aufsetzen **ohne** sie zu starten (`install-panel.sh --no-start`), dann den **ursprünglichen** Master-Key nach `/etc/zenitdeck/master.key` legen (`root:zenitdeck 0640`) und `panel.json`/`panel.env`/`tls/` (bei getrennten Rollen auch `migrate.env`, `root:root 0600`) aus `config.tar.gz` übernehmen. `config.tar.gz` enthält damit das Passwort des Schema-Eigentümers: das Backup-Verzeichnis ist `0700 root`, Kopien entsprechend schützen.
2. Leere Datenbank mit derselben Rolle anlegen, TimescaleDB in **derselben Version** wie in `meta.txt` (`CREATE EXTENSION timescaledb VERSION '…'`).
3. Wiederherstellen; für TimescaleDB braucht das Script eine Superuser-Verbindung zur Zieldatenbank (`timescaledb_pre_restore()`/`post_restore()`):
   ```bash
   read -rs ZENITDECK_RESTORE_ADMIN_URL && export ZENITDECK_RESTORE_ADMIN_URL   # z. B. postgres://postgres:…@127.0.0.1/zenitdeck
   sudo --preserve-env=ZENITDECK_RESTORE_ADMIN_URL zenitdeck-panel-restore --yes /var/backups/zenitdeck/<Zeitstempel>
   unset ZENITDECK_RESTORE_ADMIN_URL
   ```
   Die URL steht so nur in der Umgebung, nie in einer Befehlszeile (`sudo env VAR=…` zeigt sie in der Prozessliste). Backup und Restore übergeben Passwörter an `pg_dump`/`psql`/`pg_restore` als `PGPASSWORD` und nur die URL ohne Passwort als `--dbname`.
4. `sudo zenitdeck-panelctl migrate && sudo zenitdeck-panelctl audit verify && sudo zenitdeck-panelctl check`, dann `sudo systemctl enable --now zenitdeck-panel`.

Agents verbinden sich danach von selbst wieder: CA und Signierschlüssel liegen in der Datenbank. Daten, die nach dem Backup entstanden sind (neu registrierte Server, Audit-Einträge), fehlen; solche Server neu registrieren.

### 10.4 Docker Compose

```bash
cd /opt/zenitdeck
docker compose exec -T db pg_dump -U zenitdeck -d zenitdeck -Fc > zenitdeck-$(date -u +%Y%m%dT%H%M%SZ).dump
tar -czf zenitdeck-config.tar.gz panel.json panel.env migrate.env .env tls   # secrets/master_key getrennt sichern!
```

Wiederherstellung in eine leere Datenbank (der Compose-Datenbankbenutzer ist Superuser):

```bash
docker compose stop panel
docker compose exec -T db psql -U zenitdeck -d postgres -c 'DROP DATABASE zenitdeck' -c 'CREATE DATABASE zenitdeck'
docker compose exec -T db psql -U zenitdeck -d zenitdeck -c 'CREATE EXTENSION timescaledb'   # gleiche Version wie beim Dump
# Bei Rollentrennung (Standard bei Neuinstallationen, Abschnitt 3.3):
docker compose exec -T db psql -U zenitdeck -d postgres \
  -c 'REVOKE ALL ON DATABASE zenitdeck FROM PUBLIC' \
  -c 'GRANT CONNECT ON DATABASE zenitdeck TO zenitdeck_app'
docker compose exec -T db psql -U zenitdeck -d zenitdeck -c 'SELECT timescaledb_pre_restore()'
docker compose exec -T db pg_restore -U zenitdeck -d zenitdeck --exit-on-error < zenitdeck-….dump
docker compose exec -T db psql -U zenitdeck -d zenitdeck -c 'SELECT timescaledb_post_restore()'
docker compose run --rm migrate && docker compose start panel && docker compose exec panel zenitdeck-panel audit verify
```

### 10.5 Helm

Die Datenbank liegt außerhalb des Charts; ihr Backup gehört zum Datenbankbetrieb (pg_dump wie in 10.2 oder Backup des Operators). Den Master-Key aus dem Secret einmalig getrennt sichern (`kubectl -n zenitdeck get secret zenitdeck-panel -o jsonpath='{.data.master-key}' | base64 -d`), `values.yaml` versionieren.

## 11. Update

Migrationen laufen nur vorwärts. **Vor jedem Update ein Backup**; ein Downgrade geht nur durch Wiederherstellen dieses Backups. `zenitdeck-panel check` meldet einen Fehler, wenn das Datenbankschema neuer ist als das Binary. Release-Hinweise (Upgrade-Notes) vorher lesen.

VM:

```bash
sudo zenitdeck-panel-install                   # neuestes Release
sudo zenitdeck-panel-install --version v1.5.0  # bestimmtes Release
```

Das Script prüft das neue Release gegen den gepinnten Schlüssel (Abschnitt 2), führt `zenitdeck-panel-backup` aus, stoppt den Dienst, ersetzt Binary, Units und Hilfsprogramme (das alte Binary bleibt als `/usr/local/bin/zenitdeck-panel.previous`), migriert, startet und wartet auf `/healthz`. Schlägt die Migration fehl, bleibt der Dienst gestoppt: Ursache beheben oder Backup wiederherstellen und `zenitdeck-panel.previous` zurückkopieren. Das neue Agent-Release wird mit importiert; verbundene Agents aktualisiert man danach (INSTALL-AGENT.md 5).

Docker Compose: `sudo bash /opt/zenitdeck/install-panel.sh --compose` (Dump, neues Image per Digest, Agent-Import). Von Hand: Backup (10.4), `./setup.sh --version v1.5.0`, `docker compose up -d --wait`, dann neues Agent-Release importieren. Das TimescaleDB-Image nur bewusst aktualisieren (Erweiterungsversion danach mit `ALTER EXTENSION timescaledb UPDATE;` anheben).

Helm: Backup, dann `helm upgrade zenitdeck deploy/helm/zenitdeck -n zenitdeck --reuse-values --set image.digest=sha256:… --set releases.import.version=v1.5.0`. Die Strategie `Recreate` stellt sicher, dass nie zwei Versionen gleichzeitig migrieren.

## 12. Deinstallation

1. Zuerst die Agents entfernen oder einem anderen Panel zuordnen (INSTALL-AGENT.md 6). Server im Panel löschen widerruft ihre Zertifikate.
2. Letztes Backup erstellen und den Master-Key aufbewahren, falls die Daten noch gebraucht werden könnten.
3. Entfernen:
   - VM: `sudo zenitdeck-panel-uninstall` entfernt Dienst, Units, Binaries und `zenitdeck-panel-install` und behält Konfiguration, Master-Key, Releases, Backups, Benutzer und das Deinstallationsprogramm selbst. `sudo zenitdeck-panel-uninstall --purge --yes` (auch direkt im Anschluss) löscht zusätzlich `/etc/zenitdeck` **einschließlich des Master-Keys**, `releases_dir`, `/var/backups/zenitdeck`, den Benutzer und sich selbst. Die Datenbank wird nie gelöscht; danach als Superuser `DROP DATABASE zenitdeck; DROP ROLE zenitdeck;`. Mit `--with-local-db` installierte Pakete (PostgreSQL, TimescaleDB, Caddy) und die Paketquellen `/etc/apt/sources.list.d/zenitdeck-*.list` bzw. `/etc/yum.repos.d/zenitdeck-*.repo` bleiben ebenfalls; bei Bedarf mit dem Paketmanager entfernen.
   - Docker Compose: `docker compose down` (Volumes bleiben), `docker compose down -v` löscht Datenbank und Releases unwiderruflich; danach `secrets/`, `panel.env` und `migrate.env` löschen.
   - Helm: `helm uninstall zenitdeck -n zenitdeck`. PersistentVolumeClaim und die Secrets (`zenitdeck-panel` sowie ggf. das separate Secret aus `migrationExistingSecret.name`) bleiben bestehen und werden bei Bedarf von Hand gelöscht (`kubectl -n zenitdeck delete pvc,secret …`).

## 13. zenitdeck-CLI

Die CLI (`zenitdeck-cli-<os>-<arch>` im Release) prüfen wie in Abschnitt 2, dann `sudo install -m 0755 zenitdeck-cli-linux-amd64 /usr/local/bin/zenitdeck`. Sie authentifiziert sich mit einem API-Token, das ein Benutzer in der Oberfläche erzeugt (SECURITY.md 4.5); Panel-URL und Token: `zenitdeck help`. Bei einem Panel mit Zertifikat der internen CA (Abschnitt 5.3) braucht die CLI die CA-Datei.

## 14. Fehlersuche

| Symptom | Ursache und Abhilfe |
|---|---|
| `install-panel.sh`: `no published release found` / `GitHub answered 404` | Es gibt noch kein Release (RELEASES.md). Bei einem privaten Fork: `GITHUB_TOKEN` setzen und mit `sudo --preserve-env=GITHUB_TOKEN` übergeben. |
| `install-panel.sh`: `the release key changed` | Das Release ist mit einem anderen Schlüssel signiert als dem gepinnten. Abbrechen und klären; nach einer bewussten Rotation INSTALL-AGENT.md 3.4. |
| `install-panel.sh`: `no terminal to confirm the release key` | Nicht interaktiv: `--key-fingerprint sha256:…` aus den Release-Notes übergeben. |
| `install-panel.sh --caddy`: kein Zertifikat | DNS zeigt nicht auf die VM oder 80/443 sind nicht erreichbar: `journalctl -u caddy`. |
| Compose: `pull access denied` / `unauthorized` für `ghcr.io/…` | Privates Image: `docker login ghcr.io` mit klassischem Token (`read:packages`) oder Paket öffentlich machen (Abschnitt 8). |
| `install.sh` antwortet 503 | Kein Agent-Release importiert: `releases import` (INSTALL-AGENT.md 3), `releases status`. |
| `curl: (60) SSL certificate problem` beim Agent-Einzeiler | Panel liefert das Zertifikat der internen CA aus (Abschnitt 5). |
| Dienst startet nicht: `no master key configured` / `read master key file` | `secrets.master_key_file` falsch oder nicht lesbar für `zenitdeck` (`root:zenitdeck 0640`). |
| `database url missing` | `ZENITDECK_DATABASE_URL` in `/etc/zenitdeck/panel.env` leer. |
| `permission denied for schema public`, `must be owner of …` beim Start oder `migrate` | Die Laufzeitrolle darf das Schema nicht ändern (Abschnitt 3.3): `sudo zenitdeck-panelctl migrate` (lädt `/etc/zenitdeck/migrate.env`), dann neu starten. Ohne `migrate.env`: Rolle in `ZENITDECK_DATABASE_URL` muss Eigentümer der Tabellen sein. |
| `install-panel.sh`: `… is not readable by the service user zenitdeck` | Zertifikat oder Schlüssel nur für root lesbar: Kopie unter `/etc/zenitdeck/tls` mit `root:zenitdeck 0640` (Abschnitt 5.2). |
| Backup: `server version mismatch` | `pg_dump` älter als der Server: `postgresql-client-16` (oder neuer) aus PGDG installieren (Abschnitt 3.1; `--with-local-db` installiert ihn). |
| `/healthz` 503, Healthcheck `unhealthy` | Datenbank nicht erreichbar (`journalctl -u zenitdeck-panel`, `check`). |
| `check`: `timescaledb … not created` | Erweiterung nach dem ersten Start angelegt: Metriken bleiben in normalen Tabellen. Bei einer neuen Installation Datenbank neu anlegen (Abschnitt 3.3). |
| `check`: Schema neuer als Binary | Älteres Binary gegen eine bereits migrierte Datenbank: neueres Binary installieren oder Backup wiederherstellen. |
| Agents verbinden sich nicht | Port 8443 erreichbar? Kein TLS-terminierender Proxy davor? `agent.endpoint`/`agent.hostnames` passen zum Namen, den die Agents verwenden? |
