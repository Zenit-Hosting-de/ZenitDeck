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

### `z-app-header` ohne Links

- Unter 900 px rendert der Header immer den Menüknopf, auch wenn keine `zHeaderLink`s projiziert
  sind. Wunsch: den Knopf weglassen, wenn die Navigation leer ist (relevant für Seiten wie den
  Login). ZenitDeck nutzt den Header derzeit nur mit Links und ist nicht betroffen.

### Theme-Init-Skript und CSP

- `ng-add --themes` schreibt das Skript inline. Mit `script-src 'self'` (ohne Hash/Nonce) wird es
  blockiert. Wunsch: Option in `ng-add`, das Skript als Datei (z. B. `public/zenit-theme-init.js`)
  abzulegen und per `<script src>` einzubinden. ZenitDeck erzeugt die Datei derzeit mit
  `panel-frontend/scripts/theme-init.mjs` aus `zenitThemeInitScript()`.

## Für spätere Phasen erwartet

Noch nicht gebaut, hier vorgemerkt, damit die Platzhalter mit derselben Konvention entstehen:

| Komponente | Zweck | Phase |
| --- | --- | --- |
| Terminal | interaktive Shell (xterm-ähnlich) über WebSocket mit Ticket | Terminal-Feature |
| YAML-/Code-Editor mit Diff | Kubernetes-Ressourcen, Konfigurationsdateien, Plan-Vorschau | Kubernetes, Dateien |
| Log-Viewer | lange, gefilterte Logs (journald, Pods) mit Folgen und Suche | Logs |
| Topologie | Cluster, Knoten und Beziehungen als Diagramm | Cluster |

`z-console` deckt einfache Live-Logs mit Befehlszeile ab; ob es für Log-Viewer oder Terminal
reicht, wird in der jeweiligen Phase geprüft.
