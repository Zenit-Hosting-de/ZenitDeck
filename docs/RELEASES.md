# ZenitDeck – Agent-Releases im Panel

Das Panel verteilt signierte Agent-Releases an `install.sh` (und später an das Agent-Selbst-Update). Es **signiert nichts selbst**: Der Release-Schlüssel liegt als GitHub-Actions-Secret in der CI (SECURITY.md 4.10), das Panel spiegelt nur fertige, signierte Artefakte.

## Verzeichnis

Konfiguration: `releases_dir` (JSON) bzw. `ZENITDECK_RELEASES_DIR`, Standard `/var/lib/zenitdeck/releases`.

```
<releases_dir>/
├── release.pub                      # Ed25519-Public-Key der Releases (PEM, "PUBLIC KEY")
└── agent/
    ├── latest                       # enthält nur die Versionsnummer, z. B. "1.4.2\n"
    └── <version>/                   # z. B. 1.4.2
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

1. Argumente prüfen (`--token`, `--ca`, optional `--version` und `--force`), root erforderlich. Ist der Host bereits registriert (`/var/lib/zenitdeck/identity.json`), bricht das Script ohne `--force` hier ab, ohne den laufenden Agent anzufassen; mit `--force` wird neu registriert (z. B. nachdem der Server im Panel gelöscht wurde). Weiter: Architektur `amd64`/`arm64`, benötigt `curl`, `sha256sum`, `openssl` (≥ 3.0 wegen `-rawin`), `systemctl`.
2. `zenitdeck-agent-linux-<arch>`, `SHA256SUMS`, `SHA256SUMS.sig` aus `/releases/agent/<version>/` laden.
3. Signatur prüfen: `openssl pkeyutl -verify -pubin -inkey release.pub -rawin -in SHA256SUMS -sigfile SHA256SUMS.sig`.
4. Checksumme des Binaries gegen `SHA256SUMS` prüfen.
5. Nach `/usr/local/bin/zenitdeck-agent` installieren, `/etc/systemd/system/zenitdeck-agent.service` schreiben (identisch mit `deploy/systemd/zenitdeck-agent.service`; gesetzte und bewusst weggelassene Härtungsoptionen mit Begründung in SECURITY.md 4.3).
6. `zenitdeck-agent enroll --panel <url> --ca <fingerprint> [--force]` mit dem Token (aus `--token` oder bereits aus `ZENITDECK_ENROLL_TOKEN`) in `ZENITDECK_ENROLL_TOKEN` (nicht in der Prozessliste), danach `systemctl daemon-reload` und `systemctl enable --now zenitdeck-agent` (Unit startet `zenitdeck-agent run`). Schlägt die Registrierung fehl, stellt das Script das vorherige Binary wieder her und startet den zuvor laufenden Agent erneut.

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
5. Ausführen, das Token in der Umgebung statt auf der Kommandozeile:
   ```bash
   sudo env ZENITDECK_ENROLL_TOKEN=zdt_… bash install.sh --ca sha256:…
   ```

Beim Erzeugen eines Tokens liefert das Panel den Fingerprint (`release_key_fingerprint`) und diese Befehle fertig ausgefüllt (`verified_install_command`). Der Fingerprint kommt dann allerdings vom Panel selbst; die Prüfung schützt nur, wenn er mit einer unabhängigen Quelle verglichen wird. Die systemd-Unit, die das Script schreibt, und ihre Härtungsoptionen beschreibt SECURITY.md 4.3.

## Release erstellen (CI)

```bash
# einmalig (offline/CI-Secret): Schlüsselpaar erzeugen
openssl genpkey -algorithm ed25519 -out release.key
openssl pkey -in release.key -pubout -out release.pub

# pro Release
cd dist/1.4.2
sha256sum zenitdeck-agent-linux-amd64 zenitdeck-agent-linux-arm64 > SHA256SUMS
openssl pkeyutl -sign -inkey release.key -rawin -in SHA256SUMS -out SHA256SUMS.sig
```

Der Release-Workflow (`.github/workflows/release.yml`) hängt zusätzlich die Panel-Binaries (`SHA256SUMS.panel`) und die CLI `zenitdeck` für Linux, macOS und Windows (`zenitdeck-cli-<os>-<arch>[.exe]`, `make build-cli-release`, Prüfsummen in `SHA256SUMS.cli`) an das GitHub-Release an. Die CLI wird nicht vom Panel verteilt und nicht mit dem Agent-Release-Schlüssel signiert.

Bereitstellung auf dem Panel-Host: Versionsverzeichnis nach `<releases_dir>/agent/<version>/` kopieren, dann `agent/latest` atomar ersetzen (`printf '1.4.2\n' > latest.tmp && mv latest.tmp latest`). `release.pub` wird nur bei einer Schlüsselrotation geändert.

## Upgrade-Hinweise

- **Lokale Policy (`agent.json`)**: Die Fähigkeiten `policy.services` (Units und Journal) und `policy.system` (Sysctl, Zeitsynchronisation) kamen nach der ersten Version hinzu. Ein Agent, dessen `agent.json` bereits einen `policy`-Abschnitt ohne diese Schlüssel hat (z. B. von `enroll` geschrieben oder vorab restriktiv angelegt), lässt sie nach dem Update **aus** und meldet beim Start `capability disabled … key=policy.services`. Zum Freischalten die Schlüssel ausdrücklich auf `true` setzen und den Agent neu starten (SECURITY.md 4.3).
- **Phase 3 (`containers`, `gameservers`, `backups`, `clustertools`)**: Für die neuen Fähigkeiten gilt dasselbe. Bestehende `policy`-Abschnitte ohne diese Schlüssel lassen sie aus; `clustertools` ist auch bei Neuinstallationen aus und wird nur auf Proxmox-, Ceph- oder HA-Knoten eingeschaltet. Container-Ereignisse (Neustart-Schleifen-Alarm) meldet der Agent nur mit `policy.containers = true`.
