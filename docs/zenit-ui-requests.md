# zenit-ui: Wünsche aus ZenitDeck

Komponenten, die ZenitDeck braucht und die zenit-ui (Stand 0.2.4) nicht anbietet. Bis es sie
gibt, steht im Frontend ein gekapselter Platzhalter unter `panel-frontend/src/app/placeholders/`.
Seine Schnittstelle ist die hier vorgeschlagene, damit der Austausch nur den Import ändert.
Platzhalter bauen ausschließlich auf zenit-ui-Bausteinen auf.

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
- **Verwendet in:** Dialog „Server hinzufügen“ (`pages/servers/enroll-dialog.html`):
  Installationsbefehl im Tab „Schnellinstallation“ und die mehrzeiligen Befehle im Tab
  „Geprüfte Installation“.
- **Wunsch über den Platzhalter hinaus:** eine einzeilige Variante für kurze Werte wie den
  Fingerprint des Release-Keys (heute `input[zInput] mono readonly` in `z-field`, ohne
  Kopieren-Knopf), damit Werte zum Vergleichen nicht wie Befehle aussehen.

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
- **Verwendet in:** Server-Detail, Panel „Verlauf“ (`pages/servers/server-detail.html`).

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
  „Dateisysteme“).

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
    dass Auftragsverläufe Pseudo-Prioritäten brauchen), Virtualisierung (CDK virtual scroll) für
    mehr als 10 000 Zeilen, Treffer-Hervorhebung für einen Suchtext, Zeile kopieren, Zeitstempel
    relativ/absolut umschaltbar.
- **Verwendet in:**
  - `features/server-services/journal-view.html`: Unit-Details und Systemprotokoll auf der
    Seite „Dienste“ eines Servers (syslog-Prioritäten).
  - `features/updates/job-progress.ts`: Auftragsverlauf (Updates aktualisieren/installieren,
    Neustart, Drift-Prüfung) mit eigenen Stufennamen statt syslog-Prioritäten
    (`priorityNames`: 3 „fehler“, 4 „abbruch“, 5 „status“, 6 „schritt“, 7 „log“) und
    `showUnit=false`.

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
- **Verwendet in:** `features/terminal/terminal-panel.html` (Seite `servers/:id/terminal`) und
  `features/terminal/replay-page.ts` (Wiedergabe unter `audit/terminal-sessions/:sessionId`,
  `readonly`).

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
- **Verwendet in:** Server-Detail (Labels), Dialog „Server hinzufügen“.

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

### Mehrfachauswahl mit Suche

- **Zweck:** Mehrere Einträge aus einer langen Liste wählen: Kanäle und Server einer Alarmregel
  (Bereich „Bestimmte Server“), Server beim Hinzufügen zu einem Cluster (mit Label-Filter und
  „Alle auswählen“).
- **Heute:** ein `fieldset` mit je einem `z-checkbox` pro Eintrag
  (`features/alerts/rule-dialog.html`), beim Server-Picker zusätzlich `z-input-group` als
  Filter und ein indeterminate „Alle auswählen“ (`features/clusters/add-members-dialog.ts`).
  Bei vielen Servern wird der Dialog lang.
- **Vorgeschlagene API (`z-multi-select`):** Signal-Forms-fähig (`FormValueControl<string[]>`),
  `options: ZOption[]`, Suche ab n Einträgen, gewählte Einträge als entfernbare Tags,
  „Alle (gefilterten) auswählen“, `placeholder`, `emptyText`, Tastaturbedienung wie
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
- **Vorgeschlagene API (`z-secret-field`):** Inputs `label`, `isSet: boolean`, `setLabel`
  („Gesetzt“), `replaceLabel`, `keepLabel`, `hint`, `error`; Two-way `replacing: boolean`;
  `FormValueControl<string>` für den neuen Wert; optional Sichtbar-Umschalter.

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
  Schließen-Knopf im Panel-Kopf.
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

### Schritt-/Batch-Fortschritt

- **Zweck:** Rollout-Detail (`features/rollouts/rollout-detail.html`): Batches mit ihren
  Schritten und Status, aktueller Batch hervorgehoben. Heute: ein `z-panel` je Batch mit
  `z-table`, Status als `z-badge`, Gesamtfortschritt als `z-metric` („3 von 8 Schritten“).
- **Wunsch:** `z-timeline` (oder eine Variante von `z-stepper`, der heute nur „erledigt/aktuell“
  kennt und für zwei bis vier Bestellschritte gedacht ist) mit Status je Stufe
  (wartet/läuft/ok/Fehler/übersprungen) und `aria-current="step"`; zusammen mit dem
  Fortschrittsbalken.

### Diff-Ansicht Soll/Ist

- **Zweck:** Drift-Bericht (`features/clusters/drift-panel.html`): je Server und Element die
  Unterschiede als Pfad, Soll- und Ist-Wert. Heute: `ul`-Liste in einer `z-table`-Zelle,
  „Soll“/„Ist“ als `z-muted`; Screenreader bekommen ein ausgeschriebenes Label
  („Pfad: Soll 10, Ist 60“).
- **Vorgeschlagene API (`z-diff-list`):** Input `items: { path, expected, actual }[]`,
  `expectedLabel`/`actualLabel`, `emptyLabel` für leere Werte, optional einklappbar ab N
  Einträgen.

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
| YAML-/Code-Editor mit Diff | Kubernetes-Ressourcen, Konfigurationsdateien, Plan-Vorschau | Kubernetes, Dateien |
| Topologie | Cluster, Knoten und Beziehungen als Diagramm | Kubernetes |

## Kubernetes (Phase 2, Schritt 1)

Für Cluster-Liste, Import-Assistent, Cluster-Detail, kubeconfig-Dialog und RBAC-Tab
(`panel-frontend/src/app/features/kubernetes/`) reichen die vorhandenen Bausteine; es gibt
**keinen neuen Platzhalter**. Der Import-Assistent nutzt `z-stepper` und `z-option-group`
(Modus `full`/`readonly`) im Dialog, statt `z-wizard`, weil die Schritte nacheinander und nicht
untereinander erscheinen.

### Code-Block: weitere Verwendungen und Wünsche

- **Verwendet zusätzlich in:** Import-Assistent (`kubectl apply`-Befehl und Manifest-Adresse),
  kubeconfig-Dialog (Token einzeilig, kubeconfig-YAML zehnzeilig) und Dialog
  „Cluster-Agent im Cluster entfernen“ (Aufräum-Befehl).
- **Wunsch Download-Aktion:** optionaler Input `downloadName: string` (plus `downloadType`),
  der neben „Kopieren“ einen Knopf „Herunterladen“ zeigt und den Inhalt als Datei anbietet. Heute
  baut der kubeconfig-Dialog dafür einen eigenen Knopf (`features/kubernetes/download.ts`).
- **Wunsch Geheimnis-Variante:** Kennzeichnung „nur jetzt sichtbar“ (z. B. `secret`), die den
  Wert maskiert anzeigt, bis er aufgedeckt oder kopiert wird. Das kubeconfig-Token und das
  Import-Token stehen heute im Klartext im Block, begleitet von einer Warnung.

### Tabellen-Gruppen mit Überschrift

- **Zweck:** Die RBAC-Bindungen erscheinen je Geltungsbereich (clusterweit, je Namespace) als
  eigene Tabelle mit Überschrift. Heute trägt jede Tabelle eine `<caption>` mit Token-Abständen
  im Inline-Stil; gewünscht ist eine Gruppenzeile oder ein `caption`-Input an `table[zTable]`
  bzw. `z-table-container` mit festgelegtem Stil.
