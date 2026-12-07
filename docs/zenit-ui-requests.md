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
- **Verwendet in:** Dialog „Server hinzufügen“ (`pages/servers/enroll-dialog.html`).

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
| Live-Diagramm | Metriken (CPU, RAM, Netz) als Zeitreihe, `chart-1` bis `chart-4` | Metriken |
| YAML-/Code-Editor mit Diff | Kubernetes-Ressourcen, Konfigurationsdateien, Plan-Vorschau | Kubernetes, Dateien |
| Log-Viewer | lange, gefilterte Logs (journald, Pods) mit Folgen und Suche | Logs |
| Topologie | Cluster, Knoten und Beziehungen als Diagramm | Cluster |

`z-console` deckt einfache Live-Logs mit Befehlszeile ab; ob es für Log-Viewer oder Terminal
reicht, wird in der jeweiligen Phase geprüft.
