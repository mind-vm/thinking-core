# Bericht: Phase 2.3a der Workflow-Engine — das Diagramm

Stand: 13.12.2026 · Grundlage: [Fachkonzept Phase 2](fachkonzept-phase-2.md)
(Abschnitt 20), [ADR-0029](../adr/0029-the-diagram-is-derived-from-the-ast-calls-are-located-by-call-site.md),
[Bericht Phase 2.3](bericht-phase-2-3.md)

## Ergebnis in einem Absatz

Jeder Workflow hat jetzt ein Diagramm, und es wird aus seinem Code erzeugt,
nie gezeichnet. Die Engine liefert es als FlowJSON für Flowit und als
Mermaid. Auf dieses Diagramm legt sie drei Dinge:
- den Stand einer laufenden Instanz, als Momentaufnahme oder als Live-Strom im
  Format des Flowit-Runners;
- die Abdeckung durch Simulationen: welcher Schritt in wie vielen Szenarien
  lief, und welcher in keinem.

Damit sind die drei Verwendungen aus Abschnitt 20.3 technisch möglich:
Freigabe durch den Kunden, Betrieb und Änderungen. Der Vergleich zweier
Versionen kommt später. Flowit selbst ist nicht angebunden; die Engine
spricht aber schon sein Format, ohne Zwischenschicht und ohne Abhängigkeit
von seinem Repository.

## Releases

| Version | Inhalt |
| --- | --- |
| Core `v0.14.0` | Jeder gegatete Aufruf kennt seine Aufrufstelle (`Call.Sites`: Zeile und Spalte in jedem Skript-Frame). Additiv, kein Prompt geändert, kein Bench nötig. |
| `workflow/v0.5.0` | Diagramm, Stand einer Instanz, Live-Strom, Abdeckung; Migrationen 0016 (`call_accounts`) und 0017 (`events.run_id`). |

## Was jetzt geht

| Endpunkt / Befehl | Was er liefert |
| --- | --- |
| `GET /v1/workflows/{id}/diagram`, `workflow diagram` | das Diagramm einer Version als FlowJSON-Hülle `{meta, diagram}` oder Mermaid |
| `GET /v1/workflows/instances/{id}/flowit-state` | Stand einer Instanz in der Form von Flowits `setStatuses` |
| `GET /v1/workflows/instances/{id}/flowit` | derselbe Stand als Live-Strom (`run.start`, `node.status`, `edge.status`, `run.end`/`run.error`) |
| `GET /v1/simulations/{id}/coverage`, `workflow simulate --coverage` | Abdeckung: erreicht mit `3×` und den Szenarien, nie erreicht grau |

Das Diagramm der Rechnungsfreigabe steht im
[README des Beispiels](../../workflow/examples/rechnungsfreigabe/README.md).

## Wie es funktioniert

- **Erzeugt aus dem AST.** Der Generator liest denselben Syntaxbaum, den
  `CheckWorkflow` prüft, und verweigert jedes Skript, das die Prüfung
  verweigert. Knoten haben feste Typen (Abschnitt, Agent, Freigabe,
  Verzweigung, parallel/zusammen, Warten, Effekt, Verarbeitung, Ende) und
  stabile IDs aus der Struktur, zum Beispiel `prüfung/approval:finance`.
- **Aufrufe über ihre Aufrufstelle zuordnen.** Ein laufender Aufruf wird nicht
  über seine Nummer, sondern über seine Position im Skript einem Knoten
  zugeordnet. Die Nummer hängt von Schleifen und genommenen Zweigen ab, die
  Position nicht. Dafür kennt der Core jetzt die Aufrufstellen, und die
  Workflow-Bibliothek läuft unter eigenem Namen, damit ihre Frames
  herausfallen.
- **`when()` bleibt ohne Gate.** Ein neuer gegateter Aufruf hätte die Nummern
  aller späteren Aufrufe laufender Instanzen verschoben. Welcher Zweig lief,
  wird deshalb erschlossen:
  - im Betrieb aus den Aufrufen davor und danach;
  - in Simulationen beobachtet: `when()` schreibt Beschriftung, Ergebnis und
    Position in ein Protokoll, das im Bericht landet.
- **Genau einmal im Feed.** Jeder Aufruf einer Workflow-Instanz steht genau
  einmal im Ereignis-Feed (Tabelle `call_accounts` mit Primärschlüssel), auch
  wenn ein Durchlauf abbricht und wiederholt wird. Jedes Ereignis trägt die
  ID seines Runs, so liest die Ansicht nur den aktuellen Run, über einen
  Index.

## Gemergte PRs

| PR | Inhalt |
| --- | --- |
| #100 | ADR-0029 und Entscheidungen in §20.5 |
| #101 | Core: Aufrufstellen (`Call.Sites`) |
| #102 | Generator: AST → FlowJSON, Mermaid, `Locate` |
| #103 | Positionen im Simulationsbericht, Bibliothek unter eigenem Namen |
| #104 | Diagramm über API und CLI |
| #105 | Aufrufe im Ereignis-Feed, genau einmal |
| #106 | Stand einer Instanz (`flowit-state`) |
| #107 | Live-Strom für Flowit |
| #108 | Abdeckung aus Simulationen, beobachtete Zweige |

## Was die Reviews gefunden haben

Jeder Bau-PR ging durch ein Opus-Review, das Code ausführt statt ihn nur zu
lesen. Jedes fand echte Fehler; alle wurden vor dem Merge behoben. Die
wichtigsten:
- **#101:** Bei Workflows zeigte die Position in die Bibliothek statt ins
  Skript. Außerdem wurde der ganze JavaScript-Stack bei jedem Aufruf kopiert
  (17 KB pro Aufruf bei tiefer Rekursion), und Zeilen wurden anders gezählt als
  in goja.
- **#102:** Gegen den echten Mermaid-Parser und mit Fuzzing geprüft:
  - Beschriftungen mit Klammern brachen die Ausgabe, und über einen
    Zeilenumbruch ließen sich Kanten einschleusen, die das Skript nicht hat.
  - Zwei Knoten konnten dieselbe ID bekommen.
  - Ein `finally` fehlte im Bild.
  - Von try nach catch gab es keinen Weg; seitdem gibt es dafür
    `error`-Kanten.
- **#104:** Die Engine baute jede Capability probeweise, um ihre Funktionen zu
  kennen. Ein Fehlschlag wurde für immer gecacht, eine hängende MCP-Verbindung
  konnte die Anfrage blockieren. Heute erkennt der Generator Pack-Aufrufe im
  Code selbst: Jede freie globale Funktion, die nicht zur Sprache oder Sandbox
  gehört, muss von einem Pack kommen.
- **#103:** Der neue Name der Bibliothek tauchte in gespeicherten
  Fehlermeldungen auf.
- **#105:** Brach ein fortgesetzter Durchlauf ab, fehlten seine Aufrufe für
  immer im Feed, und eine erteilte Freigabe stand ewig als „wartet“ da.
  Außerdem durchsuchte die Abfrage gegen doppelte Einträge bei jedem Aufruf
  alle Ereignisse der Instanz.
- **#106:**
  - Kind-Agents und Effekte aus dem ersten Durchlauf fehlten; laufende Kinder
    standen als „erledigt“ da.
  - Ein freigegebener, dann gescheiterter Aufruf erschien grün.
  - Der Verlierer eines `race()` erschien rot.
- **#107:** `run.end` kam, bevor die letzte Mail zugestellt war. Flowit zeigt
  sie dann als übersprungen.
- **#108:** Zweige ohne Aufruf wurden geraten. Dadurch erschienen genommene
  Enden als ungetestet und nie genommene Kanten als abgedeckt. Seitdem werden
  Zweige in Simulationen beobachtet.

## Abweichungen vom Plan

- **Pack-Aufrufe** erkennt der Generator am Code, nicht an den Capabilities
  (#104).
- **Neue Tabellen:** `call_accounts` und `events.run_id` waren nicht geplant;
  das Review von #105 und #106 hat sie nötig gemacht.
- **Zweig-Protokoll:** Die interne Funktion `__wfBranch` läuft bewusst ohne
  Gate, als begründete Ausnahme zur Regel „jede Funktion über
  `Sandbox.Func`“. `CheckWorkflow` weist `__wf` im Skript ab, damit ein
  Skript sein Protokoll nicht fälschen kann.
- **Fehlerpfad:** try/catch bekommt `error`-Kanten von jedem Schritt im
  try-Teil zum catch.

## Arbeitsweise und was schiefging

Geplant hat ein Opus-Agent, gebaut haben Sonnet-Agents in eigenen Worktrees,
geprüft hat jeweils ein Opus-Agent. Gemergt wurde nur bei grüner CI.

- **Überschneidung:** Einmal war die CI rot, weil #104 ein Feld entfernt
  hatte, das ein Test in #105 noch nutzte. Der Branch wurde neu aufgesetzt und
  dann gemergt.
- **Mehr als geplant:** Die Pläne für #105 bis #108 mussten nach dem Review
  jeweils erweitert werden. Die Lücken lagen in den Annahmen über
  Wiederholungen und Reihenfolgen in der Engine, also genau dort, wo nur
  Ausführen sie zeigt.

## Zahlen

- Etwa 12 000 Zeilen, davon rund 5 000 Zeilen Tests, in 106 Dateien.
- Eine Aufrufstelle kostet etwa 0,1 µs und eine Allokation pro gegatetem
  Aufruf.
- Der Generator lief rund 5 Millionen Mal unter Fuzzing, ohne Absturz und ohne
  verletzte Invariante.
- Über die acht Szenarien der Rechnungsfreigabe ist jeder Knoten abgedeckt.

## Offene Punkte

- **Live-Stand rät Zweige ohne Aufruf.** Das Zweig-Protokoll der Simulation
  ließe sich im Betrieb wiederverwenden: beim Commit schreiben wie die
  Aufrufe.
- **Abdeckung über alle Szenarien** gibt es nur in der CLI. Die API liefert sie
  pro Simulation, also pro Szenario.
- **Last:** Jede offene Live-Verbindung berechnet den Stand bei jeder Änderung
  neu. Später ließe sich das pro Instanz im Hub teilen.
- **Browser:** `EventSource` schickt keine Header. Für den Live-Strom braucht
  es einen Proxy auf derselben Domain, der das Token ergänzt.
- **Später:** Vergleich zweier Versionen (§20.3.3), Bearbeiten im Diagramm
  (§20.6), gespeicherte Layout-Positionen.
- **Bench** für v0.10.x und Phase 2.2: weiter blockiert, bis ein neuer
  EdenAI-Schlüssel da ist.
