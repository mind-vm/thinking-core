# Bericht: Phase 2.3 der Workflow-Engine — Workflows als Code

Stand: 12.12.2026 · Grundlage: [Fachkonzept Phase 2](fachkonzept-phase-2.md),
[Bericht Phase 2.0/2.1](bericht-phase-2-0-2-1.md)

## Ergebnis in einem Absatz

Ein Workflow ist jetzt ein festes JavaScript-Programm, das die Engine
ausführt, ohne ein Modell nach dem Ablauf zu fragen. Ein Agent urteilt nur
dort, wo der Code `agent("name", eingabe)` aufruft, und sein Ergebnis kann
ein Schema haben. Freigaben durch eine Rolle (`approve("finance", …)`),
parallele Schritte (`all`, `race`) mit Frist, Wartezeiten (`sleep`), sichtbare
Prozessschritte (`stage`) und Fortsetzung mit neuem Zustand (`continueAsNew`)
sind Bausteine der Sprache. Alles läuft mit denselben Mechanismen wie ein
Agent: Fencing pro Phase, Cache pro Aufruf, Outbox, Taint-Prüfung, Crash-Guard.
Jeder Workflow lässt sich simulieren, und Simulator und Engine kommen dabei
zum selben Ergebnis. Das Leitbeispiel Rechnungsfreigabe läuft in acht
Szenarien im Simulator und Ende-zu-Ende gegen die echte Engine.

- **Deterministisch erzwungen, nicht erbeten:** Statische Regeln
  (`CheckWorkflow`) weisen beim Veröffentlichen alles ab, was den Ablauf
  verschleiern würde: `await`, Umbenennen der Bausteine (auch über
  `globalThis`, `this` oder Destrukturierung), Verzweigungen ohne
  `when("Beschriftung", …)`, versteckte Verzweigungen über `||`/`&&`/`??`,
  `with`. Dadurch lässt sich aus jeder in 2.3 veröffentlichten Version später
  das Diagramm erzeugen (Phase 2.3a).
- **Regel 2 durchgesetzt:** Ein Workflow darf die Welt nicht direkt erreichen.
  Direkte Aufrufe der Klassen External und Irreversible und `ai()` werden
  verweigert; die Welt erreicht er nur über Effekte (Outbox) und Agents.
- **Taint über Eltern und Kinder:** Was ein Kind-Agent liefert, gilt als nicht
  vertrauenswürdig. Weder über `continueAsNew` noch über die Eingabe eines
  Kindes wird daraus „Text vom Menschen“. Ein Test mit zwei Ebenen (Agent
  findet eine Adresse, zweiter Agent sendet) verlangt die Freigabe.
- **Neue Versionen werden beobachtet:** Die ersten Instanzen einer Version
  (Standard 20) sind markiert, mit eigenem Webhook-Typ `watched`.
  `workflow kill --version` beendet alle Instanzen einer Version und sperrt
  sie für neue Starts.

## Releases

| Modul | Version | Inhalt |
| --- | --- | --- |
| Core | `v0.13.0` | Programmläufe (`StepRequest.Script`), allgemeines Warte-Ereignis (`SuspendEvent`/`ResumeDelivered`), Auflösungen pro Stufe; keine Prompt-Änderung, kein Bench nötig |
| Engine | `workflow/v0.4.0` | alles aus dieser Phase; Migrationen 0011–0015 |

## Gemergte PRs

| PR | Inhalt |
| --- | --- |
| #87 | Entscheidungen eingetragen: eigenes Kostenkonto für Simulationen, Leitbeispiel Rechnungsfreigabe |
| #88 | `scriptcheck.CheckWorkflow`: statische Regeln für Workflow-Skripte |
| #89 | Core: Programmläufe und Warte-Ereignisse (ADR-0027) |
| #90 | Workflow-Definitionen und Instanzen, `stage`, `continueAsNew`, `workflowPolicy` |
| #91 | Beobachtete Versionen, `kill --version`, `unwatch` |
| #92 | Workflows simulieren (offline und API) |
| #93 | `approve(rolle, daten, {ttl})` mit Simulation |
| #94 | `agent()` und Kind-Agents, Aufwecken, Kaskade, Taint über Eltern/Kind |
| #95 | Ausgabe-Schema für Agents (nur zum Einschalten) |
| #96 | `all`, `race`, Fristen, Abbruch bei Fehlern im Thunk, Simulation dazu |
| #97 | `agent()` in der Simulation: Stubs und verschachtelte Kind-Läufe |
| #98 | Leitbeispiel Rechnungsfreigabe Ende-zu-Ende, ADR-0028, Doku |

## Was Reviews vor dem Merge gefunden haben

Jeder PR, der Nebenläufigkeit, Taint oder den Core berührt, bekam eine
unabhängige Prüfung durch Opus; dazu kamen eigene Umgehungsversuche. Fast
jede Prüfung fand echte Fehler. Alle wurden vor dem Merge behoben, jeder mit
einem Test, der vorher rot war, und einem Mutationstest.

- **Core (#89):**
  - Scheiterte das Schreiben des Endschritts, wurde der Aufruf-Cache trotzdem
    gelöscht; beim Wiederholen wären alle Seiteneffekte doppelt passiert.
  - Freigabe und Warte-Ereignis am selben Aufruf teilten sich einen
    Speicherplatz. Das führte zu einer endlosen Schleife aus Freigabe und
    neuem Start (vom Test bestätigt).
  - Eine vorübergehende Störung beim Start beendete den Lauf endgültig.
  - Nach etwa 100 Wartestellen fand ein Lauf seinen eigenen Anfang nicht mehr.
- **Statische Regeln (#88):** Meine Umgehungsversuche fanden fünf Lücken:
  Umbenennen über `globalThis` und Destrukturierung, versteckte Verzweigungen
  über `||`, `with`, und `this`, das im Nicht-Strict-Modus das globale Objekt
  liefert.
- **Definitionen (#90):**
  - Ein gespeicherter Workflow ließ sich über die API als Agent mit Modell
    simulieren, unter der lockereren Agent-Policy.
  - `continueAsNew` machte nicht vertrauenswürdige Daten zu „Text vom
    Menschen“.
  - Eine Fortsetzung vor einer Wartestelle ging verloren.
  - Die Ausnahme für Effekte hing nur am Namen.
- **Kind-Agents (#94):**
  - Die Ausgabe eines Kindes wurde als Eingabe des nächsten Kindes zu
    vertrauenswürdigem Text, ebenso das Ergebnis einer nicht
    vertrauenswürdigen Quelle, die der Workflow selbst gelesen hatte.
  - Zwei gleichzeitige Massen-Kills konnten sich gegenseitig blockieren.
  - Der Test gegen Verklemmungen hätte eine vertauschte Sperrreihenfolge
    nicht bemerkt; jetzt hält ein Haken genau zwischen den beiden Sperren an.
  - Kinder einer endenden Runde wurden trotzdem gestartet.
- **`all`/`race` (#96):**
  - Ein Thunk, der mehr tat als `() => agent(...)`, lieferte falsche Werte
    ohne Fehler und ließ Kinder unbeaufsichtigt laufen.
  - Sehr große Fristen und `Infinity` liefen über und lösten sofort oder nie
    aus (derselbe Fehler steckte in der Frist von `approve`).
  - Warf ein späterer Thunk, liefen schon gestartete Kinder weiter. Jetzt
    werden sie abgebrochen.
- **Schema (#95):** Bei einer Antwort, die auch nach den Korrekturen nicht
  zum Schema passte, meldete die Simulation `failed`, die Engine aber
  `completed`. Beide melden jetzt `completed` mit Warnung; bei der Übergabe
  an `agent()` ist es ein Fehler.

## Bewusste Abweichungen vom Fachkonzept

Sie stehen auch im Abschnitt „Abweichungen (Stand Phase 2.3)“ des
Fachkonzepts.

- **Kein `await`, kein `call()`:** Die Bausteine warten von selbst, gegatete
  Funktionen werden direkt aufgerufen (`createInvoice(k)`).
- **`signal()` kommt mit 2.4.** Es braucht Eingang (API, Webhook), eine
  Zuordnung zur Instanz und Pufferung. Das allgemeine Warte-Ereignis im Core
  ist schon da, 2.4 braucht kein Core-Release dafür. Im Leitbeispiel ersetzt
  eine Mahnfrist mit anschließender Statusabfrage das Signal.
- **`approve()` läuft über die Freigabe im Gate.** Ein Nein und eine
  abgelaufene Frist sind für das Skript beide `false`. Ein Test hält den
  Wortlaut der Ablehnung im Core fest, auf den die Abbildung angewiesen ist.
- **Frist nur bei `all`/`race`.** Einen einzelnen Agent begrenzt man mit
  `all([() => agent(...)], {timeout})`; das liest sich ungewohnt.
- **`continueAsNew` in der Simulation** endet an der Fortsetzung; die
  nächste Runde wird nicht mitsimuliert.
- **Keine verschachtelten Workflows:** Kinder sind immer Agents.

## Was das Leitbeispiel gezeigt hat

Beim Schreiben eines echten Workflows fiel kein Fehler der Engine auf, aber
vier Ecken, die sich ungelenk anfühlen:

- `stage()` ist nur auf oberster Ebene erlaubt, ein abgelehnter Lauf endet
  deshalb im Schritt „prüfung“ und zeigt „abgelehnt“ nur in der Ausgabe.
- Einen einzelnen Agent zeitlich zu begrenzen geht nur über `all`.
- Ablehnung und Fristablauf sind nicht unterscheidbar.
- Die Host-Funktionen des Beispiels gibt es im Standard-Binary nicht; das
  Beispiel bringt deshalb ein eigenes kleines CLI mit.

Das sind Kandidaten für 2.3a und 2.4, keine Fehler.

## Arbeitsweise und was schiefging

Geplant hat Opus, umgesetzt haben Sonnet-Agents in eigenen Worktrees, bis zu
vier parallel. Ich habe jeden PR selbst gelesen, die riskanten zusätzlich
von Opus prüfen lassen und erst bei grüner CI gemergt.

- **Mein Fehler beim Neuaufsetzen von #92.** Ich habe den lokalen Branch statt
  des Branches auf GitHub neu aufgesetzt. Er stand noch auf dem alten `main`,
  mein Force-Push hat den PR geleert, und GitHub hat ihn geschlossen. Ich
  habe den Commit aus dem Reflog geholt und den PR wieder geöffnet. Seitdem
  prüfe ich vor jedem Force-Push, ob die Commits des PRs da sind.
- **Migrationsnummern.** Parallele PRs griffen nach derselben Nummer; jeder
  hat beim Neuaufsetzen die nächste freie genommen (0011–0015).
- **Ein instabiler Test.** `TestSleepSchedulesTheWakeUp` brach einmal nach
  30 s ab, als mehrere Agents gleichzeitig Tests auf derselben Datenbank
  liefen. Isoliert lief er dreimal grün, in der CI immer.
- **Der Bench bleibt blockiert.** Beide EdenAI-Schlüssel in `~/dev/.env` sind
  abgelaufen. Für 2.3 war keiner nötig, weil kein Standard-Prompt geändert
  wurde; Golden-Tests in Core und Engine belegen das.

## Zahlen

- Fortsetzen kostet etwa 1 ms pro zwischengespeichertem Aufruf: bei 200
  Aufrufen rund 0,2 s je Fortsetzen. `continueAsNew` und die Grenze von 500
  Aufrufen pro Lauf halten das klein.
- Höchstens 20 Kinder pro Lauf (`Limits.MaxChildren`, nur verringerbar).

## Offene Punkte

1. **Bench:** braucht einen neuen EdenAI-Schlüssel in
   `~/.config/thinking-core/bench.env`. Er ist für `v0.10.x` offen und
   Voraussetzung für Phase 2.2.
2. **Nächste Phasen:**
   - **2.3a Diagramm für Flowit:** jetzt möglich, weil jede Version
     zeichenbar ist.
   - **2.4 Auslöser:** Signale, Cron, eingehende Webhooks.
   - **2.2 Modell-Probe:** braucht den API-Zugang.
3. **Kleine Grenzen:**
   - Laufzeitfehler melden Zeilen um eins verschoben (Wrapper-Zeile). Das
     wird mit 2.3a korrigiert.
   - Die Simulation von `continueAsNew` endet an der Fortsetzung.
   - Kinder haben jeweils ein eigenes Budget; eine Grenze pro Instanz gibt es
     noch nicht.
