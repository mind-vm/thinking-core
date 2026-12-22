# crush als Vorbild für codeit

Stand: 2026-12-22 · Quelle: `charmbracelet/crush`, Commit `2a52915` (2026-12-22),
Quellcode und Doku gelesen, nicht ausgeführt.

## Fazit

1. **Ideen übernehmen, keinen Code.** crush steht unter FSL-1.1-MIT, nicht
   unter MIT. Kommerzielle Produkte mit im Wesentlichen gleicher Funktion sind
   ausgeschlossen, und codeit wäre genau das. Jede Version wird erst zwei Jahre
   nach Veröffentlichung MIT. (Meine Lesart, keine Rechtsberatung.)
2. **Die Bausteine darunter sind frei.** Bubble Tea, Bubbles, Lip Gloss, Glamour
   (alle v2) und Ultraviolet sind MIT und in `codeit/go.mod` schon eingetragen.
3. **Die TUI ist der große Posten.** Dort liegen rund 58.000 Zeilen ohne Tests,
   im Agenten-Teil 29.000. Ein schmales codeit-MVP muss die Oberfläche hart
   begrenzen.
4. **Für unsere Kernideen gibt es dort kein Vorbild:** JavaScript als
   Handlungssprache, Freigabe pro Funktionsaufruf im Script, Simulation und
   Replay. Einen Dateibaum und eigene Worktree-Verwaltung habe ich auch nicht
   gefunden, nur einen Dateiauswahl-Dialog.

## TUI: was wir übernehmen sollten

| Muster in crush | Warum es für codeit zählt |
|---|---|
| **Ein einziges Bubble-Tea-Model.** Chat, Liste und Dialoge sind normale Structs mit Methoden, kein eigenes `Update` | verhindert Nachrichten-Pingpong zwischen verschachtelten Models. Preis: `ui.go` hat 8.500 Zeilen. Wir sollten das Routing früh auf Dateien verteilen |
| **Layout als Rechtecke auf einem Screen-Buffer** (Ultraviolet), Teilkomponenten zeichnen in ihren Bereich | Seitenleiste, Verlauf, Eingabe und überlagerte Dialoge ohne String-Klebearbeit |
| **Nur sichtbare Einträge rendern**, jeder Eintrag cacht seine Ausgabe selbst | lange Verläufe bleiben flüssig |
| **Markdown beim Streamen: fertigen Anfang cachen**, nur das Ende neu rendern (`streaming_markdown.go`) | sonst rendert Glamour bei jedem Textstück die ganze Antwort neu |
| **Mausrad-Ereignisse zusammenfassen**, bevor sie `Update` erreichen; Frames kurz cachen | Bubble Tea ruft nach jedem Ereignis `View` auf |
| **Ein Renderer pro Werkzeug**, mit allgemeinem Rückfall | passt auf unsere Gate-Aufrufe: `readFile`, `editFile`, `exec`, … |
| **Dialog-Stapel**, der Tasten zuerst bekommt | Freigabe-Dialog über allem |
| Kein IO in `Update`, Zustand nie in einem `Cmd` ändern | Grundregel, von Anfang an |
| Golden-Tests für Diff-Ansicht und Rendering | UI-Änderungen werden im Review sichtbar |

Stolperstein mit Lip Gloss v2: `Width(n)` ist die **Gesamtbreite** samt Rahmen
und Padding. Inhalt also auf die Innenbreite rechnen und mit Padding statt
Margin einrücken, sonst bricht die letzte Spalte um.

## Agent: Parallelen zu unseren Befunden

crush arbeitet mit nativen Tool-Calls und hat trotzdem Reparaturen für genau
die Fehler, die wir gemessen haben:

| Fehler | crush | bei uns |
|---|---|---|
| Tool-Call als Text geschrieben | `text_tool_call.go` erkennt ihn | `ReplyAdapter`, führt ihn aus |
| Format-Reste im Namen (`view<\|channel\|>commentary`) | `tool_repair.go` | `cleanToolName`, PR #196 |
| Doppelte Call-IDs | `toolcallids.go` vergibt stabile neue | eigene IDs aus der Position, PR #196 |
| Ergebnis zu groß | Anfang und Ende behalten, Rest in eine Datei, die der Agent nachlesen kann | Log-Limit ohne Datei: **übernehmenswert** |
| Agent dreht sich im Kreis | vergleicht Aufruf **und** Ergebnis der letzten Schritte | nur Hinweis bei gleichem Fehler: **übernehmenswert** |
| Kleine Modelle | weniger Werkzeuge bei kleinem Kontextfenster | noch nicht: **prüfen** |
| Prompt-Cache läuft bei langen Werkzeugen ab | `cache_warmer.go` hält ihn warm | später, nur wo der Provider Cache-Zeiten hat |

## Abgleich mit dem codeit-Plan

| Thema | crush | Folge für codeit |
|---|---|---|
| **herdr** | nativ über den Socket: `pane.report_agent` mit `idle`, `working`, `blocked`, beim Beenden `pane.release_agent` | bestätigt unseren Weg. Zwei Details: `seq` mit der Uhrzeit starten, sonst verwirft herdr nach einem Neustart die Meldungen; in Tests abschalten. Ein `done` gibt es auch im herdr-Schema nicht, im Plan korrigiert |
| **Freigaben** | Modi `normal`, `yolo` (fragt nie, lehnt Gefährliches ab), `sysadmin` (fragt und lehnt nie ab) | die Mitte ist gut: auch `auto` sollte feste Verbote behalten |
| **Hooks** | Shell-Befehle, 13 Ereignisse, weitgehend Claude-Code-kompatibel, laufen parallel und wirken in fester Reihenfolge | Format übernehmen, damit vorhandene Hooks laufen; unsere JS-Hooks zusätzlich |
| **Plugins** | Bash-Skripte aus GitHub-Repos, auf Commit gepinnt, Prüfsummen je Datei. Ohne Nachfrage und ohne Prüfung beim Laden: laut Doku voller Shell-Zugriff | unser Vorteil: JS-Module in der Sandbox mit Gate. Pinning und Lockfile wie geplant, Vertrauensabfrage beibehalten |
| **Projektregeln** | liest `AGENTS.md`, `CRUSH.md`, `CLAUDE.md`, `GEMINI.md` | wie geplant |
| **Mehrere Änderungen** | `edit` nimmt eine Liste von Ersetzungen und meldet die fehlgeschlagenen einzeln | Vorbild für die Lücke in unserer JS-API |
| **Hintergrundprozesse** | Jobs mit Ausgabe lesen und beenden, dazu ein Terminal-Werkzeug | dito |
| **Sprachserver** | Definition, Referenzen, Umbenennen, Symbol ersetzen, Diagnosen | später |
| **Server-Modus** | mehrere Oberflächen an einem Workspace | nicht im MVP, aber Agent und TUI von Anfang an trennen |

## Vorschlag für die Reihenfolge

1. **Phase 1 der TUI:** ein Model, Rechteck-Layout, Verlauf mit einem Renderer
   pro Gate-Aufruf, Eingabe, Freigabe-Dialog mit Diff, herdr-Zustand.
2. **Vorher im Core klären:** Der Tool-Kanal streamt noch nichts. Für den
   Coding-Stream brauchen wir die Script-Stücke, während sie entstehen.
3. **Danach:** Dateibaum und Worktrees. Dort heben wir uns ab.

## Quellen im Repo

`AGENTS.md`, `internal/ui/AGENTS.md`, `LICENSE.md`, `internal/herdr/`,
`internal/ui/model/framecache.go`, `internal/ui/chat/streaming_markdown.go`,
`internal/agent/{text_tool_call,tool_repair,toolcallids,loop_detection,capped_tool,compact_tools,cache_warmer}.go`,
`internal/agent/tools/edit_batch.go`, `internal/plugins/`, `docs/integrations/hooks/`.
