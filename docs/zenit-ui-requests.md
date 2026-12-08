# zenit-ui: Wünsche aus ZenitDeck

Komponenten, die ZenitDeck braucht und die zenit-ui (Stand 0.2.4) nicht anbietet. Bis es sie
gibt, steht im Frontend ein gekapselter Platzhalter unter `panel-frontend/src/app/placeholders/`.
Seine Schnittstelle ist die hier vorgeschlagene, damit der Austausch nur den Import ändert.
Platzhalter bauen ausschließlich auf zenit-ui-Bausteinen auf.
Jede Komponente steht hier genau einmal; neue Verwendungen werden bei ihr ergänzt.

## In Verwendung

### Code-Block mit Kopieren-Aktion

- **Zweck:** Einen Befehl oder kurzen Code (z. B. den Installationsbefehl mit Einmal-Token)
  schreibgeschützt in Mono-Schrift zeigen und per Knopf in die Zwischenablage kopieren.
- **Platzhalter:** `app-ph-code-block` (`placeholders/code-block/code-block.ts`), gebaut aus
  `z-field`, `textarea[zInput] mono readonly` und `button[zBtn]`.
- **Vorgeschlagene API (`z-code-block`):**
  - Inputs: `code: string` (Pflicht), `label: string` (Pflicht, sichtbar), `hint: string`,
    `copyLabel: string` (Pflicht, Verb plus Objekt), `rows: number` (sichtbare Zeilen, Standard 3)
  - Outputs: `copied: void` (nach erfolgreichem Schreiben in die Zwischenablage),
    `copyFailed: unknown` (Zwischenablage verweigert; der Aufrufer erklärt den manuellen Weg)
  - Verhalten: Fokus markiert den ganzen Text; lange Zeilen brechen um, kein seitliches Scrollen;
    Knopf zeigt während des Kopierens den Spinner.
- **Verwendet in:**
  - Dialog „Server hinzufügen“ (`pages/servers/enroll-dialog.html`): Installationsbefehl im Tab
    „Schnellinstallation“ und die mehrzeiligen Befehle im Tab „Geprüfte Installation“.
  - Kubernetes (`features/kubernetes/`): Import-Assistent (`kubectl apply`-Befehl und
    Manifest-Adresse), kubeconfig-Dialog (Token einzeilig, kubeconfig-YAML zehnzeilig) und Dialog
    „Cluster-Agent im Cluster entfernen“ (Aufräum-Befehl).
  - API-Tokens (`features/api-tokens/create-token-dialog.ts`): Geheimnis eines neuen Tokens
    einzeilig, nur direkt nach dem Anlegen sichtbar.
  - Cluster-Plugins (`features/cluster-plugins/member-plan-dialog.ts`): Agent-Aktionen eines
    Mitgliedschaftsplans (Beitritt/Entfernen) als formatiertes JSON, zehnzeilig in einem
    `z-disclosure`; keine Geheimnisse.
- **Wünsche über den Platzhalter hinaus:**
  - Einzeilige Variante für kurze Werte wie den Fingerprint des Release-Keys (heute
    `input[zInput] mono readonly` in `z-field`, ohne Kopieren-Knopf), damit Werte zum
    Vergleichen nicht wie Befehle aussehen. Gleicher Bedarf bei SHA256-Fingerabdrücken von
    SSH-Schlüsseln, siehe „Text mit Kopieren-Aktion“.
  - Download-Aktion: optionaler Input `downloadName: string` (plus `downloadType`), der neben
    „Kopieren“ einen Knopf „Herunterladen“ zeigt. Heute baut der kubeconfig-Dialog dafür einen
    eigenen Knopf (`features/kubernetes/download.ts`).
  - Geheimnis-Variante (`secret`): Kennzeichnung „nur jetzt sichtbar“, die den Wert maskiert
    zeigt, bis er aufgedeckt oder kopiert wird. kubeconfig-, Import- und API-Token stehen heute
    im Klartext im Block, begleitet von einer Warnung.

### Zeitreihen-Diagramm

- **Zweck:** Verlauf von Server-Metriken (CPU, Arbeitsspeicher, Belegung je Dateisystem, Netzwerk,
  Datenträger-Durchsatz, Systemlast) über einen wählbaren Zeitraum (1 h bis 30 Tage), eine oder
  mehrere Reihen pro Diagramm. `z-cost-chart` zeichnet nur die feste Kostenkurve und passt nicht.
- **Platzhalter:** `app-ph-timeseries-chart` (`placeholders/timeseries-chart/timeseries-chart.ts`,
  Geometrie in `chart-geometry.ts`): SVG mit horizontalem Raster, Achsenbeschriftung, Linien in
  `--chart-1` bis `--chart-4` (ab der fünften Reihe gestrichelt), Legende mit letztem Wert, Lücken
  in den Daten bleiben Lücken. Alle Zahlen stehen zusätzlich in einer Tabelle (`z-disclosure` mit
  `table[zTable]`: letzter Wert, Durchschnitt, Maximum je Reihe). Nur Tokens, keine Animation.
- **Vorgeschlagene API (`z-timeseries-chart`):**
  - Inputs: `title: string` (Pflicht, sichtbare Überschrift), `series: { label: string;
    points: { time: Date; value: number }[] }[]` (Pflicht), `unit: string` (Pflicht; `percent`,
    `bytes`, `bytes_per_second`, `seconds`, `load`, sonst Zahl), `range: { from: Date; to: Date }`
    (Pflicht, x-Achse), `yMax: number | null` (fest, z. B. 100 für Prozent; `null` rundet aus den
    Daten, bei Bytes binär), `emptyText: string` (Pflicht, statt Diagramm ohne Punkte)
  - Formatierung: deutsches Zahlenformat mit geschütztem Leerzeichen; da die Bibliothek nichts
    formatiert, wäre alternativ ein Input `format: (value: number) => string` denkbar.
  - Wünsche über den Platzhalter hinaus: Fadenkreuz mit Tooltip per Zeiger und Tastatur (wie
    `z-cost-chart`), Schwellenlinien (z. B. 80/95 %), optional gestapelte Fläche ohne Verlauf.
- **Verwendet in:**
  - Server-Detail, Panel „Verlauf“ (`pages/servers/server-detail.html`).
  - Kubernetes-Monitoring (`features/k8s-monitoring/k8s-monitoring-tab.html`), Panel
    „Ressourcennutzung“: Auslastung CPU und Arbeitsspeicher in Prozent, Pods laufend/fehlerhaft,
    Nodes bereit, Warn-Events pro Minute. Wunsch zusätzlich: Einheiten „pro Minute“ und Kerne
    (`cores`) im Formatierer bzw. über den Input `format`.

### Kompakter Auslastungsbalken für Tabellenzellen

- **Zweck:** CPU, RAM und Disk je Server in der Übersichtstabelle als Wert mit dünnem Balken,
  sortierbar in `table[zTable]`. Der einzige Balken der Bibliothek steckt in `z-metric`, das als
  Kachel einer `z-metrics`-Zeile gedacht ist (Innenabstand, 20px-Wert) und in Zellen zu groß ist.
- **Platzhalter:** `app-ph-usage-meter` (`placeholders/usage-meter/usage-meter.ts`): Wert in Mono,
  Balken `role="meter"` mit `aria-valuenow`/`aria-valuetext`, Farbe ab `warnAt` Warnung und ab
  `dangerAt` Gefahr (Standard 80/95 wie `z-metric`), optionale zweite Zeile, `muted` für veraltete
  Werte.
- **Vorgeschlagene API (`z-meter`):** Inputs `label: string` (Pflicht, Accessible Name),
  `value: string` (Pflicht, formatierter Wert), `percent: number | null`, `sub: string`,
  `warnAt: number` (80), `dangerAt: number` (95), `muted: boolean`.
- **Verwendet in:** Serverübersicht (Spalten CPU, RAM, Disk), Server-Detail (Tabelle
  „Dateisysteme“), Kubernetes-Nodes (`features/k8s-nodes/k8s-nodes-tab.html`, Spalten CPU und
  Arbeitsspeicher gegen allocatable, zweite Zeile „1 von 4 Kerne“ bzw. „2 GiB von 8 GiB“).

### Log-Viewer

- **Zweck:** Lange Protokolle lesen und live folgen: journald-Einträge eines Servers oder einer
  Unit (Zeit, Priorität, Quelle, Meldung) und die Fortschritts-, Log- und Statuszeilen eines
  Auftrags der Job-Engine. Tausende Zeilen, Zeilenbegrenzung, Pausieren durch Hochscrollen.
  `z-console` passt nicht: es rendert immer eine Befehlszeile und kennt weder Prioritätsspalte
  noch Quelle.
- **Platzhalter:** `app-ph-log-viewer` (`placeholders/log-viewer/log-viewer.ts`): `role="log"`
  mit `aria-live="off"` und eigenem Tabstopp, eine Zeile pro Eintrag, Priorität als `z-badge`
  (0–3 `danger`, 4 `warning`, 5 `info`, 6–7 `neutral`, immer mit ausgeschriebenem Schlüsselwort),
  Meldung umbricht, nie seitliches Scrollen, Knopf „Zum Ende“ solange nicht gefolgt wird.
  Nur Tokens.
- **Vorgeschlagene API (`z-log-viewer`):**
  - Inputs: `entries: { id?: string; time: Date | undefined; priority: number; unit: string;
    message: string }[]` (Pflicht, älteste zuerst; der Aufrufer besitzt und begrenzt die Liste),
    `label: string` (Pflicht, Accessible Name), `endLabel: string` (Pflicht), `emptyText: string`,
    `maxLines: number` (2000, nur die neuesten werden gerendert), `locale: string` (Zeitspalte),
    `priorityNames: string[]` (Standard: syslog-Schlüsselwörter), `showUnit: boolean` (`true`).
  - Two-way `follow: boolean`: klebt am Ende; Hochscrollen setzt `false`, Zurückscrollen ans Ende
    oder „Zum Ende“ setzt `true` (der Aufrufer pausiert/setzt damit einen Live-Stream fort).
  - Wünsche über den Platzhalter hinaus: Farbzuordnung pro Stufe konfigurierbar (heute fest, so
    dass Auftragsverläufe und Pod-Logs Pseudo-Prioritäten brauchen) oder eine Variante ganz ohne
    Stufenspalte, Virtualisierung (CDK virtual scroll) für mehr als 10 000 Zeilen,
    Treffer-Hervorhebung für einen Suchtext, Zeile kopieren, Zeitstempel relativ/absolut
    umschaltbar, ANSI-Farben darstellen statt sie zu entfernen (Container-Logs).
- **Verwendet in:**
  - `features/server-services/journal-view.html`: Unit-Details und Systemprotokoll auf der
    Seite „Dienste“ eines Servers (syslog-Prioritäten).
  - `features/updates/job-progress.ts` (`app-job-progress`): Auftragsverlauf mit eigenen
    Stufennamen statt syslog-Prioritäten (`priorityNames`: 3 „fehler“, 4 „abbruch“, 5 „status“,
    6 „schritt“, 7 „log“) und `showUnit=false`. Eingebettet für Updates und Neustart,
    Drift-Prüfung, SSH-Schlüssel-Abgleich (`features/ssh-keys/ssh-keys-page.html`),
    Firewall-Anwendung (`features/firewall/apply-status.ts`), Helm-Aufträge
    (`features/helm/helm-install-page.ts`, `features/helm/helm-job-dialog.ts`), Node-Drain
    (`features/k8s-nodes/drain-dialog.ts`) und Kubernetes-Provisionierung
    (`features/k8s-provisioning/run-progress.ts`).
  - `features/k8s-explorer/pod-logs.ts`: Pod-Logs mit Folgen, Container-Wahl und vorheriger
    Instanz. Pod-Logs haben keine Priorität; das Frontend leitet eine Pseudo-Stufe aus
    Schlüsselwörtern ab (`error`/`fatal` → 3 „fehler“, `warn` → 4 „warnung“, sonst 6 „log“) und
    blendet die Quelle aus.
  - `features/containers/container-logs.ts`: Container-Logs live über `/ws/containers/logs`,
    ohne Quellspalte und mit derselben aus dem Text geratenen Pseudo-Stufe wie die Pod-Logs.

### Terminal

- **Zweck:** Interaktive Shell eines Servers über WebSocket (PTY-Bytes in beiden Richtungen,
  Größenänderung), außerdem die Wiedergabe aufgezeichneter Sitzungen (asciicast v2) ohne
  Eingabe. `z-console` passt nicht: es ist zeilenorientiert mit Zeitstempeln, sendet nur ganze
  Befehle und kennt weder Rohtasten (Strg+C, Pfeile, Tab) noch Terminalgröße oder
  Escape-Sequenzen.
- **Platzhalter:** `app-ph-terminal` (`placeholders/terminal/terminal.ts`, Puffer und
  Tastenzuordnung in `terminal-screen.ts`). Die zenit-ui-Regeln erlauben im Platzhalter kein
  fremdes Rendering (xterm.js), deshalb nur zenit-ui-Bausteine und Tokens: ein fokussierbarer
  Bildschirm (`role="log"`, `aria-live="off"`, Mono-Schrift in `<pre>`) und darunter eine
  Befehlszeile (`input[zInput] mono` plus `button[zBtn]`) für Screenreader und zeilenweise
  Eingabe. Mit Fokus im Bildschirm gehen alle Tasten als Terminal-Bytes an die Shell
  (xterm-Konventionen), Einfügen sendet den Text; Strg+Umschalt- und Meta-Kombinationen bleiben
  beim Browser (Kopieren), Umschalt+Tab verlässt das Terminal (keine Tastaturfalle). Die Ausgabe
  ist ein Zeilenpuffer: `\r`, `\b`, `\t`, Löschen in der Zeile, Cursor links/rechts und
  Bildschirm löschen werden verstanden, Farben und Cursor-Adressierung verworfen.
  Vollbildprogramme (vim, top) werden daher nicht richtig dargestellt. Die Größe in Zeichen
  wird per `ResizeObserver` aus der Fläche und einer Messprobe der Schrift berechnet und
  entprellt gemeldet.
- **Vorgeschlagene API (`z-terminal`):**
  - Inputs: `label: string` (Pflicht, Accessible Name), `inputLabel: string`,
    `sendLabel: string`, `keyboardHint: string` (Hinweis, per `aria-describedby` verknüpft),
    `readonly: boolean` (Wiedergabe: keine Eingabe, kein Cursor), `disabled: boolean`,
    `scrollback: number` (5000 Zeilen), `resizeDebounceMs: number` (150), `maxSize: number`
    (1000 Spalten/Zeilen).
  - Methoden: `write(data: string | Uint8Array)` (UTF-8 auch über Grenzen von Blöcken hinweg),
    `clear()`, `focus()`, `measure(): { cols: number; rows: number } | undefined`, `dispose()`.
  - Outputs: `typed: string` (Eingabe als Terminal-Bytes, entspricht xterms `onData`),
    `resized: { cols: number; rows: number }` (entprellt, entspricht `onResize`). Im Platzhalter
    heißen sie so, weil die Lint-Regeln Outputs mit `on`-Präfix und native Ereignisnamen
    (`resize`) verbieten.
  - Wünsche über den Platzhalter hinaus: echte Emulation (Bildschirmpuffer mit
    Cursor-Adressierung, alternativer Bildschirm, 256 Farben über `--chart-*`/Status-Tokens oder
    eigene Terminal-Tokens), Auswahl und Kopieren per Maus, Suche im Verlauf, Schriftgröße
    einstellbar, Fokusring und Cursor nach Tokens, sichtbarer Hinweis „Tastatur wird erfasst“.
- **Verwendet in:** `features/terminal/terminal-panel.html` (Seite `servers/:id/terminal`),
  `features/terminal/replay-page.ts` (Wiedergabe unter `audit/terminal-sessions/:sessionId`,
  `readonly`), `features/k8s-explorer/pod-exec.ts` (Exec in einen Container über dieselben
  Terminal-Bausteine, Ticket statt Server-Sitzung) und `features/containers/container-exec.ts`
  (Exec in einen Docker-/Podman-Container über `/ws/containers/exec`).

### YAML-/Code-Editor

- **Zweck:** YAML von Kubernetes-Objekten bearbeiten (Server-Side Apply nach Dry-Run) und die
  eigenen Werte (`values.yaml`) einer Helm-Installation oder eines Upgrades schreiben; dieselbe
  Fläche zeigt YAML, Manifeste und Standardwerte schreibgeschützt. `z-code` hat kein Eingabefeld,
  `textarea[zInput]` fängt Tab nicht ab (YAML braucht Leerzeichen-Einrückung).
- **Platzhalter:** `app-ph-code-editor` (`placeholders/code-editor/code-editor.ts`), gebaut aus
  `z-field` und `textarea[zInput] mono`; schreibgeschützt ein fokussierbarer, benannter
  `pre`-Bereich, der vertikal scrollt (lange Zeilen umbrechen, nie seitliches Scrollen der Seite).
  Tab rückt um zwei Leerzeichen ein (auch einen markierten Block), Umschalt+Tab rückt aus; nach
  Escape verlässt das nächste Tab das Feld, die Tastatur bleibt nie gefangen. Statuszeile mit
  Zeilen- und Zeichenzahl.
- **Vorgeschlagene API (`z-code-editor`):**
  - Inputs: `label: string` (Pflicht), `language: 'yaml' | 'json' | 'text'` (heute nur
    informativ), `readonly: boolean`, `rows: number` (16), `hint`, `error`, `placeholder`,
    `emptyText` (schreibgeschützt und leer), `maxLength: number` (0 = keine Grenze),
    `statusText: (zeilen, zeichen) => string` (deutscher Standard)
  - Two-way `value: string`; als `FormValueControl<string>` wünschenswert
  - Wünsche über den Platzhalter hinaus: Syntaxhervorhebung und Einklappen für YAML/JSON,
    Zeilennummern, Fehler-Markierung einer Zeile (der Dry-Run meldet Zeile/Spalte), Suchen,
    Validierung gegen ein JSON-Schema (Playbooks liefern es mit `ListPlaybooks.schema_json`),
    Hervorhebung von `${VAR}`-Referenzen mit Hinweis auf Variablen, die in der Umgebung eines
    Compose-Stacks fehlen.
- **Verwendet in:**
  - `features/k8s-explorer/yaml-panel.ts`: YAML-Tab des Objekt-Details (Ansicht und Bearbeiten).
    Bei maskierten Secrets bleibt Bearbeiten abgeschaltet, damit die Maske nie als Wert
    gespeichert wird.
  - `features/helm/helm-install-page.ts`, `features/helm/upgrade-panel.ts`: eigene Werte
    (Grenze aus `helm-settings.json`, `maxValuesBytes`).
  - `features/helm/helm-chart-page.ts`, `features/helm/helm-release-detail.ts`: README (als
    Text, kein Markdown-Rendering), Standardwerte, Werte und Manifest eines Releases,
    schreibgeschützt.
  - `features/compose/stack-editor.ts`: Compose-YAML eines Stacks (Grenze aus
    `compose-settings.json`).
  - `features/playbooks/playbook-editor.ts`: JSON-Ansicht eines Playbooks (Sprache `json`).

### Diff-Ansicht

- **Zweck:** Änderungen vor dem Anwenden zeigen: den nativen Diff eines Firewall-Plans
  (nftables, ufw, firewalld) und die gerenderte Konfiguration, die Änderungen nach einem Dry-Run
  im YAML-Editor des Kubernetes-Explorers und je Ressource in der Vorschau von Helm-Installation
  und -Upgrade. `z-code` kennt keine Markierung von Zeilen.
- **Platzhalter:** `app-ph-diff-view` (`placeholders/diff-view/diff-view.ts`): Unified-Diff
  oder (`mode="plain"`) ganze Konfiguration in Mono, hinzugefügte Zeilen auf
  `--success-subtle`, entfernte auf `--danger-subtle`, `@@`-Abschnitte und `---`/`+++`-Köpfe
  gedämpft. Das führende „+“/„-“ bleibt sichtbar, damit die Bedeutung nicht nur an der Farbe
  hängt. Fokussierbarer, benannter Bereich, der vertikal scrollt; lange Zeilen umbrechen.
- **Vorgeschlagene API (`z-diff-view`):** Inputs `text: string` (Unified-Diff oder Klartext),
  `label: string` (Pflicht, Accessible Name), `emptyText: string` (ohne Änderungen),
  `mode: 'diff' | 'plain'`. Wünsche über den Platzhalter hinaus: Zeilennummern,
  Kopieren-Aktion, Kontext einklappen, zweispaltige Ansicht (vorher/nachher) für breite
  Bildschirme.
- **Verwendet in:** `features/firewall/plan-view.ts` (Plan vor „Anwenden“),
  `features/k8s-explorer/yaml-panel.ts` (zeilenweiser Vergleich „geladen“/„bearbeitet“, im
  Frontend berechnet), `features/helm/helm-plan-view.ts` (Diff vom Panel).

## Vorschläge ohne Platzhalter

### Schlüssel-Wert-Editor (Labels)

- **Zweck:** Liste von Schlüssel/Wert-Paaren bearbeiten (Labels von Servern, später Clustern
  und Alarmregeln), mit Zeile hinzufügen/entfernen und Fehlern pro Feld sowie für die Liste
  (doppelte Schlüssel).
- **Heute:** `app-label-editor` (`shared/label-editor/`) aus `z-field`, `input[zInput]`,
  `button[zBtn]` zusammengesetzt; bindet ein Signal-Forms-Array (`FieldTree<{key,value}[]>`).
- **Vorgeschlagene API (`z-key-value-editor`):** Input `rows: FieldTree<{ key: string; value: string }[]>`,
  `keyLabel`, `valueLabel`, `addLabel`, `removeLabel: (key: string) => string`; die
  Validierung bleibt im Schema des Aufrufers.
- **Verwendet in:** Server-Detail (Labels), Dialog „Server hinzufügen“, Labels eines
  Kubernetes-Nodes (`features/k8s-nodes/labels-dialog.ts`).
- **Taints:** Zeilen aus Schlüssel, Wert und Effekt (`z-select`) mit Entfernen-Knopf baut
  `features/k8s-nodes/taints-dialog.ts` heute selbst. Eine optionale dritte Spalte
  (`extraColumn: { label, options: ZOption[] }`) würde Labels und Taints abdecken.

### Datum-und-Uhrzeit-Feld

- **Zweck:** Einen Zeitpunkt wählen: Start einer geplanten Update-Installation, „Stumm bis“ einer
  Alarm-Stummschaltung, Ende eines Wartungsfensters.
- **Heute:** natives `<input zInput type="datetime-local">` in `z-field`; Darstellung und
  Bedienung hängen vom Browser ab, die Zeitzone steht nur im Hinweistext.
- **Vorgeschlagene API (`z-datetime`):** Signal-Forms-fähig (`FormValueControl<Date | null>`),
  `min`/`max: Date`, Minutenschritt, Anzeige im deutschen Format „18.09.2026, 15:55“,
  sichtbare Zeitzone.
- **Verwendet in:** `features/updates/install-dialog.ts`, `features/alerts/silence-dialog.ts`
  (neben Dauern per `z-select`), `features/clusters/maintenance-dialog.ts`.
- **Reines Datum (`z-date`):** Ablaufdatum eines SSH-Schlüssels
  (`features/ssh-keys/key-dialog.ts`), heute natives `input[zInput][type=date]`.
  `FormValueControl<string>` im ISO-Format, `min`/`max`, Anzeige „31.12.2026“.

### Mehrfachauswahl mit Suche

- **Zweck:** Mehrere Einträge aus einer langen Liste wählen: Kanäle und Server einer Alarmregel
  (Bereich „Bestimmte Server“), Server beim Hinzufügen zu einem Cluster (mit Label-Filter und
  „Alle auswählen“).
- **Heute:** ein `fieldset` mit je einem `z-checkbox` pro Eintrag
  (`features/alerts/rule-dialog.html`), beim Server-Picker zusätzlich `z-input-group` als
  Filter und ein indeterminate „Alle auswählen“ (`features/clusters/add-members-dialog.ts`).
  Ebenso die zusätzlichen Gruppen eines Linux-Benutzers (`features/accounts/user-dialog.ts`,
  oft 30 bis 60 Gruppen je Server: Filterfeld plus Checkbox-Liste mit Zähler „n Gruppen
  gewählt“). Ebenso die Zielserver eines Compose-Stacks und die Server im Ausrollen-Dialog
  (`features/compose/stack-editor.ts`, `features/compose/deploy-dialog.ts`) sowie die Server im
  Ausführungs-Assistenten der Playbooks (`features/playbooks/run-wizard.ts`), jeweils mit „Alle
  auswählen“. Bei vielen Einträgen wird der Dialog lang.
- **Vorgeschlagene API (`z-multi-select`):** Signal-Forms-fähig (`FormValueControl<string[]>`),
  `options: ZOption[]`, Suche ab n Einträgen, gewählte Einträge als entfernbare Tags,
  „Alle (gefilterten) auswählen“, gewählte Einträge oben anheften, Obergrenze
  (`maxSelected`) mit Fehlermeldung, `placeholder`, `emptyText`, Tastaturbedienung wie
  `z-combobox`.

### Tag-Eingabe für Rollen

- **Zweck:** Rollen von Mitgliedern und Konfigurationselementen („web“, „db-primary“).
  Heute: kommagetrennter Text in `input[zInput]`, Darstellung als `z-badge`-Liste
  (`features/clusters/roles-dialog.ts`, `features/clusters/config-item-dialog.html`).
- **Vorgeschlagene API (`z-tag-input`):** `FormValueControl<string[]>`, `pattern`,
  `maxTags`, Fehlermeldung je Tag, Entfernen per Knopf mit Accessible Name.

### Feld für Geheimnisse

- **Zweck:** Write-only-Werte (SMTP-Passwort, Discord-Webhook-URL, Telegram-Bot-Token): das
  Panel liefert nur „gesetzt ja/nein“. Heute: `z-badge` „Gesetzt“ plus Knopf „Ersetzen“, danach
  ein `input[zInput][type=password]` mit Knopf „Beibehalten“
  (`features/alerts/channel-dialog.html`).
  Gleiches Muster für die Zugangsdaten von Helm-Repositories
  (`features/helm/repository-dialog.ts`), die S3-Schlüssel der etcd-Snapshots im
  Provisionierungs-Assistenten, die S3-Zugangsdaten der Backup-Ziele und Datenbank-Passwörter
  der Backup-Jobs (`features/backups/target-dialog.ts`, `features/backups/job-editor-dialog.ts`)
  sowie geheime Umgebungsvariablen eines Compose-Stacks (`features/compose/env-editor.ts`:
  leer lassen behält den gespeicherten Wert).
- **Vorgeschlagene API (`z-secret-field`):** Inputs `label`, `isSet: boolean`, `setLabel`
  („Gesetzt“), `replaceLabel`, `keepLabel`, `hint`, `error`; Two-way `replacing: boolean`;
  `FormValueControl<string>` für den neuen Wert; optional Sichtbar-Umschalter.
- **Lesende Variante:** Secret-Werte im Kubernetes-Explorer
  (`features/k8s-explorer/secret-values.ts`) stehen maskiert (`••••••••`) mit „Aufdecken“
  (nach frischem zweitem Faktor), „Verbergen“ und „Kopieren“ in einer Tabelle und verbergen sich
  nach einer konfigurierten Zeit wieder. Ein Baustein mit `revealed`-Zustand, Auto-Verbergen und
  Kopieren würde das vereinheitlichen.

### Dauer-Eingabe

- **Zweck:** „für“-Dauer, Auto-Behebung und Erinnerungsintervall von Regeln. Heute: Sekunden
  in einem `input[zInput]`, die lesbare Dauer („entspricht 5 min“) steht im Hinweis.
- **Vorgeschlagene API (`z-duration`):** `FormValueControl<number>` in Sekunden, Eingabe als
  Zahl plus Einheit (s/min/h/d), `min`/`max`.

### Seitenleiste/Drawer für Details

- **Zweck:** Details eines Tabelleneintrags (hier: Status und Protokoll einer systemd-Unit)
  neben der Tabelle öffnen, ohne die Seite zu verlassen. `z-dialog` ist auf 480 px begrenzt und
  modal, daher zu schmal für ein Protokoll.
- **Heute:** zwei `z-panel` unter der Tabelle (`features/server-services/unit-detail.ts`) mit
  Schließen-Knopf im Panel-Kopf. Node-Detail (`features/k8s-nodes/k8s-node-detail.ts`, zusätzlich
  eigene Route `/kubernetes/:id/nodes/:node`), Objekt-Detail des Explorers und Release-Detail von
  Helm ersetzen die Tabelle im Tab („Zurück zur Liste“); mit einem Drawer bliebe die Liste
  sichtbar.
- **Vorgeschlagene API (`z-drawer`):** nicht modal, rechts, Breite per Token, `title: string`,
  Two-way `open: boolean`, Escape schließt, Fokus kehrt zum Auslöser zurück.

### Fortschrittsbalken

- **Zweck:** Fortschritt eines laufenden Auftrags in Prozent (0–100 oder unbestimmt).
  `z-metric` mit `percent` passt nicht: der Balken wird ab 80 % gelb und ab 95 % rot, ein fast
  fertiger Auftrag sähe wie eine Warnung aus.
- **Heute:** Prozentwert als Text („Fortschritt: 40 %“) neben dem Status-Badge.
- **Vorgeschlagene API (`z-progress`):** `value: number | null` (null = unbestimmt),
  `label: string` (Pflicht, Accessible Name), `role="progressbar"` mit `aria-valuenow`,
  neutrale Farbe, keine Animation außer unter `prefers-reduced-motion: no-preference`.
- **Verwendet in:** Rollout-Detail und Ausführungs-Assistent der Playbooks
  (`features/rollouts/rollout-detail.html`, `features/playbooks/run-wizard.ts`) zeigen den
  Fortschritt bis dahin mit `z-metric` und `[percent]` („3 von 8 Schritten“).

### Schritt-/Batch-Fortschritt

- **Zweck:** Rollout-Detail (`features/rollouts/rollout-detail.html`) und Plan-Vorschau der
  Kubernetes-Provisionierung (`features/k8s-provisioning/plan-preview.ts`): Batches mit ihren
  Schritten und Status, aktueller Batch hervorgehoben. Heute: ein `z-panel` je Batch mit
  `z-table`, Status als `z-badge`, Gesamtfortschritt als `z-metric` („3 von 8 Schritten“).
- **Wunsch:** `z-timeline` (oder eine Variante von `z-stepper`, der heute nur „erledigt/aktuell“
  kennt und für zwei bis vier Bestellschritte gedacht ist) mit Status je Stufe
  (wartet/läuft/ok/Fehler/übersprungen) und `aria-current="step"`; zusammen mit dem
  Fortschrittsbalken.

### Soll/Ist-Liste (Drift)

- **Zweck:** Drift-Bericht (`features/clusters/drift-panel.html`): je Server und Element die
  Unterschiede als Pfad, Soll- und Ist-Wert. Heute: `ul`-Liste in einer `z-table`-Zelle,
  „Soll“/„Ist“ als `z-muted`; Screenreader bekommen ein ausgeschriebenes Label
  („Pfad: Soll 10, Ist 60“).
- **Vorgeschlagene API (`z-diff-list`):** Input `items: { path, expected, actual }[]`,
  `expectedLabel`/`actualLabel`, `emptyLabel` für leere Werte, optional einklappbar ab N
  Einträgen.
  Anders als die „Diff-Ansicht“ (Textzeilen) vergleicht sie einzelne Werte.

### Wiedergabe-Steuerung

- **Zweck:** Aufgezeichnete Sitzung abspielen: Abspielen/Pausieren, von vorn, Geschwindigkeit,
  Position „0:12 von 3:45“.
- **Heute:** `button[zBtn]` plus `z-segment` (1×, 2×, 4×, 8×) und eine Textzeile mit
  `role="status"` (`features/terminal/replay-page.ts`). Eine Zeitleiste zum Springen fehlt.
- **Vorgeschlagene API (`z-player-controls`):** `playing: boolean` (two-way),
  `position`/`duration: number` (Sekunden), `speeds: number[]`, `speed` (two-way),
  Output `seek: number`; Zeitleiste als `input type="range"` mit `aria-valuetext`.

### Zähler im Header

- **Zweck:** Zahl der aktiven kritischen Alarme im App-Header, als Link nach `/alerts`.
  Heute: `app-alert-badge` (`features/alerts/alert-badge.ts`) = `a[routerLink]` mit
  `z-badge status="danger" dot`, in der Shell als `zHeaderEnd` vor dem Benutzernamen
  (`shell/shell.html`); ohne aktive kritische Alarme rendert er nichts.
- **Wunsch:** offizielles Muster für einen Zähler/Indikator im `z-app-header` (z. B.
  `a[zHeaderIndicator]` mit Icon, Zahl und Accessible Name), damit Fokus-Ring und Abstände
  zu den anderen Header-Elementen passen.

### Text mit Kopieren-Aktion

- **Zweck:** SHA256-Fingerabdrücke von SSH-Schlüsseln in Tabellen (Bibliothek, verwaltete und
  fremde Schlüssel eines Benutzers) sind lang und werden zum Abgleich mit `ssh-keygen -lf`
  kopiert. Heute: Text in einer `z-mono`-Zelle (`features/ssh-keys/ssh-keys-page.html`,
  `features/accounts/authorized-keys-panel.ts`).
- **Vorgeschlagene API (`z-copy-text`):** Inputs `value`, `copyLabel` (Accessible Name),
  `copiedLabel`, optional `truncate` (Mitte gekürzt mit vollem Wert im Tooltip).

### Ein-/Aus-Schalter mit sichtbarer Beschriftung

- **Zweck:** Ansichtsschalter wie „Systemkonten anzeigen“ (`features/accounts/accounts-tab.html`)
  und „Abgelaufene Schlüssel anzeigen“ (`features/ssh-keys/ssh-keys-page.html`). `z-toggle` hat
  kein eigenes Label; heute steht er mit einem `span` (per `ariaLabelledby` verbunden) in einem
  `z-cluster`, wodurch ein Klick auf den Text nicht umschaltet.
- **Wunsch:** optionaler projizierter Label-Text in `z-toggle` (wie bei `z-checkbox`), oder
  ein dokumentiertes Muster für einen Schalter außerhalb von `z-setting`.

### Hinweistext an `z-checkbox`

- **Zweck:** Die Optionen des Drain-Dialogs (`features/k8s-nodes/drain-dialog.ts`) brauchen je
  einen erklärenden Satz unter der Checkbox; heute ein `span.caption` plus `ariaDescribedby`.
- **Wunsch:** Input `hint: string`, der den Satz rendert und selbst verknüpft.

### Breiter Dialog

- **Zweck:** Der Vorlagen-Editor der Firewall (`features/firewall/template-dialog.ts`) enthält die
  volle Regeltabelle (sechs Spalten plus Aktionen). In `z-dialog` mit 480 px Breite scrollt die
  Tabelle horizontal.
- **Wunsch:** Input `size: 'md' | 'lg' | 'xl'` an `z-dialog` (oder `ZDialog.open(..., { width })`
  als dokumentierter Weg).

### Tabellen-Gruppen mit Überschrift

- **Zweck:** Die RBAC-Bindungen eines Kubernetes-Clusters (`features/kubernetes/rbac-panel.ts`)
  erscheinen je Geltungsbereich (clusterweit, je Namespace) als eigene Tabelle mit Überschrift.
  Heute trägt jede Tabelle eine `<caption>` mit Token-Abständen im Inline-Stil.
- **Wunsch:** eine Gruppenzeile oder ein `caption`-Input an `table[zTable]` bzw.
  `z-table-container` mit festgelegtem Stil.

### Gruppierte Navigation mit Filter

- **Zweck:** Der Typ-Navigator des Kubernetes-Explorers
  (`features/k8s-explorer/resource-navigator.ts`) zeigt Workloads, Netzwerk, Konfiguration,
  Speicher, Cluster und je API-Gruppe eine Gruppe „Custom Resources“, oft mehr als zehn Gruppen
  mit Filterfeld. `z-sidebar`/`z-nav` sind auf wenige feste Bereiche ausgelegt; heute baut der
  Navigator Listen aus `button[zBtn="ghost"]` mit `aria-current`.
- **Wunsch (`z-nav-tree`):** einklappbare Gruppen, Zähler, Filter und Tastaturnavigation
  (Pfeiltasten).

### Kompakte Tag-Liste

- **Zweck:** Von Kubernetes verwaltete Labels und Taints eines Nodes
  (`features/k8s-nodes/k8s-node-detail.html`) stehen als `z-badge`-Liste in Mono; bei typisch
  10 bis 20 Labels je Node wird die Zeile lang.
- **Wunsch:** umbrechende Tag-Liste mit „n weitere“-Aufklappen.

### Markdown-Anzeige

- **Zweck:** README von Helm-Charts (`features/helm/helm-chart-page.ts`) erscheint heute als Text
  im Code-Editor (schreibgeschützt).
- **Wunsch (`z-markdown`):** sicheres Rendering (keine Roh-HTML-Blöcke, Links mit
  `rel="noopener noreferrer"`, Bilder nur nach Freigabe).

### Live-Kennzeichen im Panel-Kopf

- **Zweck:** Zustand eines Live-Streams: Monitoring-Tab (Live / Verbinde / Abfrage) und
  Ressourcentabelle des Explorers (Lädt / Synchronisiert / Live / Verbindet neu / Abfrage /
  Fehler), heute je ein `z-badge` in `[zPanelActions]`; die Server-Übersicht und die Alarme zeigen
  ihren Stream ähnlich.
- **Wunsch (`z-live-indicator`):** Input `state` mit festen Varianten, damit alle Live-Ansichten
  gleich aussehen.

### Umsortierbare Liste

- **Zweck:** Schritte eines Playbooks ordnen (`features/playbooks/playbook-editor.ts`). Heute
  Karten aus `z-panel` mit Knöpfen „nach oben“, „nach unten“ und „entfernen“.
- **Vorgeschlagene API (`z-sortable-list`):** Einträge per Tastatur und Zeiger umsortieren,
  Ansage der neuen Position über eine Live-Region, Two-way `order: string[]`.

### Eingaben in Tabellenzellen

- **Zweck:** Umgebungsvariablen eines Compose-Stacks (Name, Wert, Geheim-Schalter) in einer
  Tabelle bearbeiten (`features/compose/env-editor.ts`). Heute `input[zInput]` in `table[zTable]`,
  Fehler je Zeile als `z-badge status="danger"`.
- **Wunsch:** kompaktes `z-field` ohne sichtbares Label (Accessible Name per Input), das den
  Fehlertext unter der Eingabe in der Zelle zeigt.

### Untertitel an `z-game-tile`

- **Zweck:** Im Anlege-Assistenten der Gameserver (`features/gameservers/gameserver-create.ts`)
  steht der empfohlene Arbeitsspeicher heute im Input `price`, weil die Kachel keine freie
  Zusatzzeile hat.
- **Wunsch:** Input `subtitle: string` (neutral formatiert, kein Preis-Stil).

## Hinweise zu Verhalten und Setup der Bibliothek

### `z-app-header` ohne Links

- Unter 900 px rendert der Header immer den Menüknopf, auch wenn keine `zHeaderLink`s projiziert
  sind. Wunsch: den Knopf weglassen, wenn die Navigation leer ist (relevant für Seiten wie den
  Login). ZenitDeck nutzt den Header derzeit nur mit Links und ist nicht betroffen.

### Theme-Init-Skript und CSP

- `ng-add --themes` schreibt das Skript inline. Mit `script-src 'self'` (ohne Hash/Nonce) wird es
  blockiert. Wunsch: Option in `ng-add`, das Skript als Datei (z. B. `public/zenit-theme-init.js`)
  abzulegen und per `<script src>` einzubinden. ZenitDeck erzeugt die Datei derzeit mit
  `panel-frontend/scripts/theme-init.mjs` aus `zenitThemeInitScript()`.

### `ZDialog` und „Stoppen“

- Die Bibliothek rät, „Stoppen“ und „Neustart“ nicht zu bestätigen. Für systemd-Units fordert
  ZenitDeck die Bestätigung bewusst für **Stoppen** und **Autostart deaktivieren** (ein
  gestoppter `sshd` oder Datenbankdienst ist nicht per Klick rückgängig zu machen);
  Neustart/Neu laden/Starten bleiben ohne Dialog. Ebenso bestätigt werden das Pausieren und
  Abbrechen eines Rollouts und das vorzeitige Beenden einer Wartung, weil sie mehrere Server
  betreffen. Wunsch: diese Ausnahme für Infrastruktur-Panels in die Do-not-Liste aufnehmen.

## Für spätere Phasen erwartet

Noch nicht gebaut, hier vorgemerkt, damit die Platzhalter mit derselben Konvention entstehen:

| Komponente | Zweck | Phase |
| --- | --- | --- |
| Topologie | Cluster, Knoten und Beziehungen als Diagramm | Kubernetes |
