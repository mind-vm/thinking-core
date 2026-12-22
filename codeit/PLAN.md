# codeit — Plan

Stand: 2026-12-22 · Status: Phase 1 bis 7 gebaut

## 1. Ziel

`codeit` ist ein Coding-Assistent im Terminal, gebaut auf `thinking-core`.
Er läuft **in einem normalen Terminal und als Agent in herdr**. Das Modell
arbeitet wie überall in der Engine: Es schreibt pro Turn ein
JavaScript-Skript, das Dateien liest, editiert und Befehle ausführt. `codeit`
macht diese Arbeit sichtbar und steuerbar. Man sieht live, welches Skript
läuft und welche Funktionen es aufruft, prüft Änderungen, bevor sie
passieren, und behält Kosten und Kontext im Blick.

Vorbild sind die üblichen Coding-Agenten (Claude Code, Codex, opencode).
Der Unterschied liegt im Kern: Code statt Tool-Calls, ein Gate vor jedem
Aufruf, Simulation und Replay aus der Engine.

## 2. Anforderungen

Legende: **M** = MVP · **V** = bald danach · **S** = später

### Laufzeit & Umgebung
| | Anforderung |
|---|---|
| M | Vollbild-TUI im Terminal (Bubble Tea v2) |
| M | Läuft als Agent in einem **herdr**-Pane: meldet seinen Zustand (`working`, `blocked` bei offener Freigabe, `idle`) über den herdr-Socket, damit herdr ihn wie Claude oder Codex anzeigt |
| V | herdr-Benachrichtigung (`notification.show`), wenn eine Freigabe wartet oder ein Run fertig ist |
| V | Headless-Modus `codeit run "…"` für Skripte (nutzt die gleiche Agent-Schicht, Ausgabe wie `agentloop --json`) |

### Stream: sehen, was der Agent tut
| | Anforderung |
|---|---|
| M | Live-Verlauf: Nutzer-Nachricht → Skript des Modells (JS, mit Highlighting) → jeder Gate-Aufruf als Zeile (`readFile`, `editFile`, `exec`, `fetch`, …) mit Status (läuft / ok / Fehler / abgelehnt) → `log()`-Ausgaben → Ergebnis → Antwort |
| M | Streaming der Modellausgabe, solange sie entsteht |
| M | Skripte und Ergebnisse einklappbar; Antwort als gerendertes Markdown |
| V | Anzeige für Hintergrundarbeit: Kompaktierung, Budget-Kürzung, Retries, wartende Freigaben, laufende Subagents |
| V | Suche im Verlauf, Kopieren eines Blocks |

### Dateien, Dokumente, Browser
| | Anforderung |
|---|---|
| M | Dateibaum des Workspace (aus- und einklappbar, `.gitignore` beachten) |
| M | Datei-Vorschau mit Syntax-Highlighting (chroma) |
| M | Markdown-Vorschau gerendert (glamour), z. B. für README, PLAN, ADRs |
| M | Markierung, welche Dateien der Agent in dieser Session gelesen oder geändert hat; Diff gegen den Stand bei Session-Start |
| M | URLs im Verlauf als anklickbare Links (OSC 8) und per Taste im Standardbrowser öffnen (`open` / `xdg-open`) |
| V | `@datei` im Eingabefeld: Datei als Kontext anhängen, mit Autovervollständigung |
| S | Bilder einfügen (Screenshot) für Vision-Modelle |

### Git, Workstreams, Worktrees
| | Anforderung |
|---|---|
| M | Git-Status in der Statuszeile (Branch, geänderte Dateien) |
| M | `/diff`: alle Änderungen der Session bzw. `git diff` |
| V | **Workstreams**: mehrere parallele Arbeitsstränge, jeder mit eigener Session, eigenem Loop und eigenem Git-Worktree. Wechsel per Tab oder Seitenleiste |
| V | Worktree anlegen und entfernen aus der App (`git worktree`); in herdr optional über `herdr worktree create`, dann bekommt jeder Strang sein eigenes Pane |
| V | Commit aus der App (Nachricht vom Agent vorgeschlagen, Freigabe nötig) |
| S | PR öffnen (`gh`), CI-Status anzeigen |

### Freigaben & Sicherheit
| | Anforderung |
|---|---|
| M | Freigabe-Dialog mit Vorschau: farbiger Diff bei `writeFile`/`editFile`, voller Befehl bei `exec`, Ziel-Domain bei `fetch` |
| M | Antworten: **einmal**, **immer für dieses Ziel** (Datei, Befehl, Domain), **ablehnen mit Begründung** (geht als Fehlertext ans Modell) |
| M | Modi umschaltbar: `ask` (Standard), `auto-edit` (Dateien automatisch, Befehle fragen), `auto` (alles automatisch), `plan` (nur lesen, keine Writes) |
| V | Allowlist für Befehle und Domains in der Konfiguration (`go test`, `git status`, …) |
| S | **Classifier** für Auto-Modus: eine `sandbox.Policy`, die bei `Approve` ein kleines Modell fragt („harmlos / fragen / ablehnen“), mit festen Regeln davor (nie `rm -rf`, nie außerhalb des Repos pushen) |

### Erweiterbarkeit: Hooks, Kommandos, Skills
| | Anforderung |
|---|---|
| M | **Projekt-Anweisungen**: `AGENTS.md` (und `CLAUDE.md` als Alias), global und im Projekt |
| M | **Skills**: ein Skill ist ein **JS-Modul mit Doku**: `SKILL.md` (Beschreibung + Anleitung) und optional `index.js`, das das Modell mit `require('name')` lädt. Reine Doku-Skills (nur `SKILL.md`) gehen weiter. Kompatibel lesbar: `.claude/skills/`, `.agents/skills/` |
| M | **Slash-Kommandos**: eingebaute (`/new`, `/model`, `/mode`, `/diff`, `/undo`, `/sessions`, `/usage`, `/help`) und eigene. Ein eigenes Kommando ist **Text** (`commands/x.md`, Prompt-Vorlage mit `$ARGUMENTS`) oder eine **JS-Funktion** (`commands/x.js`), die im Sandbox läuft, über das Gate Dinge tut und optional einen Prompt zurückgibt. Kompatibel lesbar: `.claude/commands/` |
| V | **Hooks** zu Ereignissen `SessionStart`, `UserPromptSubmit`, `PreCall` (vor einem Gate-Aufruf; kann ablehnen), `PostCall`, `Stop`. Als **JS-Funktion** aus einem Paket oder als Shell-Befehl (JSON auf stdin, Antwort per Exit-Code/JSON) |
| V | **MCP-Server** einbinden (gibt es im Core schon über `ext/mcp`) |

### Pakete, Plugins, Marktplätze (Details in Abschnitt 5)
| | Anforderung |
|---|---|
| V | **Paket** = Verzeichnis mit `package.json`: Skills (JS-Modul + Doku), Kommandos (Text oder JS-Funktion), Hooks (JS-Funktionen), optional MCP-Server-Einträge |
| V | Pakete lokal einbinden (Projekt `.codeit/packages/`, global `~/.codeit/packages/`) |
| V | **Marktplatz** = Git-Repository mit einem Index (`marketplace.json`); `/marketplace add <git-url>`, `/install <paket>`, `/update`, `/uninstall` |
| V | Installation auf Commit-SHA gepinnt, mit Vertrauensabfrage und Lockfile |
| S | Eigenen Marktplatz veröffentlichen (Template-Repo, Validierung per `codeit package check`) |

### Modelle, Kosten, Usage
| | Anforderung |
|---|---|
| M | Modell wechseln während der Session (`/model`), mehrere Provider konfigurierbar (OpenAI-Wire: Melious, OpenRouter, OpenAI, lokal) |
| M | Usage pro Turn und pro Session: **Tokens in, out, cached**, dazu Reasoning-Tokens |
| M | Kontext-Anzeige: belegt / Fenster (z. B. `42k / 128k`) |
| V | Kosten in EUR/USD aus einer Preistabelle pro Modell; Budget pro Session mit Warnung und harter Grenze |
| V | Usage über Sessions hinweg (`/usage`: heute, Woche, pro Modell) |

### Tracing & Logs
| | Anforderung |
|---|---|
| M | **Jeder Aufruf wird dauerhaft protokolliert**, damit man Läufe später untersuchen kann: jeder LLM-Request (Modell, Parameter, vollständige Messages), jede Rohantwort (Inhalt, Reasoning, Finish-Reason, Usage inkl. cached, Latenz), jede Adapter-Umschreibung (vorher/nachher), jeder Gate-Aufruf (Name, Argumente, Policy-Entscheidung, Freigabe, Ergebnis, Dauer), jedes Loop-Event |
| M | Format: JSONL, eine Datei pro Session, `~/.codeit/traces/<jahr-monat>/<session>.jsonl`; jede Zeile mit Zeitstempel, Session, Workstream, Run, Turn, Seq |
| M | Geheimnisse raus, bevor geschrieben wird (`redact.Redactor` des Cores: API-Keys, Werte aus `secret()`); `Sensitive`-Funktionen nur mit Metadaten |
| V | `codeit trace ls / show <session> / grep <muster>`, und in der TUI eine Trace-Ansicht pro Turn („was hat das Modell genau gesehen und geantwortet?“) |
| V | Auswertung über die Zeit: Erfolgsquote, Korrekturen, Adapter-Treffer, Tokens pro Modell (`codeit trace stats`); Grundlage, um Modelle und Adapter zu vergleichen |
| V | Aufbewahrung konfigurierbar (z. B. 90 Tage), Export eines Traces als Testfall (Replay gegen gescripteten Endpoint) |
| S | Optional OTLP-Export der vorhandenen OpenTelemetry-Spans (`Config.TracerProvider`) an ein Backend (Jaeger, Grafana Tempo) |

### Sessions & Verlauf
| | Anforderung |
|---|---|
| M | Sessions dauerhaft (SQLite), fortsetzen (`--continue`, `/sessions`) |
| M | Laufenden Run abbrechen (Esc), dem Agent eine Nachricht nachschieben |
| V | `/undo`: letzte Dateiänderung(en) zurück, auf Basis von Snapshots vor jedem Write |
| V | Checkpoints: Stand der Dateien pro Turn, zurückspulen |

### Subagents
| | Anforderung |
|---|---|
| S | Das Modell kann aus dem Skript Subagents starten (`agent.run({task, tools})`), z. B. für Recherche im Code oder parallele Prüfungen. Jeder ist ein eigener Loop mit eigener Session und eingeschränkten Fähigkeiten; im Verlauf als eingerückter, einklappbarer Strang; Usage wird dem Eltern-Run zugerechnet |

## 3. Abgrenzung im Repo

| | `cmd/agentloop` | `codeit/` | `workflow/` |
|---|---|---|---|
| Zweck | generische Engine-CLI, skriptbar | interaktiver Coding-Assistent | Prozess-Engine |
| Modul | Root | **eigenes Go-Modul** | eigenes Go-Modul |
| UI | stderr-Stream / REPL | Bubble Tea v2 TUI (+ headless) | HTTP/MCP |

`codeit` ist ein eigenes Modul (`github.com/mind-vm/thinking-core/codeit`),
damit die Charm-Abhängigkeiten nicht im Core landen. Lokal baut es per
`go.work` gegen den Core im Repo. `cmd/agentloop` bleibt die Schnittstelle
für Skripte und Programme.

## 4. Was der Core schon hergibt (geprüft)

| Bedarf | Im Core | Folge für codeit |
|---|---|---|
| Diff-Vorschau bei Freigabe | `Approvals.RequestApproval(ctx, c Call, …)` bekommt `Name`, `Args`, `Targets` | codeit berechnet den Diff selbst, **keine Core-Änderung** |
| Blockierende Freigabe | `serve` macht es so; `Sandbox.Request` hält die Skript-Uhr an | eigenes `Approvals`, wartet auf die TUI |
| Stream | `RunRequest.OnEvent`: `execute_js`, `execute_js_result`, `sandbox_event` (`call`, `file_read`, `file_write`, `exec`, `log`, `fetch`), `response_chunk`, `compacted`, `budget_trimmed`, `warning`, `error` | reicht für den Live-Verlauf |
| Dateien, Befehle | `ext.WorkspacePack` (über `os.Root` eingesperrt), `ext.ExecPack` | übernehmen; `BeforeWrite` liefert die Snapshots für `/undo` |
| Anweisungen, Skills | `projectctx.Loader`, `skills.Loader` mit `Dir` und `GlobalDir` | Claude-kompatible Pfade per Konfiguration |
| Freigabe-Modi, Classifier | `sandbox.Policy` ist ein Seam | Modi und Classifier als Policy-Implementierungen in codeit |
| Hooks `PreCall` | `Policy` (ablehnen/erlauben) | als Policy-Decorator |
| Hooks `PostCall` | `GateConfig.Observer` | **zu prüfen**, ob der Loop den Observer schon selbst belegt (Replay-Cache) |
| Usage in/out/cached | `llm.CompletionResponse` hat `CachedTokens`, `ReasoningTokens`; `agentloop.TokenUsage` nur `Prompt`/`Completion` | codeit wickelt den `llm.Client` ein und zählt selbst; das ermöglicht auch Modellwechsel pro Run. Später evtl. `Cached` in `TokenUsage` aufnehmen |
| Sessions, Grants | `agentloopsql` | übernehmen |
| MCP | `ext/mcp` | übernehmen (eigenes Modul, ist ok als Abhängigkeit) |
| JS-Module für Skills/Pakete | `require(name)` (CommonJS, gegated, pro Session gecacht), `Sandbox.AddSkillCode`, `sandbox.SkillPack` | Grundlage für Pakete; `skills` muss `index.js` neben `SKILL.md` laden (kleine Core-Erweiterung) |
| Subagents | nichts Fertiges | eigenes Pack in codeit (Phase S) |

Bereits gefixt auf Branch `codeit` (Core, `llm`): Fehler-Frames im SSE-Stream
(HTTP 200 + `{"error":…}`, z. B. bei `insufficient_quota`) wurden als leerer
Turn gelesen. Ergebnis war die Meldung „model returned an empty response“.
Jetzt kommt `*llm.StreamError` mit Code und Meldung zurück, ohne zweiten Request.

End-to-End geprüft mit gescriptetem Endpoint: lesen → `go test` (rot) →
`editFile` → `go test` (grün) → `answer`. Die Mechanik trägt.

### herdr (geprüft, herdr Protokoll 22)

herdr kennt Agenten über ihren Pane. In einem herdr-Pane sind `HERDR_ENV=1`,
`HERDR_SOCKET_PATH` und `HERDR_PANE_ID` gesetzt. Über den Unix-Socket
(JSON pro Zeile) meldet ein Agent:

- `pane.report_agent`: Zustand `working` / `blocked` / `idle` (ein `done` gibt es
  im Schema nicht), beim Beenden `pane.release_agent`; siehe `RESEARCH-crush.md`
- `pane.report_agent_session`: Session-ID und Pfad (zum Wiederfinden)
- `notification.show`: Hinweis an den Nutzer

Claude und Codex machen das über Hook-Skripte. codeit kann es **direkt aus
dem Prozess** tun (ein kleines Paket `herdr/`, nur aktiv, wenn die Variablen
gesetzt sind). Das genaue Schema von `pane.report_agent` steht in
`herdr api schema --json`.

## 5. Architektur

```
codeit/
  go.mod, go.work
  agent/            Workstream = Session + Loop + Worktree; startet Runs,
                    übersetzt Events in eigene Nachrichten (ohne TUI)
    approvals.go    blockierendes Approvals + InputRequester → Kanal
    preview.go      Vorschau je Funktion (Diff, argv, Domain)
    policy.go       Modi ask/auto-edit/auto/plan; später Classifier
    usage.go        llm.Client-Wrapper: Tokens in/out/cached, Kosten, Modellwahl
    instructions.go Coding-Systemprompt
  diff/             Unified Line-Diff (Myers), ohne Abhängigkeit
  config/           .codeit/settings.json (Projekt) + ~/.codeit (global),
                    Provider, Modelle, Preise, Allowlists, Hooks
  ext/              Erweiterungen: commands (Slash aus Markdown), hooks
  herdr/            Zustandsmeldung an herdr über den Socket
  trace/            Trace-Recorder: llm.Client-Wrapper (Request/Rohantwort),
                    OnEvent (Loop- und call-Events), JSONL-Writer mit Redactor
  gitx/             Status, Diff, Worktrees (über git-Binary)
  tui/
    app.go          Root-Model, Layout, Fokus, Keymap
    stream.go       Live-Verlauf
    approval.go     Freigabe-Dialog
    files.go        Dateibaum + Vorschau
    workstreams.go  Seitenleiste/Tabs
    status.go       Statuszeile: Modell, Modus, Tokens, Kosten, Git
    render/         glamour, chroma, Diff-Farben, Links
  cmd/codeit/main.go
```

**Grenze:** `agent/` kennt keine TUI. Es spricht über einen Kanal mit
Nachrichten (`Event`, `ApprovalRequest`, `QuestionRequest`, `Usage`,
`Done`). Die TUI ist ein Verbraucher davon, der Headless-Modus ein zweiter,
ein Test-Harness ein dritter. Damit lässt sich alles außer der Darstellung
ohne Terminal testen.

### Ablauf einer Freigabe
1. Skript ruft `editFile("add.go", "a - b", "a + b")`.
2. Gate: `Validate` (Text genau einmal) → Policy (Modus) sagt `Approve`.
3. `agent.Approvals` baut die Vorschau, schickt `ApprovalRequest`, wartet
   über `Sandbox.Request`. herdr-Zustand wird `blocked`.
4. TUI zeigt den Dialog mit Diff: `y` einmal · `a` immer für diese Datei ·
   `n` ablehnen (mit optionaler Begründung).
5. Antwort → Handler schreibt → `file_write` → Dateibaum markiert die Datei,
   herdr-Zustand wieder `working`.

### Tracing

Was der Core schon liefert (geprüft): OpenTelemetry-Spans pro Run und Turn
(Struktur und Tokens, keine Inhalte), ein `call`-Event pro Gate-Aufruf
(Name, Klasse, Ziele, Entscheidung, Dauer, Bytes, Argumente und Ergebnis
gekürzt; leer bei `Sensitive`), und die Steps im Store. Was fehlt, ist ein
dauerhaftes Protokoll der **vollständigen Modell-Requests und -Antworten**.
Gerade das braucht man, um Fehlformen wie DSML zu finden. Den DeepSeek-Befund
hier musste ich per Debug-Ausgabe nachstellen.

codeit legt dafür drei Schichten um den Loop, alle ohne Core-Änderung:
1. **`llm.Client`-Wrapper** (außen): schreibt Request und Rohantwort, *vor* dem
   Adapter. Damit ist auch die Umschreibung nachvollziehbar.
2. **Adapter-Wrapper** (innen): schreibt `adapted: {from, to, family}`.
3. **`OnEvent`**: schreibt alle Loop- und Sandbox-Events, inklusive `call`.

Alle drei gehen an einen Writer pro Session (JSONL, gepuffert, `fsync` am
Ende jedes Turns), der jede Zeile vorher durch den `Redactor` schickt. Weil
Steps und Trace dieselbe Session-ID und `Seq` tragen, lässt sich ein Trace
neben die gespeicherten Steps legen.

Offene Punkte: Größe (volle Prompts pro Turn wiederholen den Verlauf, also
Messages per Hash deduplizieren und nur neue speichern) und ob die
`call`-Events für den Trace ungekürzt sein sollen (Option im Core:
`GateConfig`-Feld für die Kürzungsgrenze).

### Pakete, Plugins, Marktplätze

Für codeit ist alles, was man hinzufügen kann, **JavaScript in der
Sandbox**. Das ist der eigentliche Unterschied zu Claude-Code-Plugins: Ein
Paket bekommt keinen Zugriff auf den Rechner, sondern nur die Funktionen,
die das Gate ohnehin kontrolliert. Ein Paket, das eine Datei schreiben will,
löst dieselbe Freigabe aus wie das Modell selbst.

| Begriff | Für uns | Auf der Platte |
|---|---|---|
| **Skill** | JS-Modul + Doku. Doku erscheint als eine Katalogzeile im Prompt und ganz per `skillGet(name)`; Code per `require(name)` | `skills/<name>/SKILL.md` + optional `index.js` |
| **Kommando** | Text (Prompt-Vorlage) oder JS-Funktion `(args, ctx) => string \| void` | `commands/<name>.md` oder `.js` |
| **Hook** | JS-Funktion pro Ereignis; `PreCall` gibt `allow` / `ask` / `deny` + Grund zurück | `hooks.js` (exportiert `{ preCall, postCall, … }`) |
| **Paket (Plugin)** | Bündel aus Skills, Kommandos, Hooks, optional MCP-Einträgen, mit Name und Version | Verzeichnis mit `package.json` |
| **Marktplatz** | Git-Repository mit einem Index der Pakete, die es enthält oder auf die es verweist | `marketplace.json` im Repo-Root |

```
mein-paket/
  package.json        { "name": "go-tools", "version": "0.3.0",
                        "description": "…", "codeit": { "engine": ">=0.1" } }
  skills/
    gotest/SKILL.md   Doku: wann und wie benutzen
    gotest/index.js   module.exports = { run(pkg) { return exec(["go","test",pkg]) } }
  commands/
    review.md         "Prüfe den aktuellen Diff auf … $ARGUMENTS"
    test.js           module.exports = (args, ctx) => { const r = exec([...]); return r.code ? "Fix: " + r.stderr : null }
  hooks.js            module.exports = { preCall(call) { if (call.name === "exec" && call.targets[0].startsWith("rm ")) return { deny: "nie rm" } } }
```

**Installation:** `/marketplace add https://github.com/…/codeit-market` klont
den Index nach `~/.codeit/marketplaces/<name>/`. `/install go-tools` holt
das Paket (Git, **auf Commit-SHA gepinnt**) nach `~/.codeit/packages/`,
trägt es in `~/.codeit/packages.lock` ein und zeigt vorher, was es mitbringt
(Skills, Kommandos, Hooks). Projektpakete unter `.codeit/packages/` werden
mit dem Repo eingecheckt. `/update` zeigt den Diff zwischen alter und neuer
SHA vor dem Wechsel.

**Was zu klären ist:**
- Laden von `index.js` je Skill: Der Core kann JS-Module schon laden
  (`sandbox.AddSkillCode` + `require`, pro Aufruf gegated), aber das
  `skills`-Paket liest heute nur `SKILL.md`. Kleine Erweiterung im Core:
  `skills.Skill.Code`, und `Capabilities` registriert ihn. Gehört in den Core,
  weil es für jede Anwendung nützlich ist.
- Hooks im Gate: Ein `PreCall`-Hook läuft *während* eines Gate-Aufrufs.
  Er darf nicht im selben Sandbox-Lauf wie das Skript laufen (Reentranz).
  Er bekommt also eine eigene kleine Sandbox nur mit Lese-Fähigkeiten und
  einer Zeitgrenze.
- JS-Kommandos laufen als eigener Turn im Session-Sandbox, damit ihr
  Ergebnis wie jeder andere Schritt im Verlauf steht (Regel aus AGENTS.md:
  jede Nachricht im Prompt kommt aus einem Step).
- Namenskonflikte: `<paket>:<name>` als voller Name, kurzer Name, solange
  eindeutig.

### Layout (Entwurf)
```
┌ codeit · kimi-k2.7-code · ask · main +2 ──── in 12.4k (8.1k cached) out 1.2k · €0.004 ┐
│ Streams │ Verlauf                                   │ Dateien                         │
│ ● main  │ › Fix the failing test                    │ ▾ src/                          │
│ ○ fix-x │ ▸ script (6 Zeilen)                        │   ✎ add.go        +1 −1         │
│         │   readFile add.go ✓                       │   · add_test.go                 │
│         │   exec go test ./... ✓ exit 1             │ ─────────────────────────────── │
│         │   editFile add.go ✓ (freigegeben)         │ Vorschau / Diff / Markdown      │
│         │ ▸ result                                  │  func Add(a, b int) int {       │
│         │ Antwort (Markdown)                        │                                 │
├─────────┴───────────────────────────────────────────┴─────────────────────────────────┤
│ > Eingabe                                                                             │
│ enter senden · esc abbrechen · tab Fokus · ctrl+o Link öffnen · / Kommandos           │
└───────────────────────────────────────────────────────────────────────────────────────┘
```
Seitenleiste und Dateipanel sind ein- und ausblendbar; schmale Panes (herdr)
zeigen nur den Verlauf.

### Abhängigkeiten (Versionen geprüft, 2026-12-21)
`charm.land/bubbletea/v2` v2.4.1 · `charm.land/bubbles/v2` v2.2.2 ·
`charm.land/lipgloss/v2` v2.1.1 · `charm.land/glamour/v2` v2.1.0 ·
`github.com/alecthomas/chroma/v2` v2.27.0

## 6. Phasen

Jede Phase ist ein PR. Jede endet mit `gofmt`, `go vet`, `go test -race` im
Modul und einem End-to-End-Lauf gegen einen gescripteten SSE-Endpoint; für
die TUI per `teatest`.

| Phase | Inhalt | Ergebnis |
|---|---|---|
| 0 | Core-Fix `llm.StreamError` (fertig), Modul-Gerüst, dieser Plan | — |
| 1 ✓ | `agent/` ohne TUI: Loop, Kanal-Protokoll, blockierende Approvals, Modi, Usage-Wrapper; `config/` mit Providern; **`trace/` von Anfang an** (JSONL pro Session); Sessions in SQLite und `--continue` (aus Phase 6 vorgezogen) | Headless `codeit run` funktioniert, jeder Lauf ist nachlesbar |
| 2 ✓ | `diff/` + `preview.go`; Tabellentests mit festen Erwartungen | Freigaben mit Diff (headless sichtbar) |
| 3 ✓ | TUI-Grundgerüst: Verlauf live, Eingabe, Statuszeile mit Tokens, Freigabe-Dialog, `ask()`-Fragen, Abbrechen | **erstmals benutzbar** |
| 4 ✓ | Rendering: glamour, chroma, Einklappen, Links/Browser, Theme | |
| 5 ✓ | Dateibaum, Datei-/Markdown-Vorschau, Session-Diff, `@datei` | |
| 6 ✓ | Sessions (SQLite), `/sessions`, `--continue`, `/undo`, `/model` | |
| 7 ✓ | herdr-Integration (Zustand, Session, Benachrichtigungen) | läuft sauber in herdr |
| 8 | Erweiterbarkeit: Skills mit `index.js` (Core), Kommandos als Text und JS, Hooks (JS + Shell), MCP, Claude-kompatibles Lesen | |
| 8b | Pakete und Marktplätze: `package.json`, lokale Pakete, `/marketplace add`, `/install`, Lockfile mit SHA, `/update` mit Diff | |
| 9 | Git & Workstreams: Status, Worktrees, mehrere Streams, Commit | |
| 10 | Kosten: Preistabelle, Budget, `/usage` über Sessions | |
| 11 | Classifier für Auto-Modus | |
| 12 | Subagents | |

Reihenfolge 7–12 ist verhandelbar; herdr früh, wenn du codeit dort
täglich nutzen willst.

## 7. Entscheidungen (2026-12-22)

1. **Name und Datenbank:** Binary `codeit`, eigene DB `~/.codeit/sessions.db`.
   Die Session-ID beginnt mit einem Kürzel des Workspace, damit `--continue`
   nie die Session eines anderen Projekts fortsetzt.
2. **Claude-Kompatibilität:** `CLAUDE.md` wird gelesen, wenn ein Projekt keine
   `AGENTS.md` hat. `.claude/skills/` und `.claude/commands/` kommen in Phase 8,
   weil ihre Texte Werkzeuge von Claude Code nennen, die es hier nicht gibt.
3. **„Nur einmal erlauben“:** geht ohne neuen Seam. `agent.person` ist
   Freigabe und Grant-Speicher zugleich und merkt sich ein Ja nur bei „immer“.
   Im Core kam nur `sandbox.DeclinedError` dazu, für ein Nein mit Begründung.
4. **Provider:** Melious (Abschnitt 8).
5. **Workstreams:** ein Prozess pro Worktree, herdr stellt sie nebeneinander.
   Tabs in einem Prozess nur, wenn das nicht reicht. Die Seitenleiste „Streams“
   entfällt damit vorerst.
6. **`workflow/` auslagern:** nicht Teil von codeit, bleibt vorerst im Repo.

Beim Bauen entschieden:

- **Ein kurzer eigener Prompt-Teil, weil er gemessen ist:** Umgebung und „viele
  Stellen in einem Script lesen“. An drei echten Fehlern dieses Repos braucht GLM
  damit 56 statt 93 Aufrufe (`docs/bench/05-real-bugs.md`). Jeder weitere Satz
  muss sich genauso beweisen. Das Limit steht jetzt bei 120 statt 50 Aufrufen.
- **Der Agent wird gefragt, wo er steht**, wenn 15 Scripts hintereinander nur gelesen
  haben. Das Modell merkt Stillstand nicht selbst, und ein weiterer Satz im Prompt
  half nicht; die Frage muss von außen kommen, als eigene Nachricht
  (`docs/bench/07-check-in.md`).
- **Das Modell führt Notizen** mit `note()`, weil es seine früheren Überlegungen sonst
  nicht wiedersieht. Die Funktion allein wird nicht benutzt, erst Rolle und Grund im
  Prompt bewirken es (`docs/bench/08-notes.md`). `plan()` blieb draußen: ungenutzt.
- **Projekt-Einstellungen dürfen nur das Modell wählen.** `.codeit/settings.json`
  kommt mit dem Checkout. Ein Provider darin könnte den Schlüssel umleiten, ein
  Modus oder erlaubter Befehl fremden Code ohne Freigabe starten.
- **`auto` fragt bei einer festen Liste weiter** (`rm -r`, `sudo`, Shells,
  `git push`, `reset --hard`, …). Das fängt schlechte Einfälle ab, keine Angriffe.
- **Trace = Tape + Events.** Die Modellaufrufe liegen als `llm/tape` vor und sind
  ohne Provider abspielbar. Der Verlauf steht dadurch in jedem Aufruf erneut;
  das kostet Platz, Deduplizieren kommt erst, wenn es stört.

Zur TUI (Phase 3):

- **Ein Bubble-Tea-Model**, Verlauf und Dialoge sind normale Structs. Der
  Verlauf hält die Zeilen jedes Eintrags vor und zeichnet nur Neues neu.
- **Ein Dialog hört erst zu, wenn die Tastatur 0,5 s ruhig war.** Er öffnet sich
  oft mitten im Tippen, und das „y“ eines Satzes darf keinen Befehl freigeben.
- **`shift+tab` wechselt nie nach `auto`.** Das geht nur mit `/mode auto`.
- **Eine Nachricht während eines Laufs wartet** und geht danach raus. Beim
  Abbrechen kommt sie zurück ins Eingabefeld.
- **Die 16 Terminalfarben** statt eigener Palette, damit helle und dunkle Themes
  stimmen.
- **Markdown erst, wenn die Antwort fertig ist.** Halbe Tabellen und offene
  Codeblöcke würden beim Schreiben springen; gestreamt wird Klartext.
- **Gerendertes wird noch einmal gesäubert.** Markdown kann Zeichen per Nummer
  nennen (`&#27;`), eine Prüfung nur vor dem Rendern reicht also nicht.
- **Links öffnen nur aus einer Liste mit voller Adresse** (`ctrl+l`), und nur
  `http(s)`: Der Text eines Links kann etwas anderes sagen als sein Ziel.

Zu Dateien (Phase 5):

- **Die Liste kommt von `git ls-files`**, damit gilt `.gitignore` samt globaler
  Regeln. Ohne Git wird der Ordner durchlaufen, ohne versteckte Verzeichnisse.
- **`/diff` vergleicht mit dem Stand vor der ersten Änderung durch den Agent**,
  seit codeit läuft. Was ein Befehl ändert (`gofmt -w`), steht dort nicht; das
  zeigt Git.
- **`@datei` hängt keinen Inhalt an**, sondern nennt nur den Pfad. Das Modell
  muss die Datei vor einer Änderung ohnehin selbst lesen, der Text ginge sonst
  doppelt hinein.

Zu Sessions und `/undo` (Phase 6):

- **`/undo` nimmt eine Nachricht zurück**, nicht eine einzelne Änderung, und nur
  Dateien, die der Agent selbst geschrieben hat. Wirkungen von Befehlen bleiben.
- **Hat sich eine der Dateien seither geändert, passiert gar nichts.** Das ist
  die Arbeit von jemandem.
- **Das Modell erfährt davon** am Anfang der nächsten Nachricht. Im Verlauf stehen
  seine Änderungen noch, es würde sonst darauf aufbauen.
- `/new` und `/sessions` behalten Modell und Modus.

Zu herdr (Phase 7):

- **Der Zustand wird nach jeder Nachricht neu abgeleitet**, nicht an einzelnen
  Stellen gemeldet. So kann kein Weg durch das Programm ihn vergessen.
- **Keine eigenen Benachrichtigungen.** codeit meldet `blocked` samt Frage; ob und
  wie herdr darauf hinweist, stellt man dort ein.
- **`resume_argv`** nennt `codeit --session <id>`, damit herdr die Session nach
  einem eigenen Neustart wieder öffnen kann. Dafür muss `codeit` im `PATH` liegen.

## 8. Provider: Melious

Standard ist **Melious** (OpenAI-Wire, `https://api.melious.ai/v1`). Der
Schlüssel kommt aus `MELIOUS_API_KEY`. codeit liest ihn direkt; die
`OPENAI_*`-Variablen bleiben als Alternative für andere Provider.

- **Kontingent:** Modelle, die ein Konto nicht nutzen darf, lehnt der Anbieter
  mit `insufficient_quota` ab. codeit zeigt diesen Fehler im Klartext (dank
  `llm.StreamError`) und schlägt später ein anderes Modell vor.
- **Modelle für `/model`** (aus `GET /v1/models`, Stand 2026-12-21), für
  Coding relevant: `glm-5.3`, `glm-5.3-flash`, `deepseek-v4.1-flash`
  (`-1017`, `-1214`), `kimi-k2.7-code`, `kimi-k3.1-pro`,
  `qwen3-coder-next`, `qwen3.5-397b-a17b`, `qwen3.8-27b`, `gpt-oss-120b`,
  `mistral-small-4-119b-instruct`, `llama-3.3-70b-instruct`. codeit lädt
  die Liste beim Start live und filtert Embedding-, Bild- und Audio-Modelle
  heraus.
- **Reasoning:** Einige Modelle (z. B. `glm-5.3-flash`) liefern
  `reasoning_content`. Der Core liest das schon; codeit zeigt es
  eingeklappt als „denkt …“ im Verlauf und zählt die Tokens getrennt.
- **Kosten:** Tokens sind die Messgröße, die bei jedem Tarif stimmt. Eine
  Preistabelle in EUR kommt für Abrechnung pro Token dazu.
  `/usage` zeigt deshalb in erster Linie Tokens in/out/cached.

### Modellwahl: schnell vor groß (entschieden 2026-12-21)

Ein Coding-Agent macht viele kurze Turns (lesen, testen, editieren). Die
Latenz pro Turn bestimmt, wie sich die App anfühlt. Deshalb gilt:
**schnelle Modelle bevorzugen**, ein großes Modell nur auf Wunsch (`/model`).

- **Standard: `glm-5.3-flash`.** In der Eval 9/9 gelöst, Median 3 s pro
  Aufgabe.
- **Ausweichmodell: `deepseek-v4.1-flash`**, ebenfalls 3 s, aber erst mit
  Reply-Adapter verlässlich (6/9 → 9/9; mit `temperature=0` ebenfalls 9/9).
- `glm-5.3` brachte auf den Eval-Aufgaben keinen Vorteil bei doppelter
  Dauer. Es bleibt per `/model` wählbar.
- Die Statuszeile zeigt die Latenz des letzten Turns, damit ein langsamer
  Provider auffällt. Über die Traces lässt sich das über die Zeit
  vergleichen.

Messgrundlage und Tabelle: `codeit/REVIEW-thinking-core.md`, Abschnitt
„Messungen“.
