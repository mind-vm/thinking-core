# Fachkonzept Phase 3: Der Workflow als Blueprint

Stand: 15.12.2026 · Status: abgestimmt vor dem Bau (Phase 3.0, nur Dokumente) · Grundlage:
[Fachkonzept Phase 2](fachkonzept-phase-2.md) (Abschnitte 20 und 22), [Bericht Phase 2.9](bericht-phase-2-9.md),
`workflow/v0.12.0`, Flowit `0.6.2`

Entscheidungen: [ADR-0038](../adr/0038-the-blueprint-is-a-second-projection-of-the-ast-exec-is-the-diagram-data-wires-are-only-what-the-ast-proves.md)
(die Sicht) und [ADR-0039](../adr/0039-the-engine-serves-its-own-editor-same-origin-token-in-session-storage.md)
(die Oberfläche).

## 1. Ziel

Kunden sollen den Workflow sehen und bedienen wie eine Blueprint der Unreal Engine:

- **Exec-Drähte** zeigen, was Schritt für Schritt läuft.
- Ein **`if`** hat einen Eingang „Bedingung“ und die Ausgänge „Wahr“ und „Falsch“.
- **Datendrähte** zeigen, woher ein Wert kommt (die Klassifizierung liefert `betrag`, die Bedingung und die Freigabe
  lesen ihn).
- Die **Werte, die das Diagramm ändern darf** (Schwelle, Frist), stehen als Feld im Knoten und sind dort direkt
  editierbar.
- Geändert wird **nur über den Weg aus Phase 2.9** (Fachkonzept Phase 2, 20.6, ADR-0037): ein Feld ändern wird eine
  typisierte Diagramm-Änderung, daraus ein eigener Fall, dann Prüfung, Bestätigung und Veröffentlichung durch eine
  zweite Person. Phase 3 kürzt davon nichts.

Ein Wegwerf-Prototyp hat gezeigt, dass das trägt, und das Problem gleich mit: Er leitete Datendrähte und Bedingungen
per regulärem Ausdruck aus dem Quelltext ab. Das ist genau das „Zeichnen“, das ADR-0029 ausschließt: Ein Draht, den
der Code nicht hat, wäre eine Behauptung, die ein Kunde freigibt. Phase 3 holt diese Ableitung in die Engine,
AST-basiert und exakt, und baut die Oberfläche darauf.

Phase 3 ändert den Core nicht, keinen Prompt und keine Skript-Funktion. Es gibt keine Migration.

## 2. Entscheidungen

| Nr. | Entscheidung | Warum (und was verworfen ist) |
| --- | --- | --- |
| **D1** | **Eigenes Format neben FlowJSON:** `?format=blueprint` an `GET /v1/workflows/{id}/diagram` und am Fall-Diagramm, Hülle `{meta, blueprint}` | Datenknoten im bestehenden Diagramm störten den Beweis von `diagram.Apply` („neu nur die angekündigten“), `Compare`, `Locate`, den Pfad-Replay von Live-Stand und Abdeckung (ein Datenknoten wäre ein „Knoten ohne beobachtbaren Aufruf“ und erfände Wege) und `diagram_version` müsste auf 2. Eine Projektion daneben ändert nichts davon. |
| **D2** | **Der Exec-Teil ist das FlowJSON, Id für Id** (Knoten, Kanten, Handle-Namen als Pin-Ids; `stage` bleibt als kompakter Knoten) | Dann gelten Live-Stand, Strom und Abdeckung ohne Übersetzung, und `data.edits` aus ADR-0037 adressiert dieselben Knoten. Ein Test macht die Gleichheit zur Invariante. |
| **D3** | **Eigene Knoten des Blueprints haben Ids mit `#`** (`#input`, `#const:LIMIT`, `<Verbraucher>#cond`); Datenkanten beginnen mit `d:` | Eine FlowJSON-Id hat immer die Form `<stage>/<art>:…`; eine Id mit `#` am Anfang kollidiert nie damit. Ein Konsument erkennt ohne Tabelle, was Ablauf und was Daten ist. |
| **D4** | **Datendrähte nur, wo der AST sie beweist** | Ein fehlender Draht ist sichtbar und ehrlich, ein falscher ist eine Behauptung (ADR-0029: „nichts wird erfunden“). Regeln in Abschnitt 3. |
| **D5** | **Geschlossene Liste reiner Knoten:** Vergleich, Nicht, Und/Oder, Standard (`??`), Dauer (`ms`), Konstante; alles andere ist **ein** Knoten „Ausdruck“ mit gekürztem Quelltext | Wie die Liste der Änderungen in ADR-0037: geschlossen, damit sie vollständig getestet ist. |
| **D6** | **Inline-Felder kommen aus `data.edits`, nicht aus der Oberfläche.** Die Engine schreibt je Feld die Bindung an die Änderung, den Ausgangswert und bei gesperrter Stelle `readonly` mit dem Grund | Die Oberfläche rät nicht, welches Feld welche Änderung ist. Eine neue Änderungsart erscheint ohne UI-Code. |
| **D7** | **Die Oberfläche lebt in `workflow/ui`, ausgeliefert von `workflow serve --ui` unter `/ui/`, Standard aus**, Flowit als vendortes `dist` mit `LICENSE`, `SOURCE` und Prüfsummen | Gleicher Origin wie die API: kein CORS, kein zweiter Deploy, dieselbe Version wie die Engine. Kein Abruf beim Build, damit `go install` reproduzierbar bleibt. Siehe [ADR-0039](../adr/0039-the-engine-serves-its-own-editor-same-origin-token-in-session-storage.md). |
| **D8** | **Anmeldung: Token einfügen, `sessionStorage`, `Authorization`-Header per `fetch`, Strom per `fetch`-Stream** | Keine Cookies (kein CSRF), kein Token in einer URL (nicht in Logs und Referrer), Lebensdauer = Tab. Das Restrisiko (XSS liest `sessionStorage`) deckt eine strikte CSP und das Verbot von `innerHTML`. SSO ist später eine eigene Seam. |
| **D9** | **Weiter keine Go-Abhängigkeit auf Flowit**, obwohl es öffentlich (MIT) ist | Die Typen sind klein; eine Abhängigkeit zöge Flowits Versionstakt in den Workflow-Release. Die Schema-Kopie wird auf den Flowit-Release von Etappe 6 aktualisiert. |
| **D10** | **Abschnitte als Rahmen mit ausdrücklicher Zugehörigkeit, Rahmen als Zeilen** (kein Subflow je Abschnitt) | Subflows verstecken den Gesamtablauf hinter Doppelklicks, und Datendrähte überqueren Abschnitte ständig; das hieße Port-Knoten für jeden Wert. |
| **D11** | **Keine Simulation, kein Speichern von Positionen, kein Bearbeiten der Struktur in der Oberfläche** | Wie 2.9: Struktur ändert der Assistent im Code. Gespeicherte Positionen bleiben zurückgestellt. |
| **D12** | **Offene Frage 2 des Fachkonzepts Phase 2 (Ausgabe-Schema und Prompt) bleibt offen** | Phase 3 *liest* das Ausgabe-Schema der gepinnten Agent-Version für Pins; sie erzwingt keines und ändert keinen Prompt. |
| **D13** | **Playwright ist lokal in `workflow/ui/e2e` erlaubt**, eigene `package.json`, nicht Teil des Go-Builds, CI testet weiter nur `workflow` | Sonst bliebe die Oberfläche ungetestet; AGENTS.md verlangt Ausführen statt Lesen. |
| **D14** | **Flowit 0.7.0 als Minor** | Neue Optionen und ein geregeltes Nur-Lese-Verhalten der Felder sind sichtbare Verhaltensänderungen. |

## 3. Die Blueprint-Sicht

Form: `{"meta": {…, "diagram_version": 1, "blueprint_version": 1, "warnings": []}, "blueprint": {"version": 1, "nodes": […], "edges": […]}}`.
`blueprint` ist gültiges FlowJSON (Test gegen die Schema-Kopie). `diagram_version` bleibt die Version der Ids und
Handles der Exec-Hälfte, `blueprint_version` die der Pins, Datenknoten-Ids und Feldbindungen. Wer Pin-Ids speichert,
liest nur gleiche `blueprint_version`.

**Pins je Ablaufknoten.**

- Ein **Agent** hat je Schlüssel seines Eingabe-Objekts einen Eingang und je Feld seines Ausgabe-Schemas einen
  Ausgang, in Schema-Reihenfolge. Ohne Schema gibt es nur einen Ausgang für den ganzen Wert, dazu je im Code gelesenem
  Feld einen Pin mit Warnung „nicht im Schema“.
- Eine **Freigabe** hat die Ausgänge „Freigegeben“ und „Abgelehnt“ und Eingänge für Rolle, Daten und Frist.
- Ein **`if`** hat den Eingang „Bedingung“ und die Ausgänge „Wahr“ und „Falsch“, ein `switch` den Eingang „Wert“ und
  einen Ausgang je Fall.
- Eine **Fork** hat einen Ausgang mit so vielen erlaubten Verbindungen, wie sie Zweige hat; eine **Join** liefert die
  Ergebnisse.
- Ein **Warten** auf ein Signal hat den Eingang „Frist“ und liefert die Nutzlast (null bei Fristablauf), ein Schlafen
  hat den Eingang „Dauer“.
- Der Knoten **Eingabe** (`#input`) steht ohne Exec außerhalb jedes Rahmens und hat einen Ausgang je im Code gelesenem
  `input.<feld>`.

**Datenfluss: was ein Draht ist.**

1. Ein Name ist Erzeuger, wenn er im ganzen Skript genau einmal gebunden ist, per `const`, und sein Initialisierer ein
   Anker-Aufruf ist (Agent, Freigabe, Signal, `all`, `race`, Pack- oder Effekt-Aufruf). Auch das Zerlegen
   (`const {kunde, betrag} = agent(…)`) zählt: Die Drähte zeigen auf die einzelnen Felder.
2. Ein Verweis `x.f` zeigt auf den Ausgang `f`; tiefere Pfade (`x.f.g`) zeigen auf `f` mit Hinweis `.g`, damit die
   Pins nicht explodieren.
3. Verbraucher sind die Bedingung jedes `when(…)` (auch gefaltete Freigaben), die Argumente jedes Anker-Aufrufs, das
   Argument jedes `return` und die Optionen (`ttl`, `timeout`).
4. Reine Knoten nach D5, Tiefe höchstens 4. Ein Literal an einem Eingang ist kein Knoten, sondern der Inline-Wert des
   Pins. Eine Top-Level-Konstante mit Literal wird ein Knoten (`#const:LIMIT`).
5. Veränderliche Namen (`let`, mehrfach gebunden, Spread, berechnete Schlüssel) sind **kein** Draht, sondern ein Knoten
   „Variable“ bzw. „Ausdruck“ mit Quelltext und dem Hinweis, wo er gesetzt wird.
6. Was der AST nicht beweist, wird als Warnung in `meta.warnings` genannt (deutsch, mit Zeile). Warnungen blockieren
   nichts.

**Inline-Felder.** Die Engine leitet sie aus `data.edits` ab (D6):

| Änderung am Ablaufknoten | Feld in der Sicht |
| --- | --- |
| `set_threshold` mit Literal im Vergleich | unverbundener Eingang des Vergleichs mit Zahlenfeld, Ausgangswert und Bindung an den Zweig |
| `set_threshold` an einer Konstante | Feld am Konstanten-Knoten; bei mehrfacher Verwendung gesperrt mit den Zeilen (`shared_constant`) |
| `set_deadline` an `ttl`, `timeout`, `duration` | Textfeld am Frist-Pin des Knotens („2d“) |
| `set_deadline` als Standard (`input.mahnfrist ?? ms("30d")`) | Standard-Knoten, dessen rechter Eingang das Feld „30d“ trägt |
| gesperrte Änderung | dasselbe Feld, nur lesend, mit dem deutschen Grund als Hinweis; wo es keinen Pin gibt (`no_deadline`), auch kein Feld |
| `add_approval` | kein Feld, sondern eine Aktion am Ablaufknoten (oder gesperrt mit Grund) |

Am Leitbeispiel Rechnungsfreigabe sind das genau vier editierbare Felder: das Limit (10 000), die Frist der Freigabe
durch `finance` (2d), die Frist der Fork (10m) und die Standard-Mahnfrist (30d).

**Was nicht Teil ist.** Kein Rückweg von der Sicht in den Code (eingereicht werden nur die typisierten Änderungen aus
ADR-0037); keine Semantik für Arithmetik, Template-Strings, Methodenaufrufe, Schleifenvariablen, Closures (sie bleiben
„Ausdruck“); keine Datendrähte durch Hilfsfunktionen oder die Workflow-Bibliothek; keine Parameternamen für
Pack-Argumente; MCP bekommt die Sicht nicht (der Assistent liest FlowJSON).

**Engine, HTTP, CLI.** `Engine.Blueprint` und `Engine.CaseBlueprint` im selben Diagramm-Cache, `format=blueprint` an
den beiden Diagramm-Routen (ein ungültiges Format bleibt 400), `workflow diagram --format blueprint`, README. Die
Diagramm-Ausgabe und ihr Golden ändern sich nicht.

## 4. Die Oberfläche

`workflow serve --ui` (oder `WORKFLOW_UI=1`, nur Rollen `all` und `server`) liefert unter `/ui/` einen kleinen Editor.
Ohne die Option gibt es `/ui/` nicht, wie `--mcp`: Ein Betreiber schaltet eine Web-Oberfläche bewusst frei.

- **Ort:** Paket `workflow/ui`, eingebettet per `go:embed`, reines ES2022 ohne Build-Schritt, nur Standardbibliothek.
  Flowit liegt als vendortes `dist` bei, mit `LICENSE`, `SOURCE` (Tag und Commit) und Prüfsummen aus Flowits
  `integrity.json`. Kein Abruf beim Build.
- **Sicherheit:** strikte Content-Security-Policy ohne `'unsafe-inline'`, `nosniff`, kein Referrer, nur `GET` und
  `HEAD`. Im UI-Code kein `innerHTML`, `eval` oder `new Function`; ein Test prüft das. `/ui/` ist ohne Token
  erreichbar (statisch, keine Daten), alles unter `/v1` bleibt Bearer.
- **Anmeldung (D8):** Die Startseite fragt nach dem Token (Prinzipal-Token mit Rollen oder Mandanten-Token). Es liegt
  in `sessionStorage` und geht als `Authorization`-Header mit jedem `fetch`. `GET /v1/me` liefert Name und Rollen; die
  Leiste blendet Knöpfe nach Rolle aus, die Engine entscheidet trotzdem (403 wird zur Meldung). Beim Mandanten-Token
  weist die Oberfläche darauf hin, dass wer so ändert, nicht veröffentlicht (ADR-0037). „Abmelden“ leert den Speicher,
  401 führt zur Anmeldung zurück.
- **Neue Lesewege:** `GET /v1/me` und `GET /v1/workflows` (Liste für die Startseite).
- **Stimmige Version:** Eine Instanz zeigt immer das Diagramm ihrer Version (ADR-0029). Die Oberfläche prüft den
  `code_hash` aus dem Live-Stand gegen den der Sicht und zeigt bei Abweichung eine Meldung statt eines Status.

## 5. Was Flowit braucht (Etappe 6)

Flowit ist öffentlich (MIT, `github.com/mind-vm/flowit`); die frühere Aussage „privat“ in ADR-0029 und im
Fachkonzept Phase 2 (20.5) gilt nicht mehr. Die Engine bleibt trotzdem ohne Go-Abhängigkeit (D9). Flowit bekommt nur
generische Funktionen und eine Demo mit eingefrorenem Blueprint-JSON, aber nichts von der Engine-API, von Tokens,
Fällen oder dem Übersetzen von Änderungen.

| FL | Entscheidung |
| --- | --- |
| FL-92 | Inline-Felder bekommen `readonly`, `hint` und `initial`: gesperrte Felder sind deaktiviert mit Hinweis, ein vom Ausgangswert abweichendes Feld gilt als geändert (Markierung, Zähler am Knoten). Rein darstellend, kein neues Ereignis. |
| FL-93 | Pins bekommen `description` (Tooltip und `aria-description`), getrennt von `label`. |
| FL-94 | `readonly` sperrt die Struktur, Inline-Felder nur auf Wunsch: im Nur-Lese-Modus sind Felder deaktiviert, außer `blueprint({ valuesInReadonly: true })`; dann bleiben genau die Felder ohne `readonly` bedienbar. `flow.layout()` aus Code ist im Nur-Lese-Modus mit `layout({ allowReadonly: true })` erlaubt. Das heutige Verhalten ist ungeregelt und wird zuerst gemessen. |
| FL-95 | `parentId` an einem Rahmen ist ausdrückliche Zugehörigkeit; neue Layout-Option `frameFlow: 'TB'`: Rahmen, die über Exec-Kanten aufeinander folgen, stehen untereinander, ihr Inhalt läuft in Leserichtung. Die Geometrie bleibt der Fallback. |
| FL-96 | Kompakte reine Knoten (`data.compact`): ohne Kopfzeile, Titel mittig, wie die „reinen“ Knoten der Unreal Engine. |

PRs in Flowit (Konvention aus Flowits `docs/plan.md`: je PR eine Demo und ein E2E-Test, Light und Dark, Doku und
`llms-full.txt` im selben PR, keine neue Laufzeit-Abhängigkeit):

| PR | Inhalt |
| --- | --- |
| P55 | Plan Etappe 6 (`docs/plan-etappe6.md`) |
| P56 | FL-92 und FL-93; Demo mit eingefrorener Blueprint-JSON der Rechnungsfreigabe |
| P57 | FL-94 |
| P58 | FL-95 |
| P59 | FL-96 |
| P60 | Doku, CHANGELOG, Release **0.7.0** |

Nicht in Flowit: ein Umbau des Runner-Plugins. Der Live-Strom der Engine braucht den Bearer-Header, das Plugin nutzt
`EventSource`; die Oberfläche legt die Statusmeldungen selbst auf. Ein Runner-Transport mit eigener `connect`-Funktion
wäre generisch und wird erst gebaut, wenn ein zweiter Host ihn braucht.

## 6. Der Ablauf in der Oberfläche

**Ansehen.** Ein Workflow öffnet sich als Blueprint: Abschnitte als Rahmen untereinander, darin Exec-Drähte in
Leserichtung und die farbigen Datendrähte. Eine Seitenleiste zeigt Version, Warnungen und eine Legende (weiß =
Ablauf, farbig = Werte). Ein Klick auf Knoten oder Pin zeigt die Stelle im Quelltext, nur lesend und aufklappbar
„für Fachleute“ (Fachkonzept Phase 2, 20.1).

**Ändern.** Nur Felder mit Bindung und ohne `readonly` sind bedienbar. Jede Abweichung vom Ausgangswert erscheint in
einer Liste „ausstehende Änderungen“ in Kundenworten („LIMIT: 10 000 → 15 000“). Am Ablaufknoten kann, wo die Engine
es anbietet, eine Freigabe eingefügt werden (Rolle, Frist, Daten, Verhalten bei Ablehnung). „Einreichen“ schickt die
Liste mit der Basisversion und einem Idempotenz-Schlüssel. Lehnt die Engine eine Änderung ab, bekommt das Feld die
Meldung; bei veralteter Basis wird neu geladen und neu eingegeben (ein Wert gegen eine andere Basis ist eine andere
Änderung).

**Fall.** Danach zeigt die Oberfläche den Entwurf des Falls. Geändert markiert wird, was die Engine meldet, nicht ein
Vergleich in der Oberfläche. Von dort läuft der Weg aus 2.9 unverkürzt: weitere Änderungen am Entwurf,
übernommene Szenarien vor der Bestätigung zurückziehen, Kriterien bestätigen (`publisher`), vorschlagen, auf die
Prüfung warten, die Vorlage lesen (Änderungen in Kundenworten, Regressionen, Blocker, Abdeckung), veröffentlichen oder
ablehnen. Die Oberfläche blendet aus, was die Engine verweigern wird, und nennt den Grund (wer geändert oder eröffnet
hat, bestätigt oder veröffentlicht nicht); die Engine bleibt die Instanz, die entscheidet.

**Live-Stand.** Für eine Instanz lädt die Oberfläche die Sicht ihrer Version, legt den Stand (`flowit-state`) darüber
und folgt dem Strom; bei Abbruch verbindet sie sich mit der letzten Ereignis-Id neu. Datenknoten bekommen keinen
Status.

## 7. Nicht Teil von Phase 3

Struktur im Diagramm bearbeiten (Drähte ziehen, Knoten anlegen, Operatoren ändern), neue Änderungsarten, gespeicherte
Positionen, Versionen nebeneinander, Pack-Parameternamen, SSO/OIDC, eine Rolle `editor`, Mehrsprachigkeit (Texte
bleiben deutsch wie in den Diagramm-Beschriftungen), Bearbeiten im Assistenten, MCP-Werkzeuge für die Sicht und jede
Änderung am Core.

## 8. Roadmap

Fortsetzung von Abschnitt 22 im [Fachkonzept Phase 2](fachkonzept-phase-2.md). Jeder PR hat ein Thema; die
Zahlen entsprechen dem PR-Schnitt in thinking-core.

| Phase | Inhalt | Voraussetzung |
| --- | --- | --- |
| **3.0 Fachkonzept und ADRs** (PR0; **erledigt**, #177) | Dieses Dokument, [ADR-0038](../adr/0038-the-blueprint-is-a-second-projection-of-the-ast-exec-is-the-diagram-data-wires-are-only-what-the-ast-proves.md), [ADR-0039](../adr/0039-the-engine-serves-its-own-editor-same-origin-token-in-session-storage.md), Berichtigung in ADR-0029 | 2.9 |
| **3.1 Datenfluss-Analyse** (PR1; **erledigt**, #178) | `workflow/diagram/dataflow.go`: Erzeuger, Verbraucher, Ausdrucksbaum nach den Regeln aus Abschnitt 3, mit Gegenproben (`let`, doppelte Bindung, Hilfsfunktion) | 3.0 |
| **3.2 Blueprint-Sicht** (PR2; **erledigt**, #179) | `blueprint.go`, Pins, Inline-Felder aus `data.edits`, Invariante „Exec-Teil = FlowJSON“ über Korpus und Fuzz, Schema-Test, Golden nur zusätzlich; Diagramm-Golden unverändert | 3.1 |
| **3.3 Engine, HTTP, CLI** (PR3; **erledigt**, #182; `workflow/v0.13.0`) | `Engine.Blueprint`, `CaseBlueprint`, `?format=blueprint`, `workflow diagram --format blueprint`, README | 3.2 |
| **3.4 Lesewege** (PR4; **erledigt**, #180; `workflow/v0.13.0`) | `GET /v1/me`, `GET /v1/workflows` | 3.0 |
| **3.5 Oberfläche: Auslieferung und Ansicht** (PR5; **erledigt** mit 3.6, #184; `workflow/v0.14.0`) | `workflow/ui`, `serve --ui`, vendortes Flowit (`main` nach P57 statt 0.7.0), CSP, Anmeldung, Ansicht und Live-Stand, Playwright lokal | 3.3, 3.4, **Flowit 0.7.0** |
| **3.6 Oberfläche: Bearbeiten und Fall** (PR6; **erledigt** mit 3.5, #184; `workflow/v0.14.0`) | Felder zu Änderungen, Einreichen, Fall-Leiste bis zur Veröffentlichung, Browser-Test mit drei Personen gegen echte Datenbank | 3.5 |
| **3.7 Bericht und Release** (PR7; **erledigt**, [Bericht](bericht-phase-3.md)) | `bericht-phase-3.md`, Abweichungen, ADR-0038 und 0039 auf `Working`, `workflow/v0.14.0` (neue Formate und Routen, `/ui` nur mit `--ui`; keine Migration, kein Core-Release) | 3.6 |
| **Flowit Etappe 6** (P55 bis P60; **erledigt**, Flowit #81, #82, #83, #86, #87, #89, Release `v0.7.0`; vendort mit den Rahmen in der Sicht) | Abschnitt 5; Ergebnis Flowit **0.7.0** | – |

Abhängigkeiten: 3.1 bis 3.3 und 3.4 sind unabhängig von Flowit und laufen parallel zu P55 bis P59. Erst 3.5 braucht
das veröffentlichte Flowit 0.7.0. Vor jedem `workflow/`-Tag wird `workflow/` mit `GOWORK=off` gebaut.

## 9. Was beim Bau zuerst ausgeführt wird

Nicht lesen, sondern ausführen (AGENTS.md, „Verify by running it“):

1. Eine Fork mit mehreren Zweigen in Flowit laden: Verwirft `fromJSON` Kanten über `maxConnections`?
2. Das heutige Verhalten von Feldern im Nur-Lese-Modus von Flowit messen (P57 beginnt mit einem fehlschlagenden Test).
3. Eine gefaltete Freigabe (`when("nicht freigegeben", !ok)`) darf keinen Datenknoten „Nicht“ an der Freigabe
   erzeugen: Die Bedingung *ist* der Ausgang.
4. Die Spalten von `data.src` in Bytes, mit Umlauten vor der Stelle.
5. Den Strom per `fetch` hinter einem puffernden Proxy prüfen.

## 10. Offene Fragen

1. **Offene Frage 2 aus Phase 2 bleibt offen:** Darf `agent()` ein Ausgabe-Schema erzwingen, das den Prompt des
   Unter-Agents ändert? Phase 3 braucht die Antwort nicht. Eine gewollte Nebenwirkung: Agents ohne Schema zeigen nur
   einen Ausgang mit Warnungen, was Autoren zu einem Schema drängt, ohne dass die Engine es verlangt.
2. **Parameternamen für Pack-Argumente** („Argument 1…“). Auslöser: der erste Kunde, der eine Vorlage nicht lesen
   kann; dann kommen die Namen aus den Funktions-Spezifikationen der Packs.
3. **Gespeicherte Positionen.** Auslöser: eine Ansicht, die Versionen nebeneinander legt.
4. **SSO/OIDC** für die Oberfläche; eine eigene Seam, wenn ein Betreiber es braucht.

Entschieden am 15.12.2026 (Product Owner): zwei ADRs statt einem (D1 und D7 sind unabhängig voneinander änderbar),
`/ui` standardmäßig aus, Playwright lokal erlaubt, Flowit 0.7.0 als Minor.

## Abweichungen und Entscheidungen (Stand Phase 3.4)

Der Zwischenstand mit allen Befunden steht im
[Bericht](bericht-phase-3-zwischenstand.md), der Abschluss im
[Bericht Phase 3](bericht-phase-3.md).

- **ADR-Status „Exploring“ statt „Proposed“:** den Status „Proposed“ kennt der
  ADR-Test nicht. ADR-0038 und ADR-0039 gehen mit 3.7 auf „Working“.
- **Ein Wert, den das Skript ändern kann, hat keinen Draht** (3.1). Über
  „einmal mit `const` gebunden“ hinaus nimmt jede Schreibstelle den Draht weg:
  Zuweisung an ein Feld, `++`/`--`, `delete`, `Object.assign` und Verwandte,
  eine nicht erlaubte Methode, Übergabe an eine Funktion des Skripts, und all
  das auch über Aliase (`const t = k.items`, `{x: k}`, Rückgabewerte von
  Funktionen, Funktionen in Objekten). Lesende Aliase behalten den Draht.
- **Daten einer Freigabe haben den Namensraum `a:data.<feld>`** (3.1), damit
  ein Feld `role` oder `ttl` nicht auf den Options-Pins landet. Unbenannte
  Eigenschaften heißen `a:#0`, `a:#1`; `.` und `#` in Schlüsseln werden kodiert.
- **Ids der Datenknoten** sind `#<Verbraucher>#<Pin ohne a:>` (3.2), weil ohne
  das zweite `#` das Argument eines ersten `notify` die Id eines zweiten hätte.
- **Fristen über eine Konstante** (`const FRIST = ms("2d")`) werden ein Knoten
  `#const:FRIST` mit eigenem Feld (3.2). Ein Feld sitzt nie auf einem
  verbundenen Pin; der Grund einer Sperre steht dann im Tooltip.
- **Rahmen (`parentId`) fehlen noch** in der Sicht. Sie brauchen Flowit FL-95
  und kommen ohne neue `blueprint_version` dazu.
- **Die Blueprint-Sicht hat einen eigenen Cache** (3.3), und der
  Cache-Schlüssel kodiert die Pack-Liste als JSON: Packs `["x|blueprint"]`
  kollidierten vorher mit `["x"]`.
- **Die Fall-Route antwortet 400 auf ein anderes Format** als flowjson oder
  blueprint (3.3); vorher ignorierte sie den Parameter.
- **`GET /v1/me` und `GET /v1/workflows` brauchen keine Rolle** (3.4), wie die
  Diagramm-Route; ein Lese-Recht wäre eine eigene Entscheidung für beide.
- **Release-Nummer:** Die Fehlerkorrektur der Knoten-Enden (#181) musste
  schnell hinaus, und Releases werden auf `main` getaggt. Deshalb trägt der
  Zwischenstand `workflow/v0.13.0`; das Ende von Phase 3 wird `v0.14.0`.

## Abweichungen und Entscheidungen (Stand Phase 3.6)

- **3.5 und 3.6 in einem PR.** Ansicht und Bearbeiten teilen sich Anmeldung,
  Blueprint und Fall-Leiste; getrennt hätte 3.5 eine Oberfläche ohne ihren
  Zweck ausgeliefert.
- **Flowit ist ein Stand von `main`, kein Release.** Vendort ist `main` nach
  P57 (FL-92 bis FL-94, `SOURCE` nennt den Commit). Mit Flowit 0.7.0 (P60)
  wird die Kopie ersetzt; erst dann gibt es Rahmen (FL-95) und kompakte Knoten
  (FL-96).
- **Neuer Leseweg `GET /v1/authoring/cases/{id}/proposals`.** Der Fall führt
  zu seinen Vorlagen; die Engine hatte `Proposals`, aber keine Route. Rollen
  wie beim Lesen eines Falls, unbekannter Fall 404.
- **Edits landen immer in einem neuen Fall.** Ein offener Fall desselben
  Workflows wird verlinkt, aber nicht weitergeführt; weitere Änderungen am
  Entwurf gehen im Fall selbst.
- **Noch nicht gebaut:** Freigabe einfügen (`add_approval`) aus der
  Oberfläche, die Stelle im Quelltext beim Klick auf Knoten oder Pin,
  Wiederverbinden des Live-Stroms mit der letzten Ereignis-Id und die Meldung
  einer abgelehnten Änderung am Feld selbst (sie steht in der Liste
  ausstehender Änderungen).
- **Mit dem Mandanten-Token nur lesen.** Abschnitt 4 ließ ändern mit einem
  Hinweis zu. Die Oberfläche zeigt mit diesem Token keine schreibenden Knöpfe:
  Wer so ändert, ist niemand Bestimmtes, und die Regeln „wer schreibt,
  entscheidet nicht“ greifen für ihn nicht. Die API erlaubt es weiter.
- **Knöpfe nach den Regeln der Engine.** Bestätigen nur `publisher` ohne
  `author`, der den Fall weder eröffnet noch Szenarien zurückgezogen hat;
  Vorschlagen nur, wer keine Szenarien des Falls geschrieben hat (sonst steht
  der Grund darunter); Schließen nur `publisher` oder wer eröffnet hat;
  Zurückziehen nur übernommene Szenarien, solange die Kriterien offen sind.
  Dass jemand im Diagramm geändert hat, steht nicht im Fall; dann antwortet
  die Engine mit 403 und die Oberfläche zeigt die Meldung.
- **Ein Idempotenz-Schlüssel je Aktion**, bis sie gelingt: Ein zweiter Klick
  nach einer verlorenen Antwort wird dieselbe Aktion und kein zweiter Fall.
- **Lesbarer Ausschnitt statt Gesamtbild.** Der Blueprint der
  Rechnungsfreigabe ist breit; `fitView` allein machte ihn unlesbar. Der Editor
  zoomt auf mindestens 0,7 und richtet die Vorlage auf die geänderten Knoten
  aus. Mit Rahmen untereinander (FL-95) wird das Gesamtbild wieder sinnvoll
  (gebaut mit Flowit 0.7.0, siehe unten).
- **Demo und Browser-Tests:** `workflow/ui/demo/setup.sh` legt die Daten an,
  `workflow/ui/e2e` prüft mit drei Personen gegen die echte Datenbank: Schwelle
  15 000 blockiert mit drei Rückschritten, Mahnfrist 45d wird bereit und
  veröffentlicht, Felder nur für Autoren bedienbar, keine CSP-Verstöße.

## Abweichungen und Entscheidungen (Rahmen, nach Phase 3.7)

- **Rahmen kommen von der Engine.** Jeder Abschnitt ist im Blueprint ein
  Knoten `<abschnitt>/frame` vom Typ `comment` (vor allen anderen, in der
  Reihenfolge des Codes); seine Knoten zeigen per `parentId` darauf, der
  Abschnittsknoten selbst auch. Die Flowit-Demo `frames.html` leitet das noch
  aus Id-Präfixen ab; der Editor tut das nicht.
- **Datenknoten** liegen im Rahmen des einen Abschnitts, in dem alles liegt,
  was sie speisen. Ein Wert, den zwei Abschnitte lesen, und die **Eingabe**
  stehen außerhalb jedes Rahmens (Abschnitt 3); Knoten vor dem ersten
  `stage()` ebenso.
- **Keine neue `blueprint_version`.** Pin-Ids, Datenknoten-Ids und
  `data.bind` bleiben, jeder Blueprint-Knoten serialisiert wie vorher; dazu
  kommen nur die Rahmen und `parentId` (ADR-0038, Revision 2026-12-20).
- **Flowit 0.7.0 ist vendort** (Tag `v0.7.0`, 6642ba7), dazu die
  Schema-Kopie desselben Tags. Der Editor ordnet mit `frameFlow: 'TB'` an:
  Rahmen untereinander, darin der Ablauf von links nach rechts.
- **Lesbarer Ausschnitt oben links.** Ohne geänderte Knoten setzt die
  Ansicht mit Zoom 0,7 oben links an, beim ersten Rahmen; vorher stand sie
  vertikal in der Mitte des breiten Ablaufs.
