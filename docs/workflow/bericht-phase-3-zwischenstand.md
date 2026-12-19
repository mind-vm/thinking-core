# Bericht: Aufräumen nach 2.9 und Phase 3 bis 3.4 (Zwischenstand)

Stand: 16.12.2026. Releases: `workflow/v0.12.1` und `workflow/v0.13.0`.
Flowit: Plan Etappe 6 gemergt (Flowit #81).
Abschluss der Phase: [Bericht Phase 3](bericht-phase-3.md).

## Kurz

- **Aufräumen nach Phase 2.9** (`workflow/v0.12.1`): Zeiten in UTC, `next`
  ohne Kriterien, Freigabe ohne Antwort, Mermaid zeigt die änderbaren Werte.
- **Ein echter Fehler in v0.12.x gefunden und behoben** (`workflow/v0.13.0`):
  Eine im Diagramm eingefügte Freigabe konnte an der falschen Stelle im Code
  landen, wenn davor ein Name mit Umlauten, CJK-Zeichen oder Escapes stand.
- **Phase 3 bis 3.4:** Die Engine liefert eine Blueprint-Sicht (Ausführung als
  Pfeile, `if` mit Bedingung und Wahr/Falsch, Datendrähte nur, wo der AST sie
  beweist, änderbare Werte als Felder) über HTTP, CLI und MCP, dazu
  `GET /v1/me` und `GET /v1/workflows`.
- **Offen:** die Oberfläche im Browser (3.5, 3.6) und Flowit Etappe 6
  (Release 0.7.0), dann Bericht und `workflow/v0.14.0` (3.7).

## Was gebaut wurde

| PR | Inhalt | Release |
| --- | --- | --- |
| #175 | Mermaid zeigt Schwelle und Fristen als zweite Zeile; Operator gedreht, wenn die Zahl links steht; `<` und `>` in allen Beschriftungen maskiert; geschütztes Leerzeichen in Zahlen | v0.12.1 |
| #176 | Zeiten in Fällen, Diagramm-Änderungen, Vorlagen und Prüfansicht in UTC; `next` nennt bei einem Fall ohne Kriterien die Reihenfolge, die die Engine annimmt; „no answer, the run waits“ und „(no approver role named)“ in der Vorlage | v0.12.1 |
| #177 | Fachkonzept Phase 3, ADR-0038 (Blueprint-Sicht), ADR-0039 (die Engine liefert ihren Editor aus), Berichtigung „Flowit ist privat“ | – |
| #178 | Datenfluss-Analyse aus dem AST (`diagram/dataflow.go`) | v0.13.0 |
| #179 | `diagram.BlueprintOf`: Exec-Teil Id für Id gleich FlowJSON, Daten- und reine Knoten, Inline-Felder aus `data.edits`, `maxConnections` an Verzweigungen | v0.13.0 |
| #180 | `GET /v1/me`, `GET /v1/workflows` | v0.13.0 |
| #181 | Knoten-Enden aus dem Quelltext (`scriptcheck.NodeEnd`) statt goja `Idx1()` | v0.13.0 |
| #182 | Blueprint über Engine (eigener Cache), HTTP (`?format=blueprint`), CLI und MCP; Agent-Pins aus dem `output_schema` | v0.13.0 |
| Flowit #81 | Plan Etappe 6 (FL-92 bis FL-96, P55 bis P60, Release 0.7.0) mit Messungen | – |

Die Code-PRs #175, #176, #178, #179, #181 und #182 hat vor dem Merge ein
unabhängiges Opus-Review geprüft, mit Proben statt nur Lesen. #177 (nur
Dokumente) und #180 (zwei kleine Routen) habe ich als Teamlead selbst gelesen.
Gemergt wurde nur bei grüner CI.

## Was die Reviews gefunden haben

Alle sechs Reviews fanden echte Fehler. Alle wurden vor dem
Merge behoben, jeweils mit einem Test, der ohne den Fix fehlschlägt.

- **#175:** Bei `10000 < betrag` zeigte das Bild „< 10 000“, obwohl „über
  10 000“ gemeint ist; Namen und Rollen mit `<…>` brachten Markup ins SVG.
- **#176:** Der neue `next`-Text nannte eine Reihenfolge, die die Engine
  ablehnt (Szenarien vor der Bestätigung); Vorlagen-Zeiten blieben lokal.
- **#178, der wichtigste Befund der Phase:** Ein Wert, den das Skript ändert
  (`k.betrag = 0`, `k.items.push(1)`, über Aliase oder Funktionen), behielt
  seinen Draht. Das Diagramm hätte eine Herkunft behauptet, die nicht stimmt,
  genau was ADR-0038 ausschließt. Es brauchte vier Runden, bis keine bekannte
  Lücke mehr blieb (direkte Schreibstellen, Aliase, Rückgabewerte von
  Funktionen, Funktionen in Objekten). Dazu doppelte Ids (vom Fuzzer) und
  Drähte zu Namen außerhalb ihres Gültigkeitsbereichs.
- **#179:** Fristen über eine Konstante (`const FRIST = ms("2d")`) hatten
  kein Feld, und ihr Wert stand nirgends im Bild; ein gesperrtes Feld saß auf
  einem verbundenen Pin und war unsichtbar.
- **#181:** Optionale Verkettung (`x?.abcdef`), private Namen und `new X()`
  fehlten noch; zwei der neuen Tests liefen auch auf dem alten Stand grün und
  schützten nichts.
- **#182:** Packs `["x|blueprint"]` und `["x"]` ergaben denselben
  Cache-Schlüssel, die Diagramm-Route antwortete dann mit 500.

## Der Fehler in v0.12.x

goja berechnet das Ende eines Namens als Anfang plus Länge des Namens in
seiner eigenen Kodierung (UTF-16 für Nicht-ASCII, dekodiert bei Escapes),
nicht in Bytes des Quelltexts. Endete die Anweisung vor der Einfügestelle auf
so einem Namen, setzte `add_approval` an der falschen Stelle ein. Das Ergebnis
war gültiger Code, also nahm die Prüfung es an: `return abcdef;` wurde
`return a; …;bcdef;`. Bei Umlauten wie `größe` wurde die Änderung abgelehnt
statt verfälscht. `set_threshold` und `set_deadline` waren nicht betroffen.
Dieselbe Ursache gab falsche Spalten in `data.src`, unbrauchbare Mutanten und
in einzelnen Fällen einen internen Fehler beim Diagramm. Die Tag-Nachricht von
`workflow/v0.13.0` beschreibt das; wer v0.12.x nutzt, sollte aktualisieren.

## Demo und Messungen

- **Demo** (nur lokal, wieder abgebaut): Die Rechnungsfreigabe lief in einer
  Blueprint-Ansicht mit Flowit 0.6.2. Schwelle und Fristen ließen sich im
  Knoten ändern, Einreichen, Bestätigen, Vorschlagen und Veröffentlichen gingen
  bis zur neuen Version durch; die Zwei-Personen-Regel griff. Die Datendrähte
  leitete die Demo noch mit regulären Ausdrücken ab; das hat jetzt die Engine
  übernommen (#178, #179).
- **Flowit 0.6.2 gemessen** (Plan Etappe 6):
  - Beim Laden bleiben alle Kanten einer Verzweigung erhalten, aber eine
    weitere Verbindung im Editor löscht alle Zweige auf einmal. Die Engine
    setzt deshalb `maxConnections`.
  - Felder schreiben im Nur-Lese-Modus weiter, und ein Doppelklick fügt dort
    einen Reroute-Knoten ein.
  - Der Store verliert `parentId`, das Layout legt dann alles in den ersten
    Rahmen.
- **Golden in Flowit geladen:** 26 Knoten und 41 Kanten, keine Fehler, die vier
  Felder zeigen ihre Werte. Gesperrte Felder sind in 0.6.2 noch editierbar;
  deshalb darf die Oberfläche erst mit Flowit 0.7.0 ausgeliefert werden.

## Was offen ist

| Schritt | Inhalt | Auslöser |
| --- | --- | --- |
| Flowit P56 bis P60 | Felder mit `readonly`/`hint`/`initial`, Pin-Beschreibungen, Nur-Lese-Regel, Rahmen per `parentId`, kompakte Knoten; Release 0.7.0 | nächster Schritt |
| 3.5 | `workflow/ui`, `serve --ui`, vendortes Flowit 0.7.0, Ansicht und Live-Stand | Flowit 0.7.0 |
| 3.6 | Bearbeiten im Browser bis zur Veröffentlichung, Browser-Test mit drei Personen | 3.5 |
| 3.7 | Bericht Phase 3, ADR-0038/0039 auf Working, `workflow/v0.14.0` | 3.6 |
| Rahmen in der Sicht | `parentId` je Abschnitt | Flowit FL-95 |
| Lese-Recht | eigene Rolle für Diagramm, `/v1/me`, `/v1/workflows` | Kundenwunsch |
| goja-Enden | `a ++` mit Leerzeichen, Regex ohne `;` (ASCII, nicht behoben) | ein Fall im Feld |
| Offene Frage 2 (Phase 2) | Ausgabe-Schema, das den Prompt ändert | unverändert offen |

Aus dem Bericht zu 2.9 bleiben die dort genannten Punkte mit ihren Auslösern
bestehen; die drei Kleinigkeiten aus dem Live-Lauf sind mit v0.12.1 erledigt.
