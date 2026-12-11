# Eine agentische Workflow-Engine auf thinking-core

Stand: 11.12.2026 · Status: Analyse, keine Entscheidung

> **Nachtrag:** Das [Fachkonzept](../workflow/fachkonzept.md) geht über diese
> Analyse hinaus. Weil der Core nicht rückwärtskompatibel bleiben muss, nimmt
> es statt Weg A den Umbau des Loops zur Zustandsmaschine. Wiederholt wird dann
> die Phase (Denken oder Handeln), nicht die ganze Run. Grund: Nur so bleiben
> die Idempotency Keys bei einer Wiederholung stabil.

Grundlage: *Fachkonzept: Agentische Workflow-Engine (Go, goja, River)*, Entwurf V1
vom 11.12.2026. Die Frage dazu: Wie kommt diese Engine zu thinking-core, und
muss das Repo dafür in eine Core-Engine und eine Workflow-Engine geteilt werden?

## Kurzantwort

- **Ein Split in zwei Repos ist nicht nötig, eine Umstrukturierung des
  bestehenden Codes auch nicht.** Die Engine wird ein **eigenes Go-Modul im
  selben Repo** (`workflow/`, eigenes `go.mod` plus `go.work`). `ext/mcp` macht
  das schon so vor. River, pgx und Postgres bleiben so aus dem Build jedes
  Library-Nutzers heraus ([ADR-0009](../adr/0009-thin-core-optional-packages.md)).
- **Etwa 80 % des Fachkonzepts existieren im Core schon**, unter anderen Namen:
  Code-as-Action, Sandbox mit Limits, `PolicyChecker`, Deny-then-ask, `state`,
  `answer()`, Cancel per Context, OTel, Redaction und Evals.
- **Der Core braucht zwei kleine neue Seams**, beide nach dem Muster der
  bestehenden:
  1. einen Weg, eine Run **anzuhalten statt zu beenden** (Suspend/Yield), für
     Approvals, `sleep()` und ein dauerhaftes `ask()`;
  2. einen **Script-Check vor der Ausführung** (der AST-Check aus Abschnitt 6
     des Fachkonzepts).
- **Ein Begriff muss vorher geklärt werden:** Die *Runde* des Konzepts ist im
  Core **nicht** ein Turn, sondern ein ganzer `Loop.Run`. Daran hängt, wie
  viel im Core zu ändern ist (siehe unten).

## Was der Core schon mitbringt

| Fachkonzept | thinking-core heute | Lücke |
| --- | --- | --- |
| Script pro Runde, goja, nur Packs | `agentloop` + `sandbox`, [ADR-0004](../adr/0004-code-as-action.md), [ADR-0008](../adr/0008-sandbox-is-the-trust-boundary.md) | keine |
| `state`, `log`, `answer` | `state` (geschützt gegen Ersetzen), `log`, `answer()`, `done()` | `sleep()` fehlt (→ Suspend) |
| `Executor`-Interface | `SandboxBuilder` (+ `pool` als Decorator) | keine; QJS/wasm später hinter derselben Seam |
| Limits: Laufzeit, State-Größe, Log | `RunTimeout`, `exec_clock`, `MaxStateBytes`, Log-Cap, `MaxIterations` | Pack-Calls pro Runde und Rückgabegröße: in der Engine-Policy zählen |
| Policy pro Pack-Call | `sandbox.PolicyChecker` (Tool-Name + Argumente) | Klassen, Taint, Budget: Engine-Implementierung, keine Core-Änderung |
| Approval | Deny-then-ask, `InputRequester`, Grants pro Session (`agentloopsql/grants.go`) | blockiert heute die Goroutine; das Konzept will pausieren (→ Suspend) |
| Kill hart | Context-Cancel unterbricht goja (`sandbox/cancel_test.go`) | Registry `agent_id → cancel` gehört in die Engine |
| State-Snapshot, Event-Log | `SessionStore.UpdateData`, `StepStore.Append`, `RunEvent` | Postgres-Stores, transaktional (siehe unten) |
| Tenant | `Scope{WorkspaceID, ProjectID}` | Tenancy bleibt bewusst außerhalb des Core ([ADR-0002](../adr/0002-standalone-library-not-an-application.md)) |
| LLM-Gateway, Kosten | `llm.Client`, Retries im Client, Token-Zählung pro Call | Budget und Rate-Limit als Decorator um `llm.Client` |
| Traces | OTel-Seam ([ADR-0015](../adr/0015-observability-seams.md)) | keine |
| Secrets nie im Prompt | `ext.SecretPack`, `Redactor` | keine |
| Evals, Injection-Korpus | `eval`, `bench`, `ext/pack_corpus_test.go` | Korpus gegen die Engine-Policy |
| Nachricht an den Agent | `RunRequest.Message` | keine |
| HTTP/SSE-Transport | `agentrun`, `agentloop serve` ([ADR-0019](../adr/0019-a-configurable-service-beside-the-library.md)) | multi-tenant, dauerhaft, Postgres |

Neu ist damit vor allem die **Betriebsschicht**: Agent-Lifecycle, Epoch-Fencing,
River-Jobs, Outbox, Approvals als Datensätze, Budgets pro Tenant, Control-Plane-API.
Das ist Anwendung, nicht Loop, und gehört deshalb nicht in den Core.

## Die Begriffsfrage: Runde, Run, Turn

Im Core gilt:

- **Turn**: ein LLM-Call plus ein Script.
- **Run** (`Loop.Run`): eine Nachricht rein, mehrere Turns, bis `answer()`, bis
  `MaxIterations` erreicht ist oder ein Fehler die Run beendet. Ein Script ohne
  `answer()` führt zum nächsten Turn **in derselben Run**.
- **Session**: viele Runs. Steps und State überleben dazwischen in den Stores.

Das Fachkonzept setzt *Runde* gleich einem Turn. Zwei Wege:

**A. Runde = eine Run (Empfehlung für V1).** Ein `agent_round`-Job ruft
`Loop.Run` einmal auf. Session-ID ist die Agent-ID, die Nachricht ist das, was
seit der letzten Runde passiert ist: der Auftrag, eine Nachricht, eine
Approval-Entscheidung oder ein fälliger Timer. Die Run endet mit `answer()`
(Agent `completed`) oder mit einem Suspend (`waiting_approval`, `sleeping`).
Nach `MaxIterations` folgt die nächste Runde mit Fortsetzungsnachricht.

- Am Core ändert sich dafür außer dem Suspend nichts.
- Preis: Ein Absturz wiederholt die ganze Run, also mehrere LLM-Calls statt
  einem. `MaxIterations` klein halten (5–8) und `read`-Calls über `pack_calls`
  cachen, wie es Abschnitt 9 ohnehin vorsieht.

**B. Runde = ein Turn.** Dafür bräuchte der Core eine Turn-API (etwa
`Loop.Step(ctx, history, state) → Outcome`). `runTurn` in `agentloop/run.go`
ist heute eine Closure über einen guten Teil des Run-Zustands (Korrekturzähler,
letzter Fehler, gehaltene Antwort, Compaction). Das herauszulösen ist ein
großer Refactor des am besten getesteten Codes im Repo. Das lohnt sich erst,
wenn Messungen zeigen, dass wiederholte Runs zu teuer sind. Im Konzept steht
das als Phase V3.1, *Durable Steps*.

Ich würde das Fachkonzept auf A anpassen und dort definieren: **Runde = eine
Aktivierung des Agents, bestehend aus 1–n Turns.**

## Die Runde transaktional abschließen, ohne den Core zu ändern

Abschnitt 9 verlangt einen Abschluss in einer einzigen Transaktion. Der Loop
schreibt dagegen über `StepStore.Append` und `SessionStore.UpdateData`, verteilt
über die Run. Das passt trotzdem zusammen, ohne den Core anzufassen:

- Die Engine gibt dem Loop **puffernde Stores**. `LastN` und `Get` lesen aus
  Postgres; `Append`, `UpdateData` und `Finalize` sammeln nur im Speicher.
- Nach `Loop.Run` schreibt die Engine alles in **einer** Transaktion: Epoch-Check
  auf `agents`, Steps, State, Events (aus `OnEvent` gepuffert), Outbox-Jobs,
  nächster River-Job, `JobCompleteTx`.
- Bricht die Run ab, ist nichts geschrieben. River vergibt den Job neu, und die
  Runde startet sauber vom letzten Commit.

Die Stores müssen `agentlooptest.StepStoreContract` und
`SessionStoreContract` bestehen. Laut `AGENTS.md` gilt: Contract-Assertion
zuerst, Implementierung danach. Die Falle mit `StepIndex` bleibt bestehen: in
Postgres nach Einfügereihenfolge sortieren (Identity-Spalte), nie nach Index
und nie nach UUIDv7 ([ADR-0010](../adr/0010-store-interfaces-and-conformance.md),
Revision 2026-09-03).

## Was im Core fehlt

### 1. Suspend: eine Run anhalten statt sie zu beenden

Heute endet eine Run mit `completed`, `max_iterations`, einem Fehler oder
einem Abbruch. Das Konzept braucht einen vierten Ausgang: **angehalten,
fortsetzbar**. Der Agent belegt dabei weder Goroutine noch Runtime.

Vorschlag in der Form der bestehenden Seams:

- `sandbox` bekommt einen Weg, mit dem ein Pack die laufende Ausführung
  **unfangbar** beendet. Am einfachsten geht das über
  `runtime.Interrupt(suspendValue)`, denn ein Interrupt lässt sich in JS nicht
  per `try/catch` abfangen, eine geworfene Exception schon.
- `agentloop` erkennt das, persistiert den **State vor dem Script** (der
  Teil-State des abgebrochenen Scripts wird verworfen, genau wie heute bei
  einem Fehler), schreibt einen Step und beendet die Run mit
  `Status: "suspended"` und dem Grund in `RunResult`.
- Die Engine macht daraus `waiting_approval` oder `sleeping`. Fortgesetzt
  wird mit einer neuen Run und einer Nachricht wie „Freigabe für
  `sendEmail(...)` erteilt“.

Damit fallen drei Funktionen des Konzepts auf einen Mechanismus:

| Funktion | Auslöser im Script | Fortsetzung |
| --- | --- | --- |
| Approval | Pack-Call der Klasse `irreversible`, Policy verlangt Freigabe | Entscheidung per API |
| `sleep(duration)` | Engine-Pack | `agent_timer` mit `ScheduledAt` |
| dauerhaftes `ask()` | `InputRequester` der Engine suspendiert, statt zu blockieren | Antwort per API |

**Approval über Grants statt über Outbox-Ausführung.** Das Konzept führt einen
genehmigten Call außerhalb des Scripts aus (Abschnitt 10). Näher am Core ist
der umgekehrte Weg:

1. Die Freigabe wird als Grant für genau diesen Call mit genau diesen
   Argumenten gespeichert, wie `agentloopsql/grants.go` das heute pro Prompt
   tut.
2. Das Modell führt in der nächsten Runde sein Script erneut aus.
3. Die Policy findet den Grant und lässt den Call durch.
4. Das Modell sieht das echte Ergebnis.

Das kostet einen Turn, erspart aber einen zweiten Ausführungspfad. Außerdem
gilt die Regel „gleiche Argumente oder neue Freigabe“ dann von selbst. Die
Outbox bleibt für die Idempotenz externer Effekte zuständig, nicht für die
Freigabe.

### 2. Script-Check vor der Ausführung

Abschnitt 6 will `eval`, `Function`, `constructor` und Ähnliches vor der
Ausführung ablehnen. Einen Präzedenzfall gibt es schon: `declaresState` in
`sandbox/sandbox.go` prüft den Quelltext vor dem Lauf, und die Fehlermeldung
geht als Feedback an das Modell. Der Vorschlag ist ein optionaler Hook
`ScriptCheck func(code string) error` in `agentloop.Config` oder auf dem
Sandbox. Die Engine liefert den AST-Check, der Core bleibt ohne Meinung dazu.
Ein Verstoß wird wie ein Script-Fehler behandelt: State unverändert, Hinweis an
das Modell, nächster Turn.

### 3. Nicht im Core, obwohl es naheliegt

- **Pack-Klassen** (`read` … `irreversible`): eine Zuordnung Name → Klasse in
  der Engine-Policy. `sandbox.Pack` bleibt, wie es ist. Erst wenn eine zweite
  Anwendung dieselbe Zuordnung braucht, wird daraus ein Feld.
- **Idempotency Key** `agentID:round:callIndex`: Die Engine baut ihre Packs pro
  Run über `Capability.Build` und schließt Agent und Runde dabei ein. Achtung
  mit `pool`: Ein gepoolter Sandbox lebt länger als eine Run, also gehören
  rundenbezogene Werte nicht in einen gepoolten Pack.
- **Tenant, Budget, Fairness, Epoch**: Engine. So verlangt es
  [ADR-0002](../adr/0002-standalone-library-not-an-application.md), unter
  *What would change our mind*: Wenn ein Konsument `tenancy` in einer
  exportierten Signatur braucht, ist die Seam falsch, nicht der Begriff fehlt.

## Repo-Struktur

### Empfehlung: ein neues Modul im selben Repo

```
thinking-core/
├── agentloop/ sandbox/ llm/ ext/ …   # Core, unverändert bis auf Suspend + ScriptCheck
├── ext/mcp/                          # eigenes Modul (Vorbild)
└── workflow/                         # NEU: eigenes Modul github.com/mind-vm/thinking-core/workflow
    ├── go.mod / go.work              # River, pgx; go.work wie in ext/mcp
    ├── agent/        # Lifecycle, Zustände, Epoch
    ├── round/        # River-Worker: Run ausführen, puffern, eine Tx
    ├── store/        # Postgres: SessionStore, StepStore, Events, Approvals, pack_calls
    ├── policy/       # PolicyChecker mit Klassen, Allowlist, Taint, Budget
    ├── outbox/       # Effekte nach Commit, idempotent
    ├── gateway/      # llm.Client-Decorator: Kosten, Rate-Limit, Fallback
    ├── api/          # Control Plane (REST, SSE über LISTEN/NOTIFY)
    ├── migrations/
    └── cmd/workflow/ # Binary mit Rollen server | worker
```

Warum im selben Repo:

- **Die zwei Core-Seams entstehen zusammen mit ihrem ersten Nutzer.** Solange
  Suspend und ScriptCheck noch in Bewegung sind, sind Änderungen über beide
  Module in einem PR billiger als über zwei Repos mit Release dazwischen.
- **Das Muster existiert schon.** `ext/mcp` hat eigenes `go.mod`, eigenen
  `go.work`, eigenen CI-Schritt und eigene Tags (`ext/mcp/vX`). `workflow/`
  bekommt dasselbe und taggt als `workflow/vX`.
- **Der Core bleibt leicht.** Wer `github.com/mind-vm/thinking-core`
  importiert, bekommt weder River noch pgx. Das ist der Kern von
  [ADR-0009](../adr/0009-thin-core-optional-packages.md).

Ein eigenes Repo lohnt sich erst, wenn eine dieser Bedingungen eintritt:

- Die Engine bekommt eine andere Lizenz oder wird kommerziell. Der Core ist MIT
  und öffentlich ([ADR-0016](../adr/0016-mit-and-public.md)).
- Ein anderes Team übernimmt den Betrieb.
- Die Release-Takte laufen dauerhaft auseinander.

Bis dahin kostet ein zweites Repo nur Koordination.

### Verhältnis zu `agentloop serve`

`serve` ([ADR-0019](../adr/0019-a-configurable-service-beside-the-library.md))
ist die kleine Variante: ein Tenant, SQLite, Replay im Speicher, keine
Approvals über Prozessgrenzen hinweg. Die Engine ist die große Variante.
Beide bleiben bestehen. Die Bedingung aus ADR-0019 („callers who need more than
one tenant per process“) ist der dokumentierte Übergang. `agentrun` (Wire-Format,
SSE) kann die Engine wiederverwenden, damit Clients nur ein Event-Format kennen.

### Was nicht umzubauen ist

Kein Package im Core muss umziehen oder umbenannt werden. Die Trennung
„Core-Engine / Workflow-Engine“ gibt es damit als Modulgrenze, ohne dass
bestehende Importpfade brechen.

## Spannungen mit bestehenden ADRs

- **[ADR-0003](../adr/0003-a-bounded-work-horse.md)** schließt Multi-Agent-
  Orchestrierung aus dem Core aus. Die Engine orchestriert keine Agents
  untereinander. Das Konzept schließt Echtzeit zwischen Agents selbst aus. Sie
  betreibt viele unabhängige Agents. Das verträgt sich, verdient aber eine
  eigene ADR, damit nicht jemand später den Ausschluss aus 0003 gegen sie ins
  Feld führt.
- **ADR-0003, Scope:** Gemessen ist retrieve → join → compute → report. Die
  langlebigen Agents des Konzepts (Tage bis Monate, Nachfassen per Timer) sind
  unvermessen. Ein Bench-Schritt mit Suspend und Resume gehört in V1.1, analog
  zu `docs/bench/`.
- **[ADR-0007](../adr/0007-goja-synchronous-runtime.md):** goja ohne Heap-Limit.
  Das Konzept benennt die Grenze ehrlich (Watchdog, `GOMEMLIMIT`). Es ist
  dieselbe Grenze wie im Core, keine neue.

## Anpassungen am Fachkonzept

1. **Runde neu definieren:** eine Aktivierung mit 1–n Turns (Weg A),
   `MaxIterations` als Limit pro Runde in die Tabelle der Limits aufnehmen.
2. **Approval-Ablauf (Abschnitt 10):** Freigabe als Grant und Wiederholung des
   Scripts statt Ausführung des Calls über die Outbox; die Outbox bleibt für
   die Idempotenz.
3. **Abschnitt 5:** `Executor` nicht neu erfinden, sondern `SandboxBuilder`
   nennen. `RoundOutput.Pending` und `Sleep` werden zu `RunResult.Status ==
   "suspended"` plus Grund.
4. **Abschnitt 6, Pack-Definition:** `Schema`, `Doc` → das vorhandene
   `Pack.Prompt` mit TypeScript-`declare`-Zeilen (`AGENTS.md`: Der Prompt ist
   die ganze Schnittstelle des Modells zum Pack). Klasse, Kosten und Ziele als
   Engine-Metadaten neben dem Pack.
5. **Abschnitt 15:** In V1 die zwei Core-Seams als ersten Schritt nennen; sie
   sind der einzige Teil, der den Core berührt.

## Nächste Schritte

1. Die Weg-A-Entscheidung als ADR 0020 festhalten (Status *Exploring*): „Eine
   Workflow-Engine als eigenes Modul neben dem Core“.
2. **Suspend im Core**, test-first: Ein Pack, das suspendiert, beendet die Run
   mit `suspended`, der State vor dem Script bleibt erhalten, `try/catch` im
   Script fängt den Suspend nicht ab. End-to-end gegen einen geskripteten
   OpenAI-Endpoint prüfen, wie `AGENTS.md` verlangt.
3. **`ScriptCheck`-Hook** im Core, mit dem AST-Check als erstem Nutzer.
4. `workflow/` anlegen: zuerst die Postgres-Stores gegen die Contracts, dann
   ein `agent_round`-Worker mit puffernden Stores und einer Transaktion, dann
   Lifecycle und Epoch. API und Outbox danach.
