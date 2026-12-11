# Bericht: Phase 0 der Workflow-Engine — der Umbau des Core

Stand: 11.12.2026 · Grundlage: [Fachkonzept](fachkonzept.md), Abschnitt 14

## Ergebnis in einem Absatz

Phase 0 ist abgeschlossen. Der Core von thinking-core hat jetzt alles, was eine
Workflow-Engine aus ihm braucht:

- **Fortsetzbar:** Eine Run lässt sich Phase für Phase von jedem Prozess aus
  fortsetzen (`Loop.Step`).
- **Eine Prüfstelle:** Jeder Aufruf einer Host-Funktion läuft durch eine
  zentrale Prüfstelle mit Klassen und Freigaben.
- **Warten ohne Ressourcen:** Ein Script kann anhalten, ohne eine Goroutine zu
  belegen, etwa für eine Freigabe, eine Rückfrage oder einen Timer. Wird es
  danach wiederholt, laufen Aufrufe mit Seiteneffekten nicht doppelt, weil ihre
  Ergebnisse aus einem Cache kommen und Zeit und Zufall festgehalten sind.

Das Modell sieht dabei dieselben Prompts wie vorher: Eine Golden-Datei hält alle
LLM-Requests eines umfangreichen Laufs fest, und sie ist über alle acht PRs
byte-gleich geblieben.

## Was gemerged wurde

| PR | Inhalt | Umfang |
| --- | --- | --- |
| [#39](https://github.com/mind-vm/thinking-core/pull/39) | Fachkonzept; `Seq` statt `StepIndex`; State geht in die nächste Run über | +1395/−218 |
| [#40](https://github.com/mind-vm/thinking-core/pull/40) | `Loop.Step`: Run als Zustandsmaschine, Korrekturen als Steps, `RunID` | +2878/−590 |
| [#41](https://github.com/mind-vm/thinking-core/pull/41) | Zentrale Prüfstelle: `FuncSpec` mit Klasse, Policy mit drei Ergebnissen, strukturierte Grants | +3581/−2414 |
| [#42](https://github.com/mind-vm/thinking-core/pull/42) | `Config.ScriptCheck`; `eval` und `Function` im Sandbox abgeschaltet | +300/−1 |
| [#43](https://github.com/mind-vm/thinking-core/pull/43) | Zeit und Zufall pro Script-Step festgehalten; `Seq` an jedem Call | +328/−4 |
| [#44](https://github.com/mind-vm/thinking-core/pull/44) | Suspend im Sandbox, Antwort-Cache für Wiederholungen, `SleepPack` | +1295/−43 |
| [#45](https://github.com/mind-vm/thinking-core/pull/45) | Suspend im Loop: `OutcomeSuspended`, `Resume`, `Resolver`; Redaktion der Suspend-Steps | +1035/−27 |
| [#46](https://github.com/mind-vm/thinking-core/pull/46) | CLI auf dem Suspend-Pfad; Doku; ADRs 0020–0023 | +645/−12 |

Neue ADRs (alle *Exploring*):
- **0020:** Engine als eigenes Modul
- **0021:** Loop als Zustandsmaschine
- **0022:** eine Prüfstelle für Host-Aufrufe
- **0023:** Suspend als einziger Weg zu warten

## Fehler, die nebenbei behoben wurden

- **Compaction blendete die falschen Steps aus.** Ein Checkpoint merkte sich
  einen `StepIndex`, und der wiederholte sich, sobald eine Session länger als
  ihr Verlaufsfenster war.
- **`RunResult.Steps` zählte falsch.** Es zählte die geladenen Steps früherer
  Runs mit, statt nur die der eigenen Run.
- **Der State ging nach jeder Run verloren.** Der Store hatte ihn, aber keine
  neue Run las ihn zurück.
- **Ein geleerter State wurde nie gespeichert.** `{}` galt als „nichts zu
  speichern“.
- **Zwei Tests aus #44 waren flaky.** goja durchläuft Go-Maps in zufälliger
  Reihenfolge, die Tests verglichen aber JSON-Text. Sie vergleichen jetzt das
  geparste JSON.

## Wie gearbeitet wurde

- **Pläne mit Opus, Umsetzung mit Sonnet.** Die Opus-Pläne lagen als Dateien
  vor und wurden von mir mit Vorgaben ergänzt, bevor Sonnet in getrennten
  Worktrees umsetzte.
- **Jeder PR wurde von mir nachgeprüft.** Ich habe `gofmt`, `vet`,
  `test -race` und den Windows- bzw. Linux-Build selbst laufen lassen und den
  Kern-Code gelesen. Bei #42 kamen elf zusätzliche Ausbruchsversuche gegen den
  Function-Konstruktor dazu; alle wurden blockiert.
- **Jeder PR wurde Ende-zu-Ende getestet.** Die CLI lief gegen einen
  geskripteten OpenAI-Endpunkt. Wo es um Verhaltensgleichheit ging, wurden die
  Request-Bodies mit einem Binary aus `main` verglichen.
- **Zwei Nachbesserungen vor dem Merge:**
  - In #45 ließ der erste Entwurf die Payloads der Suspend-Steps am Redactor
    vorbei, sodass Freigabefragen Secrets unverschlüsselt im Trace hätten
    ablegen können.
  - Für #45 und #46 habe ich nach dem Review von #44 Vorgaben gemacht: Ein
    Suspend ohne `Seq` ist ein Fehler, beim Fortsetzen wird nicht auf den
    Funktionsnamen geprüft, und auch sensible Schreibaufrufe werden als erledigt
    vermerkt.

### Was schiefging

- **Merge auf roter CI.** PR #40 habe ich gemergt, obwohl die CI rot war. Ich
  hatte nur den Exit-Code von `gh pr checks --watch` geprüft, der auch bei
  Fehlern 0 ist. Ursache war ein Ausfall von Docker Hub (500/504), nicht der
  Code; die Go-Builds waren grün, und die Tests hatte ich lokal mit `-race`
  laufen lassen. Seitdem wird nur bei Status `CLEAN` gemergt, und die Regel
  steht im Gedächtnis.
- **Änderungen im falschen Worktree.** Ein Umsetzer hat per `sed` über ein
  Elternverzeichnis Dateien im Worktree des anderen Umsetzers geändert. Das fiel
  sofort auf und wurde zurückgenommen. Seitdem schreiben alle Aufträge vor, nur
  im eigenen Worktree zu arbeiten.

## Bewusste Abweichungen vom Fachkonzept

Festgehalten im [Fachkonzept](fachkonzept.md) und in den ADRs:

- **Eine abgelehnte Freigabe** ist ein Fehler, den das Script abfangen kann. Das
  Script bricht dabei nicht ab, und Scripts mit `try/catch` funktionieren
  weiter.
- **`sleep()` ist ein optionales `SleepPack`** und steht nicht im Core-Prompt.
  Das Protokoll bleibt minimal, Golden-Datei und Bench bewegen sich nicht. Die
  CLI registriert es nicht.
- **Obergrenzen sind im Core aus**, also 50 Aufrufe pro Script und 256 KB pro
  Ergebnis. Die Engine schaltet sie ein. Sonst würde ein Coding-Agent auf der
  CLI ab der 51. gelesenen Datei scheitern.

## Breaking Changes für Nutzer der Library

- **`StepStore`:** `StepStore.Append` gibt `(int64, error)` zurück.
  `RunStep.StepIndex` ist durch `Seq` ersetzt, dazu kommt `RunStep.RunID`.
- **Policy:** `sandbox.Policy.Decide` ersetzt `PolicyChecker`/`PolicyCheckResult`.
- **Packs:** Sie binden Funktionen über `FuncSpec` statt `Register`. Die
  `Approver`-Felder der ext-Packs entfallen, und die Policy-Namen für browser,
  require und MCP haben sich geändert.
- **Gespeicherte Daten:** Gespeicherte Freigaben (`session_grants`) wurden
  verworfen und müssen neu erteilt werden. Alte Compaction-Checkpoints werden
  einmal neu zusammengefasst.
- **Prompt:** `fetchWhitelist()` ist entfallen.

## Offene Punkte

1. **Bench nicht neu gemessen.** Das Prüfkriterium aus §14 („Bench-Ergebnisse
   unverändert“) ist nur indirekt belegt, über die unveränderte Golden-Datei und
   den geskripteten Bench-Test. Ein echter Bench-Lauf braucht API-Zugang zu den
   sechs Modellen und kostet Geld. Ich empfehle ihn vor einem Release.
2. **Noch kein Release.** Die Änderungen sind auf `main`, aber nicht getaggt. Ein
   Tag wäre ein neuer Minor-Stand mit Breaking Changes, und die
   Release-Regeln in der README (annotierte Tag-Nachricht als einzige
   Erklärung, nicht zurücknehmbar) verlangen eine Entscheidung von dir.
3. **Pack-interner Zustand bei Wiederholungen.** Kommt ein Aufruf in einem
   neuen Prozess aus dem Cache, läuft sein Handler nicht, und Zustand im Pack
   fehlt dann (etwa `requireRead` vor `editFile`). In der CLI spielt das keine
   Rolle, weil der Sandbox wiederverwendet wird. Die Engine braucht einen
   Hook `FuncSpec.Replayed`.
4. **Suspend über einen Prozessneustart** ist nur mit In-Memory-Stores getestet.
   Den echten Beleg liefert Phase 1 mit Postgres; ADR-0023 steht deshalb auf
   Confidence *Low*.
5. **Sobek** bleibt beobachtet, Kriterien in §6 des Fachkonzepts. Dass
   `async`-Generatoren in goja nicht kompilieren, ist durch einen Test
   abgesichert, damit ein Upgrade auffällt.

## Nächster Schritt: Phase 1

Phase 1 ist das Modul `workflow/` mit eigenem `go.mod`:

- **Postgres-Stores**, mit den Contract-Tests zuerst;
- **ein River-Worker** für `agent_phase`, eine Transaktion pro Phase;
- **Lebenszyklus mit Epoch;**
- **Freigaben über `SuspendingApprovals`;**
- **Timer über `SleepPack`;**
- **Kill, Budget, API und SSE.**

Der Core bietet dafür jetzt alle Andockstellen: `Loop.Step`, `StepRequest.Resume`,
`Config.CallCache` (hier kommt eine Postgres-Implementierung hin),
`GateConfig.MaxCalls`/`MaxResultBytes`, `Config.ScriptCheck` für den AST-Check
sowie `SuspendingApprovals` und `SuspendForInput`.
