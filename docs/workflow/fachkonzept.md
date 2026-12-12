# Fachkonzept: Workflow-Engine auf thinking-core

Stand: 12.12.2026 · Status: Entwurf V2, Phase 1.1 ausgeliefert

Grundlage sind der Entwurf V1 (*Fachkonzept: Agentische Workflow-Engine (Go,
goja, River)*) und die Analyse in
[`docs/research/workflow-engine.md`](../research/workflow-engine.md).
Rückwärtskompatibilität des Core ist **keine Randbedingung**: Wo der Core im
Weg steht, wird er umgebaut, nicht umgangen.

---

## 0. Was sich gegenüber Entwurf V1 ändert

| # | Entwurf V1 | Dieses Konzept | Warum |
| --- | --- | --- | --- |
| 1 | Die *Runde* ist die kleinste Einheit, die wiederholt wird. Wird ein Script wiederholt, schreibt das LLM es neu. | Die kleinste wiederholbare Einheit ist eine **Phase**: *Denken* (LLM-Call) oder *Handeln* (Script ausführen). Jede Phase endet mit einem eigenen Commit. | Wird nach einem Absturz neu *gedacht*, kommt ein anderes Script mit anderen Pack-Calls heraus. Der Idempotency Key `agent:round:callIndex` passt dann auf einen anderen Call, und doppelte Effekte sind möglich. Wird nur neu *gehandelt*, läuft dasselbe Script noch einmal, und die Keys stimmen. |
| 2 | Die Engine baut einen eigenen Executor, Context Builder und eine eigene Runde. | **Der Core wird zur Zustandsmaschine** (`Loop.Step`). Die Engine und die CLI teilen einen Codepfad. | Elision, Compaction, Kontextbudget, die Regel für gehaltene Antworten und Retry-Hinweise existieren schon und sind gemessen. Eine zweite Implementierung würde davon abweichen. |
| 3 | Pack-Definition mit Schema, Doc, Klasse und Handler; Policy pro Pack | **Eine zentrale Schranke für Pack-Calls im `sandbox`**: Jede Host-Funktion wird mit Klasse registriert. Policy, Zähler, Größenlimit, Idempotency Key und Event entstehen an einer Stelle. | Heute ruft jeder Pack die Policy selbst auf. Ein Pack, der das vergisst, öffnet still eine Lücke. |
| 4 | Approval: der Call wird über die Outbox ausgeführt | Approval: **Grant für genau diesen Call und erneute Ausführung des gespeicherten Scripts** | Es gibt keinen zweiten Ausführungsweg, das Modell sieht das echte Ergebnis, und „gleiche Argumente oder neue Freigabe“ gilt von selbst. |
| 5 | `sleep`, Approval und `ask` sind getrennte Mechanismen | **Ein Mechanismus: Suspend.** Das Script wird unfangbar angehalten, der Agent wartet ohne Goroutine. | Drei Funktionen mit einem Zustandsübergang |
| 6 | `agent_events` und State sind getrennt vom Verlauf | **Das Step-Log ist die einzige Quelle für den Kontext.** Der Kontext ist eine Funktion aus Steps und State. | Replay und Debugging werden trivial, und der Kontext lässt sich nach einem Absturz exakt rekonstruieren. |
| 7 | goja, später QJS oder wasm | goja bleibt; **Sobek** wird beobachtet, ein Wechsel hängt an benannten Bedingungen (Abschnitt 6) | Der Wechsel wäre ein Austausch des Imports hinter derselben Schnittstelle, bringt heute aber nichts, was die Engine braucht. |

### Abweichungen, die ausgeliefert wurden (Stand Phase 0)

Beim Bau von Phase 0 weicht der Core in fünf Punkten von diesem Konzept ab. Der
Code gilt; die Abschnitte unten sind entsprechend zu lesen.

- **Eine Ablehnung ist ein fangbarer Fehler am Call**, kein unfangbarer Abbruch
  (Abschnitte 5 und 10). Das Script kann sie mit `try/catch` behandeln und
  erhält den Grund; nur das *Warten* (Suspend) ist unfangbar. Ein abgelehnter
  Call wird im selben Lauf nicht erneut gefragt.
- **`sleep()` ist ein optionales Pack** (`sandbox.SleepPack`), nicht Teil des
  Kern-Prompts (Abschnitt 4.4). Der Kern-Prompt bleibt minimal und gemessen; ein
  Host, der warten kann (die Engine), registriert das Pack. Die CLI tut es nicht.
- **`Config.Resolver` und `agentloop.ResolveSleep`.** `Run` beantwortet einen
  Suspend im Prozess über einen `Resolver`; ohne Resolver nur `sleep`, jeder
  andere Suspend beendet den Lauf als `suspended` mit `ErrRunSuspended`. `Step`
  ruft den Resolver nie: Die Engine antwortet über `StepRequest.Resume`. Das
  ersetzt den hier beschriebenen „In-Memory-Treiber“ (Abschnitt 4.4).
- **Der Call-Cache ist `Config.CallCache`**, Schlüssel (Session, `Seq`, Index).
  Ein Host, der pro `Step` einen neuen `Loop` baut, muss ihn teilen.
- **Limits sind im Core standardmäßig aus.** Die Schranke zählt und begrenzt
  erst, wenn der Host `GateConfig`-Limits setzt; der Core legt keine Zahl fest,
  die eine Engine dann überstimmen müsste.

### Abweichungen, die ausgeliefert wurden (Stand Phase 1.1)

Die Härtung (PR #58–#69) weicht in diesen Punkten bewusst vom Konzept ab. Der
Code gilt; die Abschnitte 7, 8, 10, 11 und 12 sind entsprechend zu lesen.

- **Taint** (Abschnitt 7): Der Geltungsbereich ist der **gesamte Verlauf des
  Agents**, nicht die Aktivierung, weil State fremden Text über Aktivierungen
  trägt (neueste 200 nicht vertrauenswürdige Ergebnisse). Er eskaliert nur
  freigegebene `irreversible`-Calls zu `Approve`; `external`-Calls werden nicht
  eskaliert. Antworten auf `ask()` zählen als vertrauenswürdig, denn eine Person
  hat sie geschrieben. `Sensitive`-Funktionen speichern kein Ergebnis und sind
  für den Taint unsichtbar. Quellen sind Funktionen mit `FuncSpec.Untrusted`
  (Core v0.11.0) und `external`-Funktionen.
- **Grants gelten genau einmal** (Abschnitt 8), nur nicht für Grant-Namen, deren
  Funktionen alle `external` sind (`fetch`: Hosts, `allowUrls`). Ein Host, der
  einmal freigegeben ist, bleibt es für den Agent. MCP-Tools sind nicht
  `external`; jede Nutzung wird neu gefragt.
- **Webhooks laufen über eine Zeilen-Queue** (`webhook_deliveries`), die in der
  Transaktion des Events entsteht, nicht über River. Die Zeile *ist* die
  Queue; ein Job bräuchte zusätzlich einen Queue-Platz, eine Retry-Policy und
  einen Rescue-Pfad für ein kurzes, idempotentes POST.
- **Effects** (`Options.Effects`) sind die Outbox-API (Abschnitt 7,
  [ADR-0024](../adr/0024-outbox-for-effects.md)). Inline-`irreversible`-Funktionen
  aus Host-Packs bleiben at-least-once; die Engine warnt einmal pro Funktion.
  Ein Script, das bei der Wiederholung einen anderen Call an der Stelle eines
  schon committeten Effects macht (*diverged*), lässt den Agent scheitern.
- **Rollen:** `X-Actor` gilt nur mit dem Tenant-Token (aufgezeichnet als
  `tenant:<actor>`); Principals mit Rollen entscheiden über Freigaben
  (`tenants.policy.approvers`, erste passende Regel, sonst Rolle `approver`).
  Der Endpunkt für Nachrichten ist nur für den Admin offen. Das Go-API ist
  gebrochen: `Decision.By` wurde zu `Decision.Actor`.
- **Absturzschutz:** `agents.unfinished_phases` zählt Phasen, in denen ein
  Worker starb; über `Options.MaxCrashes` (3) scheitert der Agent mit Grund.
  Ein Speicher-Watchdog beendet den Worker bei 90 % des Limits mit Status 3
  (Abschnitt 6). Worker und Server sind getrennte Dienste in `deploy/`.
- **Ein Trace pro Aktivierung** ist umgesetzt, die Trace-ID steht in
  `agents.trace_id` (Abschnitt 12). Ein AST-Check (`workflow/scriptcheck`) läuft
  vor jedem Handeln (Abschnitt 4.5).

Die Non-Goals aus V1 bleiben: keine DSL, kein Code von Kunden, keine
MicroVMs, kein Message-Bus, keine Echtzeit zwischen Agents, kein
Step-Journal *innerhalb* eines Scripts.

---

## 1. Zielbild und Scope

Die Engine betreibt viele langlebige Agents parallel. Ein Agent denkt, indem er
JavaScript schreibt; das Script läuft in goja und handelt nur über
freigegebene Host-Funktionen (Packs). Stack: **Go, goja, Postgres, River**,
also eine Binary und eine Datenbank.

### Ziele

- Agents starten, anhalten, fortsetzen und beenden, einzeln und pro Tenant.
- **Ein Absturz kostet höchstens eine Phase**: einen LLM-Call oder eine
  Script-Ausführung. Daten gehen nie verloren, Zustandsänderungen werden nie
  doppelt geschrieben.
- Ein externer Effekt, der mehr als einmal angestoßen wird, trägt jedes Mal
  denselben Idempotency Key.
- Freigaben, Timer und Rückfragen halten den Agent an, ohne Ressourcen zu
  belegen.
- CLI, `agentloop serve` und Engine nutzen denselben Loop. Ein Verhalten, das
  auf der CLI gemessen wurde, gilt auch in der Engine.

### Was die Engine nicht ist

Kein allgemeiner Workflow-Server. Der Einsatzbereich ist der, den
[ADR-0003](../adr/0003-a-bounded-work-horse.md) gemessen hat (retrieve → join →
compute → report), erweitert um **Zeit**: Ein Agent wartet auf Menschen, Fristen
und Antworten von außen.

---

## 2. Begriffe

| Begriff | Bedeutung | Lebensdauer |
| --- | --- | --- |
| Tenant | Mandant: Grenze für Daten, Budgets und Policies | dauerhaft |
| Definition | Vorlage: System-Prompt, Modell, Packs, Limits, Policy-Ausnahmen; versioniert | versioniert |
| Agent | Adressierbare Identität mit Auftrag, Status, Budget und `epoch`. Im Core ist das eine **Session**. | Tage bis Monate |
| Aktivierung | Ein Abschnitt Arbeit zwischen zwei Wartezuständen: ausgelöst durch Start, Nachricht, Freigabe oder Timer, beendet durch `answer()`, Suspend oder Fehler. Im Core ist das ein **Run**. | Sekunden bis Minuten |
| Zug (Turn) | Denken plus Handeln: ein LLM-Call und höchstens ein Script | Sekunden |
| Phase | *Denken* oder *Handeln*; **die Einheit, die committet und wiederholt wird** | Sekunden |
| Step | Ein Eintrag im Step-Log (`user`, `script`, `result`, `response`, `correction`, `summary`, `suspend`, `error`). Monoton nummeriert über `seq`. | dauerhaft |
| State | Arbeitsgedächtnis (JSON), das jeder Zug an den nächsten weitergibt; Snapshot pro Handeln-Phase | dauerhaft |
| Pack-Call | Ein Aufruf einer Host-Funktion; läuft durch die Schranke | ein Aufruf |
| Grant | Gespeicherte Freigabe für genau einen Call (Funktion plus Hash der Argumente) | bis verbraucht |
| Suspend | Unfangbares Anhalten eines Scripts mit Grund: `approval`, `sleep` oder `input` | bis zur Fortsetzung |
| Epoch | Zähler am Agent; jeder Eingriff von außen erhöht ihn und macht laufende Arbeit ungültig | dauerhaft |

Der Begriff *Runde* aus V1 entfällt. Er stand für zwei verschiedene Dinge:
Aktivierung und Zug.

---

## 3. Architektur

```mermaid
flowchart LR
    UI[Admin-UI / Kunden-App] -->|REST, SSE| API[API + Control Plane]
    API -->|Tx| PG[(Postgres)]
    PG -->|agent_phase-Job| W[Worker]
    W -->|Step| CORE[agentloop.Step]
    CORE --> GW[LLM-Gateway<br/>llm.Client-Decorator]
    CORE --> SB[sandbox: goja + Schranke]
    SB -->|Pack-Call| POL[Engine-Policy]
    SB --> PK[Packs]
    PK -->|Outbox| PG
    W -->|Tx pro Phase| PG
    PG -->|outbox_effect| OX[Outbox-Worker] --> EXT[Mail, CRM, HTTP]
```

### Verteilung auf Module

| Ort | Inhalt | Abhängigkeiten |
| --- | --- | --- |
| Core (`agentloop`, `sandbox`, `llm`) | Zustandsmaschine `Step`, Schranke, Suspend, Script-Check, Stores als Interfaces | goja, OTel (wie heute) |
| `ext` | Packs, die den Host erreichen; neu: Klassen an allen Funktionen | wie heute |
| **`workflow/`** (eigenes Modul) | Lifecycle, Worker, Postgres-Stores, Policy, Outbox, Gateway, API, Migrationen, Binary | River, pgx |

`workflow/` liegt im selben Repo mit eigenem `go.mod` und `go.work`, nach dem
Vorbild von `ext/mcp`, und wird als `workflow/vX` getaggt. Ein eigenes Repo
lohnt sich erst bei anderer Lizenz, anderem Team oder dauerhaft
unterschiedlichem Release-Takt.

---

## 4. Umbau des Core

Das ist der größte Posten und der erste. Er ist auch dann sinnvoll, wenn die
Engine später käme: Der heutige `Run` hält einen guten Teil seines Zustands in
Variablen einer Closure, und genau das macht ihn nicht fortsetzbar.

### 4.1 `Loop.Step`: ein Run als Zustandsmaschine

```go
type Loop interface {
    // Step führt genau eine Phase aus und kehrt zurück.
    Step(ctx context.Context, req StepRequest) (StepResult, error)
    // Run treibt Step im Speicher bis zum Ende; die CLI nutzt das.
    Run(ctx context.Context, req RunRequest) (RunResult, error)
}

type StepResult struct {
    Phase   Phase      // Think | Act
    Outcome Outcome    // Continue | Answered | Suspended | Failed
    Suspend *Suspend   // Grund und Daten, wenn Suspended
    Steps   []RunStep  // was diese Phase anhängt (die Engine committet sie)
    State   json.RawMessage // nur nach Act
    Usage   CallTokens
}
```

- **Welche Phase dran ist, folgt aus dem Log.** Ist der letzte Step ein
  `script` ohne `result`, wird gehandelt, sonst gedacht. Nach einem Absturz
  zwischen Denken und Handeln wird also das *gespeicherte* Script ausgeführt
  und kein neues angefordert.
- **Was heute im Speicher lebt, wandert ins Log.** Korrekturen
  (leere Antwort, Antwort ohne Script, abgelehnte Antwort) werden zu
  `correction`-Steps. Die Retry-Zähler und `lastError` werden aus den letzten
  Steps abgeleitet, statt als Variablen mitgeführt. Danach gilt:
  **Kontext = f(Steps, State)**.
- **`Run` wird ein kleiner Treiber**, der `Step` in einer Schleife ruft. CLI,
  `serve` und `eval` nutzen ihn, die Engine ruft `Step` direkt auf.
- **State kommt aus dem `SessionStore`**, nicht aus `RunRequest.InitialState`.
  Heute beginnt jede Run mit `{}`, wenn der Aufrufer nichts mitgibt; ein Agent,
  der monatelang lebt, braucht seinen State aber über Aktivierungen hinweg.

### 4.2 Step-Log mit `seq` statt `StepIndex`

`RunStep.StepIndex` wird durch `Seq int64` ersetzt, das der Store vergibt,
streng monoton pro Session. Dazu kommt `RunID` (die Aktivierung). Damit
verschwindet die Falle, die heute in `AGENTS.md` steht und
`agentloopsql` ausführlich erklärt: Der Index wiederholt sich, wenn eine
Session länger als ihr Verlaufsfenster wird. `StepStore.LastN` sortiert nach
`seq`. Die Contract-Tests prüfen das.

### 4.3 Schranke für Pack-Calls im `sandbox`

Heute ruft jeder Pack `CheckPolicy` selbst auf. Neu werden Host-Funktionen über
eine Registrierung angemeldet:

```go
sb.Func(sandbox.FuncSpec{
    Name:    "sendEmail",
    Class:   sandbox.Irreversible, // Read | Compute | Write | External | Irreversible
    Targets: func(args []any) []string { ... }, // für Allowlist und Taint
    Handler: func(call sandbox.Call) (any, error) { ... },
})
```

Jeder Aufruf durchläuft dieselbe Kette, bevor der Handler ihn sieht:

1. **Zähler:** Pack-Calls pro Phase (Startwert 50)
2. **Policy:** `Decide(call) → Allow | Deny(reason) | Approve(reason)`.
   Das ersetzt das heutige `PolicyCheckResult{Allowed}`. Ein drittes Ergebnis
   ist nötig, weil „nicht ohne Mensch“ etwas anderes ist als „nein“.
3. **Grant-Prüfung** bei `Approve`: Gibt es einen Grant für Funktion plus Hash
   der Argumente, wird er verbraucht und der Call läuft. Sonst folgt ein Suspend
   mit Grund `approval`.
4. **Idempotency Key** `agentID:seq:callIndex`. `seq` ist der Step des Scripts,
   also bei jeder Wiederholung derselbe.
5. **Cache für Wiederholungen:** Liegt für diesen Key schon ein Ergebnis vor
   (`pack_calls`), wird es zurückgegeben, ohne den Handler zu rufen.
6. Handler ausführen, `recover` gegen Panics, Größe der Rückgabe begrenzen
   (256 KB), Event schreiben.

`call.IdempotencyKey()` und `call.Ctx` (Tenant, Agent) stehen dem Handler zur
Verfügung. Tenant und Agent kommen nur aus dem Kontext, nie aus Argumenten.
Bestehende Packs in `sandbox` und `ext` werden auf `Func` umgestellt. Das
bisherige Deny-then-ask im Pack (`ext.WorkspacePack`) entfällt; die Schranke
übernimmt es.

### 4.4 Suspend

Ein Pack oder die Schranke ruft `call.Suspend(reason, payload)`. Intern ist das
`runtime.Interrupt(suspendValue)`: Ein Interrupt lässt sich in JS **nicht** per
`try/catch` abfangen, eine geworfene Exception schon. Der Loop erkennt den Wert
und beendet die Phase mit `Outcome: Suspended`.

- **Der State vor dem Script bleibt gültig.** Was das Script bis zum Suspend
  geändert hat, wird verworfen, wie heute bei einem Fehler.
- **Das Script bleibt das gespeicherte Script.** Bei der Fortsetzung wird *es*
  erneut ausgeführt, kein neues. Calls vor dem Suspend kommen aus dem Cache
  (Schritt 5), der freigegebene Call läuft jetzt mit Grant.
- Im Script sichtbar:
  - `sleep(ms)` mit Grund `sleep`;
  - `ask(...)` mit Grund `input`, sobald die Engine statt des blockierenden
    `InputRequester` einen suspendierenden einsetzt;
  - jeder Call, der eine Freigabe braucht, mit Grund `approval`.

Auf der CLI bleibt `ask()` interaktiv: Der In-Memory-Treiber beantwortet einen
`input`-Suspend sofort über das Terminal und setzt fort. Damit verhält sich ein
Script auf CLI und Engine gleich.

**Bedingung für die erneute Ausführung:** Das Script ist bis zum Suspend
deterministisch, wenn alle Calls aus dem Cache kommen. Zeit und Zufall gehören
deshalb ebenfalls in die Schranke: `Date.now()` und `Math.random()` werden pro
Script-Step festgehalten und bei Wiederholung gleich geliefert.

### 4.5 Script-Check

`Config.ScriptCheck func(code string) error`, ausgeführt vor jedem Handeln. Ein
Verstoß zählt wie ein Script-Fehler: State unverändert, Hinweis an das Modell.
Die Engine liefert einen AST-Check (kein `eval`, kein `Function`, kein Zugriff
auf `constructor`, `__proto__` oder `globalThis`, keine dynamischen
Pack-Namen). Zusätzlich entfernt das `sandbox` `eval` und den
`Function`-Konstruktor zur Laufzeit. Der AST-Check ist die zweite Schicht, nicht
die einzige.

### 4.6 Was im Core bleibt, wie es ist

Prompt-Protokoll, `state`, `answer()` mit der Regel für gehaltene Antworten,
Elision, Compaction, `ContextBudget`, Retry-Hinweise, `Redactor`, OTel-Seams,
`llm.Client`. Das sind die gemessenen Teile ([bench](../bench/)), und an ihnen
ändert die Engine nichts.

---

## 5. Lebenszyklus und Ablauf

```mermaid
stateDiagram-v2
    [*] --> created
    created --> running: start
    running --> running: Phase fertig
    running --> waiting: Suspend (approval | input)
    running --> sleeping: Suspend (sleep)
    running --> paused: pause / Budget erschöpft
    waiting --> running: Entscheidung / Antwort
    sleeping --> running: Timer fällig
    paused --> running: resume
    running --> completed: answer()
    running --> failed: Fehlerlimit
    created --> killed: kill
    running --> killed: kill
    waiting --> killed: kill
    sleeping --> killed: kill
    paused --> killed: kill
```

### Eine Phase im Worker

1. River übergibt `agent_phase{agent_id, epoch}`. Der Job ist eindeutig pro
   `agent_id`, solange er `available` oder `running` ist.
2. Agent laden. Passt der Status nicht oder `epoch` nicht, endet der Job ohne
   Wirkung.
3. Budget prüfen (vor jedem Denken). Ist es erschöpft, geht der Agent auf
   `paused`.
4. `loop.Step(ctx, ...)` mit Stores, die aus Postgres lesen und im Speicher
   sammeln.
5. **Eine Transaktion:** `UPDATE agents … WHERE epoch = $epoch` (0 Zeilen
   bedeutet Rollback), neue Steps, State-Snapshot, `pack_calls`, Outbox-Jobs,
   Folgejob oder Statuswechsel, `JobCompleteTx`.

Ein Job darf mehrere Phasen hintereinander ausführen, mit einem Commit nach
jeder (Startwert: höchstens 4 Phasen oder 60 s, danach ein neuer Job). Das spart
die Wartezeit der Queue, ohne dass ein Agent einen Worker lange festhält.

### Ergebnis einer Phase

| Ergebnis | Folgezustand | Folgejob |
| --- | --- | --- |
| Denken: Script geschrieben | `running` | Handeln (im selben Job oder neu) |
| Handeln: kein `answer()` | `running` | Denken |
| `answer()` angenommen | `completed` | `agent_cleanup` |
| Suspend `approval` oder `input` | `waiting` | keiner |
| Suspend `sleep` | `sleeping` | `agent_phase` mit `ScheduledAt` |
| Script-Fehler, Script-Check, Limit | `running` | Denken, Fehler steht im `result`-Step |
| Fehler in Folge über dem Limit (3) | `failed` | keiner, Alarm |
| Transienter Fehler (LLM, Netz) | unverändert | River-Retry mit Backoff, max. 5 |
| `MaxIterations` der Aktivierung erreicht | `paused` | keiner, Hinweis an den Betreiber |

### Fortsetzen

Eine Fortsetzung hängt einen `user`-Step an und reiht `agent_phase` ein, in
einer Transaktion. Danach wird gehandelt, nicht gedacht, weil das Script noch
offen ist (Abschnitt 4.4).

- **Freigabe erteilt:** Grant speichern, `user`-Step „Freigabe für
  `sendEmail(...)` erteilt“.
- **Freigabe abgelehnt:** `user`-Step mit Begründung, das offene Script wird als
  abgebrochen markiert, danach wird gedacht.
- **Timer fällig:** Das offene Script läuft weiter; `sleep()` kehrt jetzt
  zurück.
- **Antwort auf `ask()`:** Das offene Script läuft erneut, `ask()` liefert jetzt
  die Antwort.
- **Nachricht von außen** an einen laufenden Agent: Sie wird beim nächsten
  Denken als `user`-Step angehängt, nicht mitten in einem Script.

---

## 6. Ausführung: goja, Limits, Sobek

| Limit | Mechanismus | Startwert |
| --- | --- | --- |
| Laufzeit pro Script | `exec_clock` mit `Interrupt` | 10 s |
| Aufruftiefe | `SetMaxCallStackSize` | 500 |
| State-Größe | `MaxStateBytes` | 1 MB |
| Rückgabe pro Pack-Call | Schranke | 256 KB |
| Log-Ausgabe | Log-Cap | 64 KB |
| Pack-Calls pro Script | Schranke | 50 |
| Züge pro Aktivierung | `MaxIterations` | 20 |

goja hat kein Heap-Limit pro Runtime
([ADR-0007](../adr/0007-goja-synchronous-runtime.md)). Ausgeliefert
(Phase 1.1): Der Worker liest `memory.max` aus der cgroup (oder
`--memory-limit`), setzt das weiche Go-Limit auf 80 % und beendet sich bei 90 %
mit Status 3; die Restart-Policy des Containers bringt ihn zurück, River
vergibt die Phase neu. Ein Script, das den Worker jedes Mal tötet, scheitert
nach `MaxCrashes` Versuchen. Ein Prozess pro Script bleibt Phase 2.

### Sobek statt goja?

[Sobek](https://github.com/grafana/sobek) ist Grafanas Fork von goja, auf dem
k6 läuft. Laut README ist der Unterschied **experimentelles ESM** (ES-Module),
eingeführt „to facilitate the needs of k6“. Die README sagt zugleich, dass sich
ESM „very likely“ inkompatibel ändern wird und eine Event Loop braucht, die
Sobek „likely never“ mitliefern wird. Upstream-Änderungen von goja werden per
Merge übernommen. Releases oder Tags gibt es keine.

Für die Engine heißt das:

- **Heute bringt Sobek nichts, was gebraucht wird.** Ein Zug ist genau ein
  synchrones Script ohne Module. Promises und `async` parst goja selbst schon;
  was beiden fehlt, ist die Event Loop, und die will
  [ADR-0007](../adr/0007-goja-synchronous-runtime.md) bewusst nicht.
- **Der Wechsel ist billig, wenn er kommt.** Die Typen (`Runtime`, `Interrupt`,
  `Value`) entsprechen goja. Der Austausch betrifft `sandbox` und den Import,
  hinter derselben Schranke.
- **Ein Wechsel wird geprüft, sobald eine dieser Bedingungen eintritt:**
  1. goja upstream bleibt länger als zwei Quartale ohne Fixes, während Sobek
     weiter Fixes bekommt;
  2. wir wollen Pack-Bibliotheken als echte ES-Module laden statt über
     `require`;
  3. Sobek liefert etwas, das wir brauchen und goja nicht hat, etwa ein
     Speicherlimit.

  Bis dahin kostet Sobek nur: einen Fork ohne Releases und eine
  ESM-Schnittstelle, die sich noch ändert.
- **Die größere Frage ist Isolation, nicht der Fork.** Weder goja noch Sobek
  begrenzen den Speicher pro Runtime. Wer das braucht, braucht einen anderen
  Executor (QJS über wazero, wasmtime). Das bleibt Phase V2 hinter
  `SandboxBuilder`.

---

## 7. Packs und Policy

### Klassen und Standard-Policy

| Klasse | Beispiele | Standard |
| --- | --- | --- |
| `read` | `crm.find`, `docs.search`, `kv.get` | erlaubt im Tenant-Scope |
| `compute` | `ai.extract`, `markdown` | erlaubt, zählt aufs Budget |
| `write` | `crm.update`, `kv.put` | erlaubt im Tenant-Scope, in der Phasen-Transaktion |
| `external` | `fetch`, `http.post` | nur Ziele auf der Allowlist des Tenants |
| `irreversible` | `sendEmail`, `payment.create`, `record.delete` | Freigabe, außer die Definition erlaubt die Funktion ausdrücklich |

### Policy-Kette (Engine-Implementierung von `Decide`)

1. Funktion für diese Definition freigegeben?
2. Tenant-Scope der referenzierten Datensätze
3. Allowlist der Ziele (`Targets`) für `external` und `irreversible`
4. Taint: Stammt ein Ziel eines freigegebenen `irreversible`-Calls aus der
   Rückgabe einer `Untrusted`- oder `external`-Funktion (Mail, Web, Dokument)
   im Verlauf des Agents, und steht es in nichts, was eine Person
   geschrieben hat? Dann `Approve`. Teilstring-Heuristik, keine Garantie;
   Abweichungen siehe Abschnitt 0.
5. Budget für Kosten und Anzahl
6. Klasse `irreversible`: `Approve`

Die Prompts der Packs bleiben TypeScript-`declare`-Zeilen (`AGENTS.md`: Der
Prompt ist die ganze Schnittstelle des Modells zu einem Pack). Ein JSON-Schema
pro Funktion gibt es in V1 nicht; die Schranke prüft Typen über den Handler.

### Seiteneffekte

| Klasse | Ausführung | Bei Wiederholung der Phase |
| --- | --- | --- |
| `read`, `compute` | direkt | aus dem Cache (`pack_calls`) |
| `write` (eigene Tabellen) | in der Phasen-Transaktion | Transaktion lief nicht oder vollständig |
| `external` mit benötigtem Ergebnis | direkt, mit Idempotency Key | aus dem Cache, falls committet; sonst erneut mit demselben Key |
| `external` ohne benötigtes Ergebnis, `irreversible` als **Effect** (`Options.Effects`) | Absicht in der Phasen-Transaktion (Tabelle `outbox`), Zustellung danach durch `outbox_effect`; das Script erhält eine Quittung `{id, status: "queued"}` | Zeile existiert nur, wenn die Phase committet hat; at-least-once mit festem Key `agentID:seq:index`, der Empfänger dedupliziert |
| `irreversible` aus einem Host-Pack, kein Effect | direkt im Handler | at-least-once: Ein Absturz zwischen Handler und Commit führt ihn erneut aus (Warnung, einmal pro Funktion) |

Der Cache-Eintrag der Quittung wird erst mit der Phase geschrieben
(`Phase.DeferPuts`); sonst überlebte er einen Rollback, die Wiederholung bekäme
die Quittung aus dem Cache, und die Absicht ginge verloren. Der Sweep reiht
Zeilen neu ein, deren Job verloren ging. Macht ein Script bei der Wiederholung
an der Stelle eines committeten Effects einen anderen Call, scheitert der Agent.
Ein harter Kill bricht wartende Zustellungen ab, kann aber eine laufende nicht
zurückholen.

---

## 8. Sicherheit

Das Threat Model aus V1 gilt unverändert. Der Code stammt vom Agent, ist aber
über seine Eingaben steuerbar. Das größte Risiko ist Datenabfluss durch Prompt
Injection. Was sich ändert:

- **Die Schranke ist zentral.** Ein Pack kann die Policy nicht mehr vergessen.
  Damit ist [ADR-0008](../adr/0008-sandbox-is-the-trust-boundary.md) wörtlich
  erfüllt.
- **Grants sind strukturiert** (Funktion plus Hash der Argumente) statt an den
  Text der Rückfrage gebunden wie heute in `agentloopsql/grants.go`. Ein Grant
  gilt genau einmal; der freigegebene Call selbst besteht jede Wiederholung
  seines Scripts über `Call.Resolved()`. Ausnahme: Grant-Namen, deren
  Funktionen alle `external` sind (Hosts).
- **`eval` und `Function` fehlen zur Laufzeit**; der AST-Check kommt
  zusätzlich.
- Ein Testkorpus mit Injection-Versuchen (`workflow/corpus_test.go`,
  `workflow/testdata/injection/`, dazu `ext/pack_corpus_test.go`) läuft in der
  CI gegen die Engine-Policy.
- **Rollen statt eines gemeinsamen Tokens:** Das Tenant-Token ist Admin.
  Principals mit eigenem Token (nur der Hash wird gespeichert) lesen, streamen,
  entscheiden Freigaben und beantworten `ask()`; Start, Nachrichten, Pause,
  Resume, Kill und Definitionen sind für sie `403`.
- **Webhooks** sind mit HMAC signiert; der Standard-Client verbindet sich nicht
  mit Loopback, privaten oder Link-Local-Adressen und folgt keinen Redirects.

---

## 9. Datenmodell (Postgres)

| Tabelle | Wichtige Spalten | Zweck |
| --- | --- | --- |
| `tenants` | id, budget_cents, budget_period, policy jsonb | Mandant |
| `definitions` | id, tenant_id, version, model, system_prompt, packs[], limits jsonb, allow_irreversible[] | Vorlage |
| `agents` | id, tenant_id, definition_id, definition_version, status, epoch, run_id, budget_used_cents, waiting_reason, wake_at | Identität, Lebenszyklus; ersetzt `sessions` |
| `steps` | seq (identity), agent_id, run_id, kind, content, args jsonb, tokens, created_at | **Step-Log**, append-only; Quelle des Kontexts |
| `states` | agent_id, seq, state jsonb | Snapshot nach jedem Handeln |
| `pack_calls` | idem_key (PK), agent_id, script_seq, call_index, fn, class, args_hash, status, result jsonb/ref, cost_cents | Cache, Audit, Idempotenz |
| `grants` | agent_id, fn, args_hash, granted_by, used_at | Freigaben |
| `approvals` | id, agent_id, script_seq, fn, args, targets, status, decided_by, reason, expires_at | Anfragen an Menschen |
| `events` | id, agent_id, seq, type, payload | Betriebsereignisse (Budget, Statuswechsel); Grundlage für SSE |
| `blobs` | id, tenant_id, sha256, size, ref | Inhalte über 64 KB (**nicht ausgeliefert**) |
| `outbox` | id, agent_id, script_seq, call_index, name, args, idem_key (unique), status, attempts | Absicht eines Effects, mit der Phase committet (Phase 1.1) |
| `principals` | id, tenant_id, name, token_hash, roles[], revoked_at | Personen mit Rollen (Phase 1.1) |
| `webhooks`, `webhook_deliveries` | url, secret, events[]; je Event und Webhook eine Zeile mit Status und nächstem Versuch | Webhook-Queue (Phase 1.1) |

River-Jobs: `agent_phase`, `outbox_effect`, `approval_expire`, `agent_cleanup`.
Ein Timer ist ein `agent_phase` mit `ScheduledAt`.

Die Postgres-Stores implementieren `SessionStore` und `StepStore` des Core und
bestehen `agentlooptest.StepStoreContract` und `SessionStoreContract`. Die
Contract-Assertion entsteht vor der Implementierung.

---

## 10. Freigaben (Human-in-the-Loop)

1. Die Schranke erhält `Approve` und findet keinen Grant.
2. Die Phase endet mit Suspend `approval`. In derselben Transaktion entsteht
   ein `approvals`-Eintrag mit Funktion, Argumenten, Zielen, geschätzten Kosten,
   dem Script und der Begründung des Agents (letzter Denken-Text). Dazu kommen
   ein Agent-Status `waiting` und ein Job `approval_expire` (Standard 72 h).
3. Benachrichtigung (Webhook, UI). Wer entscheiden darf, steht in der
   Tenant-Policy (`approvers`: Funktionen oder Klassen auf Rollen; erste
   passende Regel, ohne Treffer die Rolle `approver`). Fehlt die Rolle,
   antwortet die API mit `403` und die Freigabe bleibt offen. Betragsgrenzen
   und Vier-Augen sind nicht umgesetzt.
4. Entscheidung per API, in einer Transaktion:
   - **Genehmigt:** Grant speichern, Fortsetzung wie in Abschnitt 5. Das
     gespeicherte Script läuft erneut; Calls vor dem Suspend kommen aus dem
     Cache, der freigegebene läuft mit Grant.
   - **Abgelehnt oder abgelaufen:** Fortsetzung mit Begründung; das Modell denkt
     neu.

Ändert das Modell die Argumente, passt der Hash nicht, und es braucht eine neue
Freigabe.

---

## 11. Control Plane

Wie in V1, mit diesen Änderungen:

| Methode | Pfad | Wirkung |
| --- | --- | --- |
| `POST` | `/agents/{id}/input` | Antwort auf ein `ask()` (Agent im Status `waiting`, Grund `input`) |
| `GET` | `/agents/{id}/steps?after=seq` | Step-Log; ersetzt `/states/{round}` |
| `GET` | `/agents/{id}/stream` | SSE im Event-Format von `agentrun`, gespeist aus `LISTEN/NOTIFY` |
| `POST` | `/agents/{id}/replay?seq=` | Einen Step lokal noch einmal ausführen, mit Pack-Calls aus `pack_calls` (**nicht ausgeliefert**) |
| `POST/GET/DELETE` | `/webhooks` | signierte Webhooks je Tenant, nur Admin (ausgeliefert, Phase 1.1) |

Pause, Resume, Kill (weich und hart), Kill pro Tenant, Freigaben und
versionierte Definitionen bleiben wie in V1. Für einen harten Kill führt der
Worker eine Registry `agent_id → cancel` und bricht den Context ab; das
`sandbox` unterbricht goja daraufhin heute schon.

Ausgeliefert ist die Rollenprüfung: Admin (Tenant-Token) und Principals mit
Rollen, siehe Abschnitt 0. `POST /agents/{id}/messages` ist nur für den Admin.

`agentloop serve` bleibt die kleine Variante: ein Tenant, SQLite, ohne Postgres.
Beide sprechen dasselbe Event-Format.

---

## 12. Budgets, Fairness, Observability

- **Budget** pro Agent, Tenant und global, geprüft vor jedem Denken und vor
  jedem kostenpflichtigen Pack-Call. Die Kosten kommen aus dem LLM-Gateway,
  einem Decorator um `llm.Client` mit Token-Bucket pro Provider und
  Fallback-Modell.
- **Fairness** ergibt sich zum großen Teil aus dem Phasen-Modell: Jobs sind
  kurz, Agents wechseln sich ab. Dazu kommen Queues pro Tarif und ein Limiter
  für gleichzeitige Phasen pro Tenant (Snooze bei Überschreitung).
- **Traces** (ausgeliefert, `Options.TracerProvider`): ein Trace pro
  Aktivierung, die ID steht in `agents.trace_id`, damit jeder Prozess denselben
  Trace fortsetzt. Ein Span `workflow.phase` pro Phase, darunter die Spans des
  Core (`agentloop.*`), `workflow.pack_call` pro Call aus der Schranke und
  `workflow.commit`; Zustellungen (`workflow.effect_deliver`,
  `workflow.webhook_deliver`) haben eigene Spans. Fehler und Ziele laufen durch
  den `Redactor`, Argumente und Ergebnisse sind nie Attribute.
- **Replay** ist eine direkte Folge von „Kontext = f(Steps, State)“: Steps bis
  `seq` laden, die Phase ausführen, Pack-Calls aus `pack_calls` liefern.
- **Evals:** `eval` und `bench` laufen gegen `Loop.Run`, also denselben
  Codepfad wie die Engine. Neu ist ein Bench-Schritt mit Suspend und
  Fortsetzung.

---

## 13. Betrieb

Wie in V1: eine Binary mit den Rollen `server` und `worker`, lokal in einem
Prozess. Postgres ist die einzige Quelle der Wahrheit. Bei einem Deploy werden
keine neuen Jobs angenommen, laufende Phasen enden bis zum Timeout, danach
vergibt River sie neu; das Phasen-Modell hält diese Wartezeit kurz.

---

## 14. Roadmap

| Phase | Inhalt | Ergebnis |
| --- | --- | --- |
| **0 – Core-Umbau** (**erledigt**, PR #39–#45 und #46) | Step-Log mit `seq`; Korrekturen als Steps; `Loop.Step` und `Run` als Treiber; State aus dem `SessionStore`; Schranke mit Klassen; Policy mit drei Ergebnissen; Suspend; `ScriptCheck`; `Date.now`/`Math.random` festhalten; alle Packs umgestellt | CLI, `serve` und `eval` laufen auf dem neuen Core, Bench-Ergebnisse unverändert |
| **1 – Engine-Kern** (**erledigt**, PR #48–#56) | `workflow/`: Postgres-Stores (Contract zuerst), `agent_phase`-Worker mit einer Transaktion pro Phase, Lifecycle, Epoch, Freigaben, Timer, Kill, Budget, API, SSE | ein Agent wartet drei Tage auf eine Freigabe und arbeitet danach korrekt weiter |
| **1.1 – Härtung** (**erledigt**, PR #58–#69, [Bericht](bericht-phase-1-1.md)) | Outbox (`Options.Effects`), Taint-Heuristik (`FuncSpec.Untrusted`), einmalige Grants, AST-Check, Principals mit Rollen, Webhooks, Absturzschutz und Speicher-Watchdog, Worker als eigener Dienst, Trace pro Aktivierung, Injection-Korpus in CI (Abweichungen: Abschnitt 0) | mehrere Kunden auf einer Instanz |
| **2 – Isolation** | zweiter Executor hinter `SandboxBuilder` (QJS/wazero oder wasmtime) mit Speicherlimit; Sobek-Entscheidung nach Abschnitt 6 | nicht vertrauenswürdige Tenants |
| **3 – Skalierung** | NATS für Events, River Pro für Fairness, falls nötig | `LISTEN/NOTIFY` trägt nicht mehr |

Phase 0 ist ausgeliefert: #39 (`Seq`, State über Runs), #40 (`Loop.Step`),
#41 (Schranke), #42 (`ScriptCheck`, `eval`/`Function` zu), #43 (Uhr und Zufall
pro Step), #44 und #45 (Suspend im Sandbox und im Loop), #46 (CLI auf dem
Suspend-Pfad, Docs, ADRs 0020–0023). Das Prüfkriterium unten wurde nicht
erneut als Bench-Lauf gemessen; die Goldens des Prompts sind unverändert.

Phase 1.1 ist ausgeliefert (#58–#69). **Bewusst
zurückgestellt:** Nachrichten mitten in einem Lauf (braucht einen Step im
Prompt des Core und einen Bench-Lauf), `FuncSpec.Replayed`, Betragsgrenzen und
Vier-Augen-Freigabe, ein Prozess pro Script mit cgroup pro Phase (Phase 2),
`blobs`, `/replay`, Aufbewahrung und Aufräumen, Queues pro Tarif, Token-Bucket
pro Provider.

Phase 0 ist unabhängig von der Engine wertvoll. Sie räumt zwei bekannte Fallen
weg (die Wiederholung von `StepIndex` und eine Policy, die jeder Pack selbst
aufrufen muss) und macht `ask()` auf allen Oberflächen gleich.

**Prüfkriterium für Phase 0:** Die Bench-Läufe aus
[`docs/bench/`](../bench/) liefern dieselben Ergebnisse wie vorher. Der Umbau
ändert die Struktur des Loops, nicht das, was das Modell sieht.

---

## 15. Entscheidungen, die als ADR festzuhalten sind

| ADR | Inhalt | Ersetzt oder berührt |
| --- | --- | --- |
| 0020 | Workflow-Engine als eigenes Modul neben dem Core | berührt 0002, 0003, 0009, 0019 |
| 0021 | Der Loop als Zustandsmaschine; Phase als wiederholbare Einheit; Kontext = f(Steps, State) | berührt 0006, 0010, 0012 |
| 0022 | Zentrale Schranke für Pack-Calls mit Klassen; Policy mit drei Ergebnissen; strukturierte Grants | ersetzt Teile von 0008 |
| 0023 | Suspend als einziger Mechanismus für Warten | berührt 0007 |
| 0024 | Outbox für Effects: zugestellt genau dann, wenn die Phase committet hat | berührt 0023 |

## 16. Offene Fragen

| # | Frage | Empfehlung |
| --- | --- | --- |
| 1 | Läuft Denken und Handeln in einem Job oder in zwei? | ein Job, mehrere Phasen, Commit nach jeder |
| 2 | Wird ein abgelehntes Script als Ganzes verworfen oder bis zum Suspend akzeptiert? | verworfen; die Calls davor stehen im Cache, falls das Modell sie wieder braucht |
| 3 | Wie lange gilt ein Cache-Eintrag in `pack_calls` für `read`? | nur innerhalb desselben Script-Steps; ein neues Script liest frisch |
| 4 | Welcher LLM-Provider ist Standard, welcher Fallback? | offen |
| 5 | Aufbewahrung von Prompts und Steps | abhängig von Datenschutz und Verträgen |
| 6 | Wer darf Freigaben erteilen, mit welchen Betragsgrenzen? | Rollenmodell in der Tenant-Policy; Rollen ausgeliefert, Betragsgrenzen offen |
