# Review: thinking-core als Grundlage für Coding-Agenten

Stand: 2026-12-21 · Core v0.16.1 + Branch `codeit` · Grundlage: Code gelesen,
CLI und Library gegen gescripteten Endpoint und gegen Melious-Modelle
ausgeführt, Root-Tests (`go test ./...`, 18 Pakete grün)

## Urteil

**Gut geeignet, mit klaren und behebbaren Lücken.** Der Kern (Loop, Gate,
Sandbox, Workspace, Exec) trägt Coding-Aufgaben schon heute. Kleine offene
Modelle aus dem Melious-Plan lösen damit echte Fix-den-Test-Aufgaben in
wenigen Sekunden. Was fehlt, liegt fast vollständig in zwei Bereichen. Erstens
die **Ergonomie der Primitive** für Code: Ausgabe-Kappung, Zeilennummern,
Kontextzeilen, Laufzeitgrenzen. Zweitens die **Anwendungsschicht** (TUI, Git,
Sessions-UI), die nie das Ziel des Cores war. Keine der Lücken verlangt einen
Umbau.

Die größte Stärke ist das Sicherheitsmodell, die größte Schwäche im Moment
ein falscher Default in der CLI (`RequireScript` aus), der Fehlschläge als
Erfolg meldet.

## Was gut ist

### 1. Code statt Tool-Calls passt zu Coding
Ein Turn ist ein Skript. Lesen, Testen, Editieren und erneutes Testen passen in
einen einzigen Turn statt in vier Roundtrips. Im Demo-Lauf hat ein Skript
`readFile` + `exec(go test)` kombiniert, das nächste `editFile` + `exec(go test)`.
Bedingte Logik („wenn rot, dann stderr loggen“) läuft im Skript statt im
Modell. Der Benchmark (`docs/bench/04`) misst im Median **2 Turns und ~2,6k
Prompt-Tokens pro Aufgabe**, bei 115/120 richtigen Antworten über fünf Modelle.

### 2. Schlanker Prompt, Daten bleiben draußen
Der erste Turn eines Coding-Laufs kostet ~1.400 Prompt-Tokens, mit vollem
Workspace- und Exec-Interface. Große Daten (Dateiinhalte, Testausgaben) landen
im `state`-Objekt und werden nicht erneut in den Kontext serialisiert. Alte
Skripte werden aus dem Verlauf gekürzt. Für lange Coding-Sessions mit viel
Dateilesen ist das ein echter Vorteil gegenüber Tool-Call-Agenten, die jede
Datei im Verlauf mitschleppen.

### 3. Das Gate ist das richtige Sicherheitsmodell
Jede Host-Funktion läuft durch einen Weg: `Validate` → `Policy` → Mensch →
Handler (`TestEveryPackFunctionIsGated` erzwingt das). Für Coding heißt das:
- `editFile` scheitert **vor** der Freigabe, wenn der Suchtext nicht genau einmal
  vorkommt. Niemand gibt eine Änderung frei, die ohnehin falsch wäre.
- Der Workspace ist über `os.Root` eingesperrt (`..`, absolute Pfade, Symlinks
  nach außen werden vom Runtime abgewiesen), `.git` wird nie durchlaufen.
- `exec` hat keine Shell (argv-Array), eine Umgebung nach Allowlist (der
  API-Key des Agenten ist für Kindprozesse nicht sichtbar), einen Timeout, der
  die ganze Prozessgruppe beendet, und gekappte Ausgabe.
- Die Freigabe bekommt den ganzen `Call` (Name, Argumente, Ziel). Eine App
  kann damit Diff-Vorschauen bauen, ohne den Core zu ändern.

Daraus folgt auch das Paket-Modell für codeit: Plugins sind JS in derselben
Sandbox und unterliegen demselben Gate.

### 4. Seams an den richtigen Stellen
`Policy`, `Approvals`, `GrantStore`, `SessionStore`, `StepStore`,
`SandboxBuilder`, `Compactor`, `Redactor`. Für einen Coding-Agenten sind das
genau die Stellen, die man austauschen will: Freigabe-Modi und Classifier als
`Policy`, TUI-Freigaben als `Approvals`, SQLite-Sessions schon fertig.

### 5. Robustheit gegenüber offenen Modellen
Der Loop kennt die typischen Fehlformen offener Modelle und korrigiert sie:
Antwort ohne Skript, `<tool_call>`-Markup statt JS, kopierte Platzhalter
alter Skripte, leere Turns. Gemessen mit `glm-5.3-flash`: **1/5 gelöst ohne
`RequireScript`, 5/5 mit**. Der Mechanismus wirkt also, er ist nur nicht überall
eingeschaltet (siehe Probleme).

### 6. Testkultur und Dokumentation
Die Root-Tests sind grün. Es gibt Vertragstests für Stores, Golden-Tests für
den Prompt, einen Benchmark gegen Tool-Calling, ADRs für die
Designentscheidungen und ein `AGENTS.md`, das die Fallen des Codes benennt.
Das ist überdurchschnittlich.

## Probleme, nach Gewicht

### P1 — Die CLI meldet Fehlschläge als Erfolg (`RequireScript` aus)
Antwortet das Modell ohne Codeblock, nimmt der Loop den Text als Antwort und
meldet `completed`. Mit `glm-5.3-flash` passierte das in 4 von 5 Läufen: Die
Ausgabe war `<tool_call>exec(["ls"])</tool_call>`, Exit-Code 0, nichts
gefixt. Für ein Skript, das `agentloop run` aufruft und den Exit-Code prüft,
ist das die schlechteste Fehlerart. Der Core hat die Lösung
(`Config.RequireScript`, mit gezielter Korrektur für `<tool_call>`), die CLI
schaltet sie nicht ein.
**Vorschlag:** In der CLI standardmäßig an, in codeit sowieso.
Zu prüfen ist, ob einfache Fragen („Was ist 12·7?“) dann mit `answer()`
sauber durchgehen (Prompt-Golden + Benchmark).

### P1b — Native Tool-Call-Formate brauchen einen Adapter pro Modell-Familie
Offene Modelle fallen in die Tool-Call-Syntax zurück, auf die sie trainiert
sind: DeepSeek in DSML, GLM in `<tool_call>` mit `arg_key`/`arg_value` oder
JS darin, Qwen in `<function=…><parameter=…>`, andere in Hermes-JSON. Der
Core erkennt einige davon und korrigiert, aber eine Korrektur reicht nicht
(siehe Messungen: DeepSeek 0/9 trotz benannter Korrektur). Ein Prototyp, der
die Antwort vor dem Parsen in JS umschreibt, hebt DeepSeek auf 9/9.
**Vorschlag:** ein `ReplyAdapter`-Seam im Loop, ausgewählt nach
Modell-Familie. Die Signaturen kommen aus den `declare`-Zeilen der Packs
(benannte Parameter → Positionen). Gespeichert wird die umgeschriebene
Antwort als Step, das Original in `ToolArgs`, damit der Verlauf JS zeigt und
der Trace das Original behält. Prüfung mit Prompt-Golden und Benchmark.
(Nebenbei auf Branch `codeit` schon drin: Der Erkenner kennt jetzt auch die
`invoke name="…"`-Form, damit die Korrektur wenigstens den richtigen Namen
nennt.)

### P2 — `exec` schneidet das Ende der Ausgabe ab
Die Ausgabe ist pro Stream auf 64 KiB gekappt, und dabei **fällt das Ende
weg**. Bei Build- und Testausgaben steht das Wichtigste aber am Ende
(`FAIL`, die Zusammenfassung, der letzte Stacktrace). Ein großes
`go test ./...` oder ein `npm test` verliert genau den Teil, den das Modell
braucht.
**Vorschlag:** Anfang und Ende behalten und die Mitte kürzen, mit Marker
(„… 812 Zeilen ausgelassen …“). Optional die volle Ausgabe im `state`
ablegen, damit das Skript sie selbst durchsuchen kann.

### P3 — Laufzeitgrenze von `exec` ist für echte Projekte zu knapp
Standard 30 s, Maximum 2 min. Die Test-Suite dieses Repos mit `-race`, ein
`cargo build` oder ein Docker-Build überschreiten das. Hintergrundprozesse
(Dev-Server starten, dann `curl` dagegen) gibt es gar nicht.
**Vorschlag:** Die Grenzen per `ExecOptions` setzt die App (codeit: z. B.
10 min). Dazu ein `spawn`/`processes`-Primitive für langlebige Prozesse mit
Ausgabe-Puffer und `kill`.

### P4 — Primitive sind knapp für Code-Navigation
- `readFile` liefert keine Zeilennummern. Das Modell muss sie selbst zählen,
  wenn es mit `offset` weiterlesen oder einen Fehler `datei.go:123` zuordnen
  will.
- `grep` liefert keine Kontextzeilen (`-A/-B`), also folgt fast jedem Treffer
  ein `readFile`.
- `editFile` ist eine Ersetzung pro Aufruf. Mehrere Änderungen an einer Datei
  sind mehrere Freigaben, und es gibt kein atomares Multi-Edit und kein
  Patch-Format.
- Es gibt keinen `.gitignore`-Filter. `glob("**/*.go")` läuft durch
  `vendor/`, `node_modules/` und Build-Ordner, abgefangen nur von
  `MaxWalkFiles`.
- `RequireReadBeforeWrite` existiert, ist aber in der CLI aus. Gerade bei
  kleinen Modellen verhindert es Edits aus dem Gedächtnis.

Alles davon sind kleine, lokale Änderungen in `ext`.

### P5 — Fehler des Providers wurden verschluckt (behoben)
Gateways wie Melious lehnen manche Requests mit HTTP 200 und einem
Fehler-Frame im Stream ab. Der Loop las das als leeren Turn, versuchte es
erneut und meldete dann „model returned an empty response“. **Auf Branch
`codeit` behoben** (`llm.StreamError`, mit Test).
Folge für den Benchmark: Die gpt-oss-Ausfälle in `docs/bench/04` haben
genau diese Meldung. Dort wird das Problem dem Endpoint zugeschrieben, was
stimmen kann. Es könnten aber auch Fehler-Frames gewesen sein, etwa Quota
oder ein falsches Routing. Mit dem Fix würde ein erneuter Lauf es zeigen.

### P6 — Usage ohne Cache-Tokens auf Loop-Ebene
`llm.CompletionResponse` kennt `CachedTokens` und `ReasoningTokens`,
`agentloop.TokenUsage` nur `Prompt` und `Completion`. Für Kostenkontrolle
reicht das nicht. Eine App kann den `llm.Client` einwickeln (so plant es
codeit), sauberer wäre es, die beiden Felder durchzureichen.

### P7 — Wiederholung bei Suspend, at-least-once
Ein Skript, das bei einer Freigabe pausiert, läuft danach von vorne. Der
Call-Cache spielt die Aufrufe vor der Pause aus dem Cache ab. Das ist sauber
gelöst und dokumentiert, hat aber zwei Folgen für Coding:
- Ein Absturz zwischen Ausführung und Speichern führt `exec` erneut aus
  (dokumentiert). Für `go test` ist das egal, für `git push` nicht.
- Eine App mit blockierenden Freigaben (codeit) umgeht das ganz. Das ist der
  einfachere Weg für interaktive Nutzung.

Kein Handlungsbedarf, aber `git push`, Deploys und Ähnliches gehören hinter
eine Freigabe, die nicht als Grant gemerkt wird.

### P8 — Fokus des Repos
Etwa 20k Zeilen Kern stehen gegen etwa 49k Zeilen `workflow/`, und knapp die
Hälfte der Commits seit Oktober betrifft `workflow`. Das schadet dem Kern
technisch nicht (eigenes Modul), aber README und Roadmap erzählen nach außen
eine andere Geschichte als „Harness für Coding-Agenten“.

## Was ein Coding-Agent braucht und wo es heute steht

| Fähigkeit | Core | Anmerkung |
|---|---|---|
| Dateien lesen, suchen, editieren | ✅ | P4: Zeilennummern, Kontext, Multi-Edit, gitignore |
| Befehle ausführen | ✅ | P2, P3 |
| Freigaben, Policies, Grants | ✅ stark | Diff-Vorschau durch App möglich |
| Sandbox / Isolation | ✅ stark | exec ist bewusst nicht eingesperrt (dokumentiert) |
| Projekt-Anweisungen (AGENTS.md) | ✅ | `projectctx`, mit Retrieval-Modus für kleine Fenster |
| Skills | ✅ Doku / ⚠️ Code | JS-Module über `require` gehen, `skills` lädt aber nur `SKILL.md` |
| MCP | ✅ | eigenes Modul `ext/mcp` |
| Sessions, Fortsetzen | ✅ | SQLite, Vertragstests |
| Kontextverwaltung, Kompaktierung | ✅ stark | Profil aus `--context-window` |
| Usage / Kosten | ⚠️ | P6 |
| Robustheit offene Modelle | ✅ | P1: muss eingeschaltet sein |
| Simulation / Shadow-Runs | ✅ einzigartig | für Coding ein möglicher Dry-Run-Modus |
| Git, Worktrees | ❌ | App-Sache (codeit), `exec(["git",…])` geht |
| Hintergrundprozesse | ❌ | P3 |
| Subagents | ❌ | `ai()` existiert; ein Kind-Loop als Pack wäre neu |
| TUI / Diff-Anzeige / Undo | ❌ | App-Sache (codeit) |

## Messungen

### Demo (`Add` gibt `a - b` zurück), Melious
| Modell | Ergebnis |
|---|---|
| `glm-5.3` | gelöst, 8 s |
| `deepseek-v4.1-flash` | gelöst, 4 s |
| `glm-5.3-flash` ohne `RequireScript` | 1/5 gelöst, 4× fälschlich `completed` |
| `glm-5.3-flash` mit `RequireScript` | 5/5 gelöst, 10–14 Schritte |

### Eval: drei Aufgaben × drei Wiederholungen

Aufgaben (Go, alle mit roten Tests, Referenzlösung geprüft): **t1** RPN-Rechner
mit Bug im Stack (Fehler in einer anderen Datei als der Test zeigt), **t2**
`Slugify` nach Testfällen implementieren (Umlaute, Satzzeichen), **t3** zwei
Bugs in zwei Dateien. Erfolg = `go test` grün **und** Testdateien unverändert
(wurde nie verletzt). Alle Läufe mit `RequireScript`, über Melious.

| Modell | Standard | `temperature=0` | **mit Adapter** | Median Dauer (Adapter) | Median Tokens in/out | Umschreibungen |
|---|---:|---:|---:|---:|---:|---:|
| `glm-5.3-flash` | 9/9 | 8/9 | **9/9** | 3 s (max 48 s) | 9,5k / 0,5k | 13 |
| `glm-5.3` | 9/9 | 9/9 | 7/9 | 6 s (max 75 s) | 8,4k / 0,7k | 1 |
| `deepseek-v4.1-flash` | 6/9 | 9/9¹ | **9/9** | 3 s | 9,7k / 0,7k | 3 |
| `deepseek-v4.1-flash-1214` | 0/9 | 0/9 | **9/9** | 3 s | 12,3k / 0,5k | 10 |

¹ ein Lauf brauchte 127 s. Bei `glm-5.3` mit Adapter: ein Lauf ohne Skript
nach allen Korrekturen, einer über das Zeitlimit. Ohne Adapter war dasselbe
Modell 9/9, das ist Streuung bei drei Wiederholungen und kein Adapter-Effekt
(nur eine Umschreibung in neun Läufen).

**Befunde:**
- **Der Adapter ist der größte Hebel.** DeepSeek fällt immer wieder in sein
  natives Tool-Call-Format (`<｜DSML｜ invoke name="exec">…`). Eine
  Korrektur, die den Aufruf beim Namen nennt, hilft nicht (gemessen: 0/9
  bleibt 0/9). Die Antwort in einen ```javascript-Block umzuschreiben, hilft
  vollständig (0/9 → 9/9). Bei `glm-5.3-flash` greift er 13-mal in neun
  Läufen, ohne Schaden.
- **`temperature=0` hilft nur teilweise.** `deepseek-v4.1-flash` kommt
  damit auf 9/9 (mit einem Ausreißer von 127 s), `deepseek-v4.1-flash-1214`
  bleibt bei 0/9, und `glm-5.3-flash` fällt auf 8/9. Der Adapter wirkt bei
  allen, die Temperature nur bei einem. Der Loop setzt heute gar keine
  Temperature, es gilt also der Provider-Standard. Eine Einstellung pro
  Modell (`/model` mit Profil) ist trotzdem sinnvoll.
- **Empfehlung: `glm-5.3-flash` als Standard, mit Adapter.** Das Modell war
  in allen Varianten verlässlich, ist mit `deepseek-v4.1-flash` gleichauf am
  schnellsten und im Plan enthalten. Ausweichmodell: `deepseek-v4.1-flash`,
  aber nur mit Adapter. `glm-5.3` bringt auf diesen Aufgaben keinen Vorteil
  und ist langsamer. Für schwerere Aufgaben (größere Repos, mehr Dateien)
  ist das noch zu messen.

Einschränkung: drei kleine Aufgaben, je drei Wiederholungen. Das reicht, um
Fehlformen zu finden, nicht um ähnlich starke Modelle zu ordnen.

## Empfehlungen, nach Reihenfolge

1. **`RequireScript` in der CLI standardmäßig an** (P1). Ein Einzeiler plus
   Prüfung mit Golden und Benchmark.
1b. **`ReplyAdapter` pro Modell-Familie** (P1b): größter gemessener Effekt.
2. **`exec`: Anfang und Ende behalten** (P2), Grenzen per Option (P3).
3. **Primitive schärfen** (P4): Zeilennummern als Option von `readFile`,
   `grep` mit `context`, `editFile` mit Liste von Ersetzungen (atomar, eine
   Freigabe), `.gitignore` beachten, `RequireReadBeforeWrite` in der CLI an.
4. **`TokenUsage` um `Cached`/`Reasoning` erweitern** (P6).
5. **`skills` lädt `index.js`** als Grundlage für Pakete.
6. **Benchmark mit dem Stream-Fix erneut laufen lassen** (P5) und um eine
   Coding-Suite erweitern (die drei Eval-Aufgaben hier sind ein Anfang).
7. **Repo-Fokus klären** (P8): `workflow` auslagern oder README neu
   gewichten.

1–5 sind jeweils kleine PRs in `ext`, `agentloop` oder `cmd/agentloop` und
kommen auch codeit direkt zugute.
