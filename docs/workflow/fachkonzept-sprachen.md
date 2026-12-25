# Fachkonzept: Workflows in mehr als einer Sprache

Stand: 25.12.2026 · Status: Vorschlag, nichts davon ist gebaut · Grundlage:
[Fachkonzept Phase 2](fachkonzept-phase-2.md), [ADR-0027](../adr/0027-a-workflow-is-a-program-run-of-the-agent-loop.md),
[ADR-0029](../adr/0029-the-diagram-is-derived-from-the-ast-calls-are-located-by-call-site.md),
[ADR-0041](../adr/0041-a-run-may-write-its-scripts-in-another-language.md)

## 1. Ziel

Die Engine soll keine Sprache kennen, sondern einen Vertrag, den jede Sprache erfüllt. JavaScript bleibt, wie es ist.
Python (über [gpy](https://github.com/mind-vm/gpy)) kommt als zweite Sprache dazu.

Der Anlass sind Notebooks: Fachleute bauen dort mit einem Assistenten Abläufe in Python und probieren sie aus. Ein
solcher Ablauf soll sich als Workflow veröffentlichen lassen, ohne in eine andere Sprache übersetzt zu werden.

**Fertig ist es, wenn** das Leitbeispiel Rechnungsfreigabe in Python dieselben acht Szenarien besteht wie in
JavaScript, ohne dass ein Szenario geändert wird.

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
| **S1** | **Den Vertrag aus dem Bestand herausziehen, nichts neu bauen.** JavaScript ist die erste Implementierung und verhält sich Byte für Byte wie vorher | Die Engine ist durch viele Regeln und Tests abgesichert. Ein Neubau verlöre sie. |
| **S2** | **Die Sprache steht an der Definition** (`language`, Standard `javascript`) und ist mit der Version fest | Wartende Instanzen laufen Wochen. Welche Sprache gilt, darf nie geraten werden. |
| **S3** | **Eine Sprache je Workflow** | Gemischte Skripte hätten zwei Fehlerbilder, zwei Prüfungen und kein gemeinsames Ablaufbild. Agenten und Effekte sind ohnehin sprachneutral. |
| **S4** | **Die Funktionen `wf.*` sind die gemeinsame Grenze.** Jede Sprache bringt nur ihren Wortschatz darüber mit | Policy, Taint, Commit und Szenarien erkennen Aufrufe an diesen Namen. Sie bleiben dadurch unverändert. |
| **S5** | **Das Ablaufbild bleibt ein Format, die Ableitung gehört der Sprache** | Live-Stand, Abdeckung, Vergleich und Oberfläche arbeiten auf `Graph` und FlowJSON, nicht auf Quelltext. |
| **S6** | **Bearbeiten im Bild, Blueprint und Mutationen sind freiwillig.** Fehlt eines, sagt die API das mit Grund | Sonst müsste Python am Anfang Teile nachbauen, die noch niemand braucht (allein `edits`, `apply` und `dataflow` sind rund 2.900 Zeilen). |
| **S7** | **Die Anwendung meldet Sprachen an** (`Options.Languages`). Weder Core noch `workflow` hängen von gpy ab | Wie bei Capabilities. Der Adapter für Python liegt im Repository von gpy. |
| **S8** | **goja im Gate bleibt vorerst** | Der tiefste Eingriff mit dem kleinsten Nutzen: Python braucht ihn nicht. Wieder aufnehmen, wenn eine Sprache an der Hülle scheitert oder deren Kosten messbar stören. |
| **S9** | **Zwei Sprachen, keine Plugin-Schnittstelle für beliebige** | Ein Vertrag aus zwei echten Implementierungen ist geprüft, einer für gedachte ist geraten. |

## 4. Der Vertrag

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

Das ist eine Skizze. Die endgültige Form entsteht beim Herausziehen in Schritt 1. Freiwillig dazu: `Blueprint`,
`Edit` (Änderungen im Bild) und `Mutants`.

**Was jede Sprache beim Ausführen garantieren muss:**

1. **Gleicher Lauf, gleiche Aufrufe.** Uhr und Zufall kommen von der Engine, die Reihenfolge von Sets und Dicts ist
   fest. Sonst passt der Replay nicht.
2. **Nicht abfangbar.** Anhalten, Zeitablauf und Grenzen beenden das Skript, kein `catch`, `except` oder `finally` hält
   sie auf.
3. **Eine Ablehnung ist ein Wert.** `approve()` liefert falsch, ein Tippfehler in der Rolle bleibt ein Fehler.
4. **Jeder Aufruf hat eine Stelle** (Zeile, Spalte in Bytes, im Code des Autors), auch `when()`.
5. **Grenzen** für Speicher, Rechenzeit und Verschachtelung.

Diese Punkte werden ein gemeinsamer Vertragstest, den jede Sprache besteht, wie `StepStoreContract` bei den
Speichern.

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
| `workflow` | Vertrag, Feld `language` samt Migration, Fehlertexte ohne Bezug auf JavaScript |
| Autor-Assistent | Wortschatz und Beispiele je Sprache. Heute lernt er JavaScript. |

## 7. Schritte

Jeder Schritt ist für sich nützlich und einzeln zu übernehmen.

1. **Vertrag herausziehen.** Nur JavaScript, kein neues Verhalten. Beweis: alle Golden-Dateien und Szenarien
   unverändert.
2. **Python ausführen, nur in der Simulation.** Wortschatz, `Run`, Vertragstest. Beweis: die acht Szenarien der
   Rechnungsfreigabe.
3. **Python prüfen und veröffentlichen.** Erst jetzt nimmt `PutDefinition` Python an, denn eine Prüfung, die nicht alles
   liest, wäre eine Lücke. Beweis: dieselben End-zu-End-Tests mit Postgres und Neustart des Workers.
4. **Ablaufbild und Live-Stand.** Beweis: Aufrufe landen auf den erwarteten Knoten, wie bei JavaScript in ADR-0029.
5. **Assistent.** Er schreibt Workflows in der Sprache der Definition.

**Danach, einzeln zu entscheiden:** „Als Workflow veröffentlichen“ aus einem Notebook, Bearbeiten im Bild für Python,
goja aus dem Gate lösen.

**Abbruchpunkt nach Schritt 2:** Braucht Python dort Sonderfälle in Commit, Policy oder Replay, stimmt die Grenze aus S4
nicht. Dann wird der Vertrag geändert und nicht Python angepasst.

## 8. Risiken

- **Zwei Sprachen laufen auseinander.** Jede neue Funktion des Wortschatzes muss in beide. Gegenmittel ist der
  Vertragstest: Er nennt jede Funktion, eine fehlende fällt sofort auf.
- **Neue Version des Interpreters bei wartenden Instanzen.** Ändert gpy oder goja das Verhalten, kann der Replay
  abweichen. Das Problem gibt es heute schon, mit gpy verdoppelt es sich. Vor Schritt 3 klären, ob die Version des
  Interpreters an der Instanz stehen soll.
- **Sicherheit.** gpy ist jung und nicht unabhängig geprüft. Auf Servern mit mehreren Mandanten gehören Python-Skripte
  in die Worker-Prozesse von gpy, nicht in den Prozess der Engine.
- **Go-Version.** gpy verlangt Go 1.27, `workflow` 1.26. Betroffen ist nur, wer Python anmeldet.
- **Aufwand ohne Nutzer.** Bis ein Kunde Python-Workflows betreibt, ist der Nutzen angenommen. Schritt 1 und 2 zeigen
  mit wenig Einsatz, ob der Rest lohnt.

## 9. Zu entscheiden

1. **Umfang:** Empfehlung: Schritte 1 und 2 bauen, dann neu entscheiden.
2. **Name im Wortschatz:** Empfehlung `all_of`. Alternative ist `all` mit einem Hinweis der Prüfung, dann verdeckt es
   aber Pythons eigene Funktion.
3. **Ort des Adapters:** Empfehlung: eigenes Modul im Repository von gpy, neben `adapters/thinkingcore`.

Wird das Konzept angenommen, hält ein ADR die Entscheidungen S1 bis S9 fest.
