# Fachkonzept: Workflows in Python

Stand: 25.12.2026 · Status: Vorschlag, nichts davon ist gebaut · Grundlage:
[Fachkonzept Phase 2](fachkonzept-phase-2.md), [ADR-0027](../adr/0027-a-workflow-is-a-program-run-of-the-agent-loop.md),
[ADR-0029](../adr/0029-the-diagram-is-derived-from-the-ast-calls-are-located-by-call-site.md),
[ADR-0041](../adr/0041-a-run-may-write-its-scripts-in-another-language.md)

## 1. Ziel

Workflows werden in Python geschrieben, ausgeführt von [gpy](https://github.com/mind-vm/gpy). JavaScript bleibt nur für
den Übergang und bekommt ein Ende. **Zwei Sprachen auf Dauer sind nicht das Ziel.**

**Warum Python:**

- **Leser.** Workflows gehören Fachleuten. Notebooks, in denen sie Abläufe mit einem Assistenten bauen, sind Python. Ein
  Ablauf soll sich veröffentlichen lassen, ohne übersetzt zu werden.
- **Grenzen von goja.** Bis zum eigenen Fork hatte ein Skript keine Speichergrenze, und tief verschachtelte Werte konnten
  den ganzen Prozess beenden. Der Fork behebt das, muss aber gepflegt werden. Endlose Rekursion stoppt er bisher spät:
  gemessen 20 Sekunden bei einer Grenze von 32 MB.
- **Eigene Kontrolle.** gpy zählt Speicher und Schritte je Lauf, kann in getrennten Prozessen laufen und gehört uns.

**Kein Grund** ist das Modell: In unseren Messungen schrieb es beide Sprachen gleich gut (ADR-0041).

**Was dagegen spricht:** gpy ist jung und nicht unabhängig auf Sicherheit geprüft. Prüfung, Ablaufbild und Bearbeiten im
Bild gibt es fertig nur für JavaScript.

**Der Beweis:** Das Leitbeispiel Rechnungsfreigabe besteht in Python dieselben acht Szenarien wie in JavaScript, ohne
dass ein Szenario geändert wird.

## 2. Wo die Engine heute an JavaScript hängt

Zehn Dateien im Modul `workflow` importieren goja (ohne Tests), zusammen rund 5.200 von 48.900 Zeilen.

| Teil | Dateien | Gebunden? |
| --- | --- | --- |
| Phasen, Commit, Kinder, Freigaben, Signale, Effekte, Auslöser, Budgets | Go und Postgres | nein |
| Die Funktionen hinter dem Wortschatz (`wf.spawn`, `wf.wait`, `wf.signal`, `wf.approve` …) | `wfpack.go` | nein, sie sind Go |
| Der Wortschatz selbst (`agent`, `all`, `approve`, `when` …) und der Rahmen um das Skript | `workflowLibJS`, `wrapWorkflow` | ja, etwa 210 Zeilen JavaScript |
| Prüfung vor dem Veröffentlichen | `scriptcheck` | ja |
| Ablaufbild, Blueprint, Bearbeiten im Bild | `diagram` | Ableitung ja, das Format (`Graph`, FlowJSON) nein |
| Stelle eines Aufrufs und eines `when()` | `sandbox/callsite.go`, `callsites.go`, `branchlog.go` | ja |
| Mutationen für Szenario-Tests | `mutant` | ja |
| Sandbox und Gate | `sandbox` im Core | ja |

Der letzte Punkt stört am wenigsten: Der Python-Adapter läuft schon heute **innerhalb** einer Ausführung der Sandbox
(ADR-0041). Jeder Aufruf aus Python geht durch dasselbe Gate, mit Policy, Freigabe, Replay und Events.

## 3. Entscheidungen

| Nr. | Entscheidung | Warum (und was verworfen ist) |
| --- | --- | --- |
| **S1** | **Python ist das Ziel, JavaScript läuft aus.** Bis dahin verhält sich JavaScript Byte für Byte wie vorher | Dauerhaft zwei Sprachen hieße, jede Funktion, Prüfung und jedes Bild zweimal zu pflegen. |
| **S2** | **Die Sprache steht an der Definition** (`language`, Standard `javascript`) und ist mit der Version fest | Wartende Instanzen laufen Wochen. Welche Sprache gilt, darf nie geraten werden. |
| **S3** | **Eine Sprache je Workflow** | Gemischte Skripte hätten zwei Fehlerbilder, zwei Prüfungen und kein gemeinsames Ablaufbild. Agenten und Effekte sind ohnehin sprachneutral. |
| **S4** | **Die Funktionen `wf.*` sind die gemeinsame Grenze.** Jede Sprache bringt nur ihren Wortschatz darüber mit | Policy, Taint, Commit und Szenarien erkennen Aufrufe an diesen Namen. Sie bleiben dadurch unverändert. |
| **S5** | **Das Ablaufbild bleibt ein Format, die Ableitung gehört der Sprache** | Live-Stand, Abdeckung, Vergleich und Oberfläche arbeiten auf `Graph` und FlowJSON, nicht auf Quelltext. |
| **S6** | **Bearbeiten im Bild, Blueprint und Mutationen fehlen für Python zuerst.** Die API sagt das mit Grund | Allein `edits`, `apply` und `dataflow` sind rund 2.900 Zeilen. Was davon Kunden wirklich brauchen, wird vor dem Ende von JavaScript entschieden. |
| **S7** | **Die Anwendung meldet Python an** (`Options.Languages`). Weder Core noch `workflow` hängen von gpy ab, solange JavaScript da ist | Der Adapter liegt im Repository von gpy. Am Ende kann Python zum Standard werden. |
| **S8** | **goja bleibt vorerst im Gate** | Python läuft innerhalb der Sandbox, Argumente und Ergebnisse gehen weiter durch goja-Werte. Ganz weg kommt goja erst, wenn auch die Skripte der Agenten umgestellt sind. Das ist eine eigene Entscheidung. |
| **S9** | **Die Trennstelle ist ein Übergang, keine Plugin-Schnittstelle** | Sie wird so klein wie möglich gebaut und mit JavaScript wieder entfernt. |

## 4. Die Trennstelle

```go
// Language is what the engine needs to know about the scripts of a workflow.
type Language interface {
	Name() string // "javascript", "python"; stored with the definition

	// Check refuses what may not be published: syntax, unknown agents, names of
	// the vocabulary used under another name. It returns the signals the script
	// waits for. A script it passes is one Diagram can draw.
	Check(code string, agents map[string]bool) (Facts, error)

	// Run executes the script on the sandbox and returns the output. Waiting
	// is a *sandbox.Suspension, returned as it is; the script then runs again
	// from the top.
	Run(ctx context.Context, sb *sandbox.Sandbox, p Program) (json.RawMessage, error)

	// Diagram derives the picture from the syntax tree.
	Diagram(code string, o diagram.Options) (*diagram.Graph, error)
}
```

Das ist eine Skizze, die endgültige Form entsteht in Schritt 1.

**Was Python beim Ausführen garantieren muss:**

1. **Gleicher Lauf, gleiche Aufrufe.** Uhr und Zufall kommen von der Engine, die Reihenfolge von Sets und Dicts ist
   fest. Sonst passt der Replay nicht.
2. **Nicht abfangbar.** Anhalten, Zeitablauf und Grenzen beenden das Skript, kein `catch`, `except` oder `finally` hält
   sie auf.
3. **Eine Ablehnung ist ein Wert.** `approve()` liefert falsch, ein Tippfehler in der Rolle bleibt ein Fehler.
4. **Jeder Aufruf hat eine Stelle** (Zeile, Spalte in Bytes, im Code des Autors), auch `when()`.
5. **Grenzen** für Speicher, Rechenzeit und Verschachtelung.

Diese Punkte werden Tests, die JavaScript und Python bestehen. JavaScript ist dabei der Maßstab.

## 5. So sieht ein Workflow in Python aus

```python
from workflow import agent, all_of, approve, correlate, signal, stage, when, WorkflowTimeout, AgentError
from host import create_invoice, notify

LIMIT = 10_000


def workflow(input):
    k = agent("klassifizieren", {"auftrag": input["auftrag"]})
    stage("prüfung")
    if when("über Limit", k["betrag"] > LIMIT):
        ok = approve("finance", {"kunde": k["kunde"], "betrag": k["betrag"]}, ttl="2d")
        if when("nicht freigegeben", not ok):
            return {"status": "abgelehnt"}

    stage("rechnung")
    rechnung = create_invoice(k)
    correlate(rechnung["id"])
    text = f"Guten Tag, anbei die Rechnung {rechnung['id']}."
    try:
        [brief] = all_of([lambda: agent("anschreiben", {"kunde": k["kunde"], "rechnung": rechnung["id"]})], timeout="10m")
        text = brief["text"]
    except (WorkflowTimeout, AgentError):
        pass  # Der Standardtext bleibt stehen.
    ...
```

- **Eine Funktion `workflow(input)`** statt eines Skripts mit `return` auf oberster Ebene, denn das gibt es in Python
  nicht. Konstanten und Hilfsfunktionen stehen daneben.
- **`all_of` statt `all`**, weil `all` in Python schon etwas anderes ist. `race` bleibt.
- **Funktionen der Anwendung** dürfen in Python anders heißen (`create_invoice` für `createInvoice`). Gate, Policy und
  Szenarien sehen immer den Namen aus der Sandbox, deshalb passen die Szenarien unverändert.
- **Dauern als Text** (`"2d"`), ohne `ms()`.
- Die Prüfung verbietet wie in JavaScript, den Wortschatz umzubenennen oder weiterzureichen. Nur so zeigt das Bild, was
  läuft.

### Was daran schon ausprobiert ist

Ein Wegwerf-Prototyp mit gpy v0.1.0 führt dieses Skript vollständig aus. Der Wortschatz ist ein Python-Modul mit rund
110 Zeilen über den Funktionen `wf.*`. Diese waren **nachgestellt**, nicht die der Engine.

- Sechs Fälle nach den Szenarien (unter dem Limit, genau 10.000, freigegeben, abgelehnt, Anschreiben scheitert, nicht
  bezahlt) enden richtig, mit drei bis fünf Läufen von vorn und jedem Aufruf genau einmal.
- `all_of` und `race` funktionieren mit derselben Technik wie in JavaScript, auch die Fehlermeldung für einen Zweig,
  der zwei Agenten startet. Nicht ausprobiert sind Zeitablauf und das Abbrechen gestarteter Kinder.
- `gpy/flow` leitet aus dem Skript Schritte, die drei Verzweigungen, `try` und die Enden ab. Es ist noch nicht das
  Format von `diagram.Graph` und kennt keine Abschnitte.

Getrennt davon lief ein Python-Schritt als Funktion in einem JavaScript-Workflow auf der echten Engine mit Postgres,
über eine Freigabe und einen Neustart hinweg, ohne ein zweites Mal ausgeführt zu werden. Das ist der Weg, der **heute
schon** offen steht, bis dieses Konzept gebaut ist.

## 6. Was fehlt

| Wo | Was |
| --- | --- |
| gpy | Die Stelle eines Aufrufs. Eine Host-Funktion erfährt heute nicht, aus welcher Zeile sie gerufen wurde. |
| gpy | `flow` um das Format von `diagram.Graph` ergänzen: Abschnitte, Knotenarten, Ids und Handles aus ADR-0029 |
| Core | Eine Sprache muss `Call.Sites` setzen können. Heute liest der Core sie aus den goja-Frames. |
| `workflow` | Trennstelle, Feld `language` samt Migration, Fehlertexte ohne Bezug auf JavaScript |
| Autor-Assistent | Wortschatz und Beispiele je Sprache. Heute lernt er JavaScript. |

## 7. Schritte

1. **Trennstelle.** Nur JavaScript, kein neues Verhalten. Beweis: alle Golden-Dateien und Szenarien unverändert.
2. **Python ausführen, nur in der Simulation.** Beweis: die acht Szenarien der Rechnungsfreigabe.
   **Haltepunkt:** siehe unten.
3. **Python prüfen und veröffentlichen.** Erst jetzt nimmt `PutDefinition` Python an, denn eine Prüfung, die nicht alles
   liest, wäre eine Lücke. Beweis: End-zu-End-Tests mit Postgres und Neustart des Workers.
4. **Ablaufbild und Live-Stand.** Beweis: Aufrufe landen auf den erwarteten Knoten, wie in ADR-0029.
5. **Assistent** schreibt neue Workflows in Python.
6. **JavaScript beenden.**
   - Neue Definitionen und Versionen nur noch in Python, ab der Version, die Schritt 5 enthält.
   - Laufende Instanzen laufen in JavaScript zu Ende. Ein Wechsel mitten im Lauf ist nicht vorgesehen, weil der Replay
     nicht passen würde.
   - Bestehende Workflows übersetzt der Assistent. Ihre Szenarien beweisen, dass sich nichts geändert hat.
   - Ist die letzte Instanz beendet, werden `scriptcheck`, die Ableitung aus dem JavaScript-Baum, `workflowLibJS` und die
     Trennstelle gelöscht.

**Der Haltepunkt nach Schritt 2** fragt nicht mehr, welche Sprache es wird, sondern ob etwas Python aufhält:

- Braucht Python Sonderfälle in Commit, Policy oder Replay?
- Ist ein Skript mit vielen Aufrufen beim Wiederholen deutlich langsamer als in JavaScript?
- Gibt es ein Szenario, das sich in Python nicht ausdrücken lässt?

Dreimal nein heißt weiter bis Schritt 6. Ein Ja wird zuerst in gpy gelöst. Erst wenn das nicht geht, endet der Versuch,
und der Python-Teil wird entfernt.

## 8. Risiken

- **Der Übergang bleibt für immer.** Das ist das wahrscheinlichste. Gegenmittel: Schritt 6 gehört zum Vorhaben, und ab
  Schritt 5 bekommt JavaScript keine neuen Funktionen mehr.
- **Sicherheit.** Python-Skripte laufen auf Servern mit mehreren Mandanten in den Worker-Prozessen von gpy, nicht im
  Prozess der Engine. Eine unabhängige Prüfung von gpy gehört vor Schritt 6.
- **Wir tauschen Grenzen, wir verlieren sie nicht.** gpy ist nur Pythons Kern: kein PyPI, eine Auswahl der
  Standardbibliothek. Neue Lücken finden wir, nicht eine große Gemeinschaft.
- **Neue Version des Interpreters bei wartenden Instanzen.** Ändert gpy sein Verhalten, kann der Replay abweichen. Vor
  Schritt 3 klären, ob die Version an der Instanz stehen soll.
- **Go-Version.** gpy verlangt Go 1.27, `workflow` 1.26. Spätestens wenn Python Standard wird, zieht `workflow` nach.

## 9. Zu entscheiden

1. **Start:** Empfehlung: Schritte 1 und 2 bauen, dann der Haltepunkt.
2. **Name im Wortschatz:** Empfehlung `all_of`. `all` würde Pythons eigene Funktion verdecken.
3. **Ort des Adapters:** Empfehlung: eigenes Modul im Repository von gpy, neben `adapters/thinkingcore`.
4. **Skripte der Agenten:** Empfehlung: später und getrennt. Python geht dort schon wahlweise (ADR-0041). Erst wenn auch
   sie umgestellt sind, kann goja ganz aus dem Core.

Wird das Konzept angenommen, hält ein ADR die Entscheidungen S1 bis S9 fest.
