# Bericht: Phase 2.2b der Workflow-Engine — Wiederholung beendeter Instanzen

Stand: 14.12.2026 · Grundlage: [Fachkonzept Phase 2](fachkonzept-phase-2.md)
(Abschnitte 1, 7, 9, Frage Q3 und „Abweichungen und Entscheidungen (Stand
Phase 2.2b)“),
[ADR-0033](../adr/0033-a-replay-answers-a-new-version-from-an-ended-instances-record-and-reports-where-it-leaves-it.md),
[Bericht Phase 2.5](bericht-phase-2-5.md)

## Ergebnis in einem Absatz

Eine neue Version eines Workflows lässt sich jetzt gegen das spielen, was
Produktion wirklich getan hat: „Wo weicht die neue Version von der
Rechnung von gestern ab?“ Eine Wiederholung nimmt eine beendete Instanz, gibt
dem neuen Code ihre Eingabe, ihre Signale, Freigaben, Kinder und die Ergebnisse
ihrer Funktionsaufrufe zurück und sagt, an welchem Aufruf der neue Code die
Aufzeichnung verlässt. Dafür braucht es weder ein Modell noch ein echtes
System, und nichts wird geschrieben. Aus jeder Wiederholung lässt sich ein
Lauf als Szenario-Datei exportieren: die aufgezeichneten Antworten als
Antworten des Falls, das, was Produktion tat, als Erwartung. Das ist der
Regressionstest für die CI, ohne Datenbank.

## Releases

| Version | Inhalt |
| --- | --- |
| `workflow/v0.9.0` | Kommt zusammen mit Phase 2.6, nicht allein. Wiederholungen in Engine, API (`/v1/replays`) und CLI (`workflow replay`), Rolle `replay`, `Options.ReplayRetention`, Export eines Falls als Szenario, Korrektur der realen Seite des Schattenvergleichs. Migration 0025. |

Es gibt keine Core-Änderung und keinen Core-Release. Kein Prompt hat sich
geändert; die Goldens sind byte-gleich. Der Release ist Sache des Team Leads.

## Was jetzt geht

- **Wiederholung starten:** `POST /v1/replays` oder `workflow replay` mit einem
  Szenario, das `replay: {}` enthält, oder mit `--workflow ID[@VERSION]`.
  Quellen sind beendete Top-Level-Instanzen derselben Definition: bis zu 50 als
  Liste oder das Zeitfenster (`--since 24h --limit 10`). `--definition` spielt
  einen Entwurf ab.
- **Abweichungsbericht:** Pro Instanz steht im Bericht, wie weit der neue Code
  der Aufzeichnung folgte (`recorded`, `answered`) und wo er sie verließ
  (`divergence`: Stelle, was war, was jetzt ist, Zeile und Spalte im neuen
  Code), dazu der Vergleich mit der echten Instanz wie beim Schattenlauf. Die
  CLI schreibt eine Zeile je Lauf und beendet sich mit 1, wenn ein Lauf die
  Aufzeichnung verließ.
- **Export eines Falls:** `GET /v1/replays/{id}/runs/{run}/case` liefert den
  Lauf als `text/yaml`; `workflow replay … --export DIR` schreibt je Lauf
  `DIR/case-<instanz>.yaml` (Ordner 0700, Dateien 0600). Die Datei hat
  - `functions:` je Funktionsname als Folge in Aufrufreihenfolge (die Aufzeichnung
    kennt Argumente nur als Hash, deshalb keine `when:`-Treffer),
  - `signals:`, `answers.approvals`, `answers.ask` und `agents.<name>.sequence`,
  - als Erwartung, was Produktion tat: Status, Ausgabe, Effekte mit Argumenten,
    gefragte Freigaben; `allow_gaps` bleibt `false`.
- **Rollen und Datenschutz:** Die Rolle `replay` genügt; Admin und `shadow`
  dürfen auch. `simulator`, die Rolle des Assistenten aus 2.6, sieht keine
  Wiederholung und keinen Export, weder auf den Routen noch in der Engine. Der
  Bericht wird geschwärzt gespeichert und nach 14 Tagen gelöscht.

## Wie es funktioniert

- **Die Aufzeichnung ist `pack_calls`.** Jeder Aufruf eines Skripts steht dort
  nach (Skriptschritt, Aufrufnummer) mit dem Hash seiner Argumente. Eine
  Wiederholung beantwortet einen Aufruf des neuen Codes nur, wenn Stelle,
  Name und Argumente übereinstimmen. Dieselbe Definition von „gleicher Aufruf“
  (`CallRecord.Answers`) benutzen Ausgangskorb und Migration.
- **Nicht aufgezeichnet** sind sensible Lesezugriffe, abgelehnte Aufrufe und
  noch wartende. Die Wiederholung erfährt sie aus den Aufruf-Ereignissen und
  vergleicht sie trotzdem; ein sensibles Schreiben wird nur nach Name geprüft
  und im Bericht als `limited` genannt.
- **Uhr und Zufall** kommen aus dem Programmschritt der Instanz (`clock_ms`,
  `seed`). Ältere Schritte ohne diese Felder bekommen dieselbe Ableitung wie
  beim echten Lauf.
- **`wf.*`, `sleep` und `ask` antwortet die Engine** selbst. Aus einer
  Aufzeichnung beantwortet würden sie Stufen, Kinder und Wartezeiten
  überspringen. Deshalb enthält auch die exportierte Datei sie nicht.
- **Eingaben werden im Job roh gelesen.** Verglichen werden Hashes; ein
  geschwärzter Wert würde jede davon abgeleitete Eingabe zur falschen
  Abweichung machen. Beim Start steht nur die geschwärzte reale Seite mit einem
  Fingerabdruck der Aufzeichnung in der Tabelle. Hat sich die Aufzeichnung
  geändert, endet der Lauf mit einem Fehler statt mit einer falschen Antwort.
- **Der Export liest live und schwärzt jeden Wert.** `Engine.ReplayCase` liest
  die Quelle wie der Job und schickt Ergebnisse, Eingabe, Signale, Antworten und
  Fehlertexte durch den Redactor, bevor `scenario.FromCase` (rein, ohne
  Datenbank) die Datei abbildet. Die Erwartungen stammen von der realen Seite,
  nie von dem, was der wiederholte Code tat; sonst bestünde ein geänderter
  Empfänger seinen eigenen Regressionstest.
- **Der Kopf der Datei** warnt, dass sie Produktionsdaten enthält und vor dem
  Commit geprüft werden muss, nennt sensible Aufrufe, für die die Aufzeichnung
  nichts hält (der Fall hat dort eine Lücke und schlägt geschlossen fehl, bis
  jemand antwortet), nennt abgebrochene Kinder und sagt, dass `Math.random`
  nicht reproduziert wird. Über 1 MiB wird der Export mit einem Hinweis
  abgelehnt.

## Gemergte PRs

| PR | Inhalt |
| --- | --- |
| #134 | ADR-0033, Fachkonzept |
| #135 | Szenario-Block `replay`, Antwortfolgen für Kinder |
| #136 | Korrektur der realen Seite des Schattenvergleichs; Leser der Aufzeichnung |
| #139 | Wiederholung im Speicher aus der Aufzeichnung einer Instanz |
| #141 | Wiederholungen in der Engine: Migration 0025, Rolle, Quellen, Job, Aufbewahrung |
| #143 | API `/v1/replays` und CLI `workflow replay` |
| #146 | Export eines Falls als Szenario, dieser Bericht |

## Was die Reviews gefunden haben

Jeder Bau-PR wurde von einem unabhängigen Opus-Agent geprüft. Gefunden und vor
dem Merge behoben wurden:

- **#136:** Der Rückgriff auf einen Startwert hashte die Schreibweise der ID, die
  der Aufrufer mitbrachte (Großbuchstaben), statt der gespeicherten Session-ID.
  Produktion hatte die kleingeschriebene gehasht; die Wiederholung zog eine
  andere Zufallsfolge.
- **#135:**
  - Abgebrochene Kinder von `all()` und `race()` verbrauchten ihre Stelle in der
    Antwortfolge nicht, das nächste Kind bekam deren Antwort.
  - Eine leere Folge wurde akzeptiert.
- **#139:**
  - Aufgezeichnete rohe Handler-Fehler kamen mit Vorsilbe zurück und galten
    fälschlich als Abweichung.
  - Sensible Aufrufe ohne Zeile wurden nie verglichen.
  - Eine beim Warten getötete Instanz passte nie zur Aufzeichnung.
- **#141:** Ein Elternteil, das beim Warten auf Kinder getötet wurde, ergab eine
  Abweichung und einen Sprung der virtuellen Uhr um 100 Jahre.
- **#143:** Die Exit-Codes: Ein Bedien- und ein Infrastrukturfehler waren nicht
  zu unterscheiden.

Der Export selbst hat drei Gegenproben, jede rot:

- Export ohne Redactor: ein Geheimnis im aufgezeichneten Ergebnis steht in der
  Datei.
- `wf.*` in `functions:`: Die Datei besteht Prüfung und Lauf nicht.
- Erwartungen aus der Wiederholung statt von der realen Seite: Der Test des
  geänderten Empfängers wird grün, also der Fehler unbemerkt.

Dazu kam ein Fehler aus 2.5, der beim Planen auffiel: Die reale Seite des
Schattenvergleichs filterte `forgotten_at IS NULL`. Ein beendetes Skript gilt
als vergessen, also war die reale Seite beendeter Instanzen leer; der Test hatte
Zeilen von Hand eingefügt und das verdeckt. Der Fehler steckt in `workflow/v0.8.0`
und ist mit #136 behoben.

## Abweichungen vom Plan

- **Kein Tag in diesem PR.** 2.2b und 2.6 erscheinen zusammen als
  `workflow/v0.9.0`, nach 2.6; der Plan sah den Tag am Ende von 2.2b vor.
- **Der Verlierer eines `race()` endet nie**, statt als Fehler geliefert zu
  werden. Der Plan hatte das nicht vorgesehen; ein Fehler hätte den ersten
  gelisteten Zweig gewinnen oder `race()` werfen lassen.
- **Ein aufgezeichneter Fehler kommt roh an.** Die Vorsilbe, die die Engine
  anhängt, erzeugte eine falsche Abweichung.
- **Eine beim Warten getötete Instanz bleibt dort wartend**, statt abzuweichen.
- **Eine abgebrochene Verzweigung hat in der Datei keine eigene Form.** Sie wird
  als Fehler geschrieben, und der Kopf nennt den Agent.

## Arbeitsweise und was schiefging

Geplant hat ein Opus-Agent, gebaut haben Sonnet-Agents in eigenen Worktrees,
geprüft hat jeweils ein Opus-Agent. Gemergt wurde nur bei grüner CI. Vor jedem
Workflow-PR lief der Bau ohne `go.work`. 2.2b und 2.6 liefen parallel in
getrennten Dateien; die Migrationsnummern 0025 und 0026 waren vorab verteilt.

- **Dauerhafte Prüfung vor Eigenlob:** Die Gegenprobe für die Schwärzung war beim
  ersten Versuch wirkungslos, weil die Engine Ergebnisse bereits geschwärzt
  speichert. Erst ein von Hand zurückgeschriebenes rohes Geheimnis (so wie ein
  Wert, den der Redactor erst später kennt) machte den Test rot. Ohne die
  Gegenprobe hätte er grün und leer bestanden.
- **Umgebung:** Ohne `WORKFLOW_TEST_DATABASE_URL` im selben Aufruf überspringen
  die Tests still; ein grüner Lauf nach 0,4 Sekunden war ein Warnzeichen.
- **Ein `git stash` ohne Kennung:** Ein Agent rief einmal den gemeinsamen
  Stash-Stapel ohne Kennung auf. Er stellte seinen Stand sofort per SHA wieder
  her; verloren ging nichts. Seitdem steht das Verbot in jedem Auftrag.
- **Kleine Korrekturen selbst:** Den Befund aus dem Review von #136 (Startwert
  aus der Schreibweise der ID) hat der Teamlead selbst behoben, mit Test und
  Gegenprobe, statt einen weiteren Agent zu starten.
- **Agents, die weiterliefen:** Zwei Bau-Agents meldeten sich nach getaner
  Arbeit erneut oder hielten Hintergrundprozesse offen. Sie wurden gestoppt,
  nachdem ihre Arbeit gepusht war.

## Zahlen

- Rund 4 250 neue Zeilen in sechs Merges vor diesem PR, etwa 50 Tests; dieser PR
  bringt rund 1 350 Zeilen (mit Doku) und 12 Tests dazu (Engine, Abbildung, API, CLI).
- Eine Migration (0025), kein Core-Release, ein Workflow-Release (mit 2.6).
- Drei Gegenproben für den Export.

## Offene Punkte

- **Die Einordnung abgebrochener Kinder** hängt am Wortlaut der Engine
  (`unfinishedText`). Ändert sich die Meldung, gelten Kinder als vom Betreiber
  getötet statt abgebrochen.
- **Das Skript sieht den Fehlertext mit Vorsilbe**, nicht den rohen Text, den
  der Handler warf. Ein Skript, das den Text prüft, verhält sich anders als in
  Produktion.
- **Die Reihenfolge der Kinder** richtet sich bei einer Wiederholung nach der
  Listenreihenfolge des Wartens, nicht nach der Startreihenfolge.
- **Agents sind nicht wiederholbar.** Ihre Aufrufe folgen dem, was das Modell
  schrieb. Das braucht die Modell-Probe (2.2a) und einen API-Schlüssel
  (`~/.config/thinking-core/bench.env`).
- **Ein eingefügter Aufruf verschiebt alle späteren Stellen.** Der Bericht nennt
  die erste Abweichung; ein Aufrufort-Schlüssel in der Aufzeichnung wäre eine
  Core-Änderung, die erst bei echtem Bedarf kommt.
- **Exportierte Fälle sind Kopien außerhalb der Aufbewahrung.** Kopf, Dateimodus,
  Rolle und ein Mensch, der committet, mindern das. Erkennt der Redactor etwas
  nicht, wäre die Abhilfe eine Feld-Zulassungsliste für Fälle, nicht eine
  längere Aufbewahrung.
- **Ob der Assistent aus 2.6** ein Ergebnis ohne Daten (abgewichen oder nicht,
  Stelle, Funktionsnamen) sehen darf, ist eine Entscheidung von 2.6.
