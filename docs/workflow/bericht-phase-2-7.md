# Bericht: Phase 2.7 der Workflow-Engine — Herkunft und MCP-Server

Stand: 14.12.2026 · Grundlage: [Fachkonzept Phase 2](fachkonzept-phase-2.md)
(„Abweichungen und Entscheidungen (Stand Phase 2.7)“),
[ADR-0035](../adr/0035-the-engine-is-reachable-as-an-mcp-server-publishing-is-not-a-tool.md),
[Bericht Phase 2.6](bericht-phase-2-6.md)

## Ergebnis in einem Absatz

Jede Instanz sagt jetzt, wer oder was sie gestartet hat: API, Cron, Webhook,
ein Eltern-Workflow oder ein MCP-Client, mit Verweis (Auslöser,
Webhook-Id, Sitzung) und dem Namen dessen, der gestartet hat. Und die
Engine ist für Coding-Agents wie Claude Code direkt erreichbar: `workflow
mcp` ist ein MCP-Server über stdio. Ein Agent kann damit Definitionen,
Diagramme und Zustände lesen, Fälle eröffnen, Kriterien schreiben,
simulieren, die Abdeckung prüfen und Vorschläge einreichen. Ein zweiter
Agent kann die Szenarien schreiben, ohne Code zu sehen. Veröffentlichen und
das Bestätigen von Kriterien sind keine Werkzeuge; das bleibt bei einer
Person (ADR-0034). Inhalte echter Instanzen und das Steuern von Instanzen
sind eigene Stufen mit eigenen Rollen und standardmäßig aus.

## Releases

| Version | Inhalt |
| --- | --- |
| `workflow/v0.10.0` | Herkunft an jeder Instanz (Migration 0028, Ereignis `started`, `?origin=`); `workflow mcp` mit den Stufen `read`, `author`, `scenarios`, `contents`, `ops`; Rollen `mcp.contents` und `mcp.ops`; `--authoring-packs`; exportierte Fälle werden von Server-Simulationen abgelehnt. Neue Abhängigkeit: `github.com/modelcontextprotocol/go-sdk` v1.8.0 (dieselbe wie `ext/mcp`). |

Kein Core-Release, kein Prompt verändert. Neu ist nur der erste Satz einer
über MCP gestarteten Instanz („(started over MCP)“); der Satz für Webhooks
ist unverändert.

## Was jetzt geht

- **Herkunft:** `GET /v1/agents?origin=api|cron|webhook|child|mcp|unknown`;
  jede Instanz trägt `origin`, `origin_ref`, `started_by`, und im Feed steht
  ein Ereignis `started`. Ältere Instanzen sind „unknown“; nichts wurde
  nachgetragen, weil sich alte API- und CLI-Starts nicht unterscheiden
  lassen.
- **MCP-Server:** `WORKFLOW_MCP_TOKEN=… workflow mcp --tools read,author`.
  Der Token gehört einem Prinzipal; der Mandanten-Token wird abgelehnt. Der
  Token wird bei jedem Aufruf neu geprüft, ein Widerruf wirkt sofort. Die
  Anleitung für Claude Code und Claude Desktop steht in `docs/cli/mcp.md`.
- **Stufen:**
  - `read`: Definitionen, Diagramme, Zustände und Zählungen von Instanzen,
    Auslöser, Simulationen und Abdeckung. Keine Ausgaben, Fehlertexte oder
    Inhalte.
  - `author`: dieselben Werkzeuge wie das Pack `author` (Fälle, Kriterien,
    Prüfung, Simulation, Abdeckung, Vorschlag, Vorlage).
  - `scenarios`: Szenarien schreiben ohne Code. Nicht mit `read` oder
    `author` in einer Sitzung kombinierbar.
  - `contents` (Rolle `mcp.contents`): Schritte, Ereignisse, Signale und
    Freigaben echter Instanzen.
  - `ops` (Rolle `mcp.ops`): Starten, Signal, Pause, Fortsetzen ohne
    Nachricht, Beenden. Ein Start über MCP gilt als fremde Eingabe.

## Wie es funktioniert

- **Herkunft ist Protokoll, keine Sicherheitsentscheidung.** Sie wird genau
  einmal beim Insert gesetzt und nie geändert. Ob eine Eingabe fremd ist,
  entscheidet weiter `foreign_input`; Schattenlauf und Wiederholung lesen
  die neue Spalte nicht. Ein Startweg ohne Herkunft schlägt fehl, statt
  still als „api“ zu landen.
- **Der MCP-Server ist eine dünne Schicht.** Er ruft nur Methoden der
  Engine, deren Menge ein Test festhält. Jedes Werkzeug hat eine Zeile in
  einer Rollentabelle; ein Werkzeug ohne Zeile wird abgelehnt. Die
  Engine-Methoden, die keine eigene Rollenprüfung haben (Simulationen,
  Pause, Fortsetzen, Beenden), sind nur durch diese Tabelle geschützt; das
  steht in ADR-0035.
- **Nie ein Werkzeug,** in keiner Stufe, durch Test festgehalten:
  Veröffentlichen, Ablehnen, Kriterien bestätigen, Fall schließen,
  Freigaben entscheiden, Eingaben beantworten, Schattenläufe, Wiederholungen,
  Definitionen schreiben, Prinzipale, Webhooks.
- **Rollen:** `author` kann weder `mcp.contents` noch `mcp.ops` halten: Wer
  Code schreibt, liest und steuert die Produktion nicht.
- **Exportierte Fälle** (aus 2.2b) tragen einen Block `case:`. Server-
  Simulationen lehnen sie für jeden ab, auch für Admin, weil ihr Bericht von
  der Rolle `simulator` gelesen werden könnte. Lokal mit `workflow simulate`
  laufen sie weiter. Das schützt vor Versehen, nicht vor Absicht.

## Gemergte PRs

| PR | Inhalt |
| --- | --- |
| #150 | ADR-0035, Fachkonzept |
| #152 | Herkunft an jeder Instanz (Migration 0028) |
| #151 | Grundlagen für den MCP-Server: `Engine.Authenticate`, Rollen, `AuthorTools`, `--authoring-packs`, Schutz für exportierte Fälle |
| #153 | MCP-Server: Gerüst und Stufe `read` |
| #154 | Stufen `author` und `scenarios` |
| #155 | Stufen `contents` und `ops`, Befehl `workflow mcp` |
| #156 | Bericht, Release |

## Was die Reviews gefunden haben

Jeder Bau-PR wurde von einem unabhängigen Opus-Agent geprüft. Keiner fand
ein Werkzeug, das ohne seine Rolle erreichbar war, oder einen Aufruf über
Mandantengrenzen. Gefunden und vor dem Merge behoben:

- **#151:**
  - `--authoring-packs` lehnte die eingebauten Pakete ab (`markdown`,
    `fetch`); das Standard-Binary hätte keinem Workflow ein Paket erlauben
    können.
  - Der Katalog war ohne Rolle `author` erreichbar.
  - Der Schutz für exportierte Fälle ließ Admin durch, dessen Bericht dann
    beim `simulator` landete. Er gilt jetzt für alle.
- **#152:** eine zu lange `origin_ref` endete in einem rohen Datenbankfehler
  (vom Teamlead behoben).
- **#153:** eine Panik in einem Werkzeug hätte die ganze stdio-Sitzung
  beendet (vom Teamlead behoben).
- **#154:** Die Gegenprobe „Code-Werkzeug in der Szenarien-Stufe“ schlug nur
  über eine Golden-Datei an, die man neu erzeugt hätte. Jetzt prüft ein
  Verhaltenstest, dass die Stufe genau vier Werkzeuge hat, die anderen
  „unbekannt“ sind und keine Antwort Code enthält.
- **#155:**
  - `input: null` wurde abgelehnt, große Zahlen gerundet.
  - Ein über MCP gestarteter Agent las als erste Nachricht „(started by
    webhook)“.
  - Signal- und Freigabelisten waren ungedeckelt bzw. nur die ältesten 200
    erreichbar. Jetzt blättern beide; Freigaben kommen neueste zuerst über
    eine eigene Abfrage mit Grenze.
  - Das MCP-SDK rundet beim Prüfen der Argumente große Zahlen. Die Werkzeuge
    werden deshalb direkt registriert; der Server prüft gegen das Schema und
    liest die Argumente aus den gesendeten Bytes.
  - Die Schemaprüfung meldete jeden Fehler als „bitte migrieren“.
  - Beispiele in der Anleitung waren falsch (`--env` ohne Wert,
    Token-Präfix, Rollen je Stufe).

## Abweichungen vom Plan

- **Schutz für exportierte Fälle strenger als geplant:** für alle statt
  „außer Admin, replay, shadow“ (Befund aus #151).
- **Erste Nachricht nach Herkunft:** „(started over MCP)“ statt der
  Webhook-Zeile (Befund aus #155).
- **Nur stdio.** HTTP bleibt für später; ADR-0035 nennt, was dafür nötig
  ist.

## Arbeitsweise und was schiefging

Geplant hat ein Opus-Agent, gebaut haben Sonnet-Agents in eigenen Worktrees,
geprüft hat jeweils ein Opus-Agent. Gemergt wurde nur bei grüner CI. Die
Vorschläge kamen aus einer anderen Sitzung; der dritte (Worker ohne
Datenbank) wurde nur dokumentiert (ADR-0020, #147).

- **Agents, die weiterliefen:** Mehrere Bau-Agents hielten nach ihrem
  Bericht Hintergrundprozesse offen und wurden gestoppt, nachdem ihre
  Arbeit gepusht war.
- **Kleine Befunde selbst behoben:** zwei Review-Befunde (#152, #153) hat
  der Teamlead direkt behoben, mit Test.
- **Golden statt Verhalten:** Eine Gegenprobe wäre unbemerkt geblieben,
  weil sie nur eine Golden-Datei traf (#154). Lehre: Sicherheitsregeln
  brauchen einen Test, der das Verhalten prüft.

## Zahlen

- Rund 6 350 neue Zeilen in sechs PRs (#150 bis #155), 56 neue Tests.
- Eine Migration (0028), kein Core-Release, ein Workflow-Release.
- Eine neue Abhängigkeit (`go-sdk` v1.8.0, dazu `jsonschema-go` direkt).

## Offene Punkte

- **Signale nach dem tausendsten** einer Instanz sind über MCP nicht
  erreichbar: Die Engine liefert höchstens 1 000, der Server blättert darin.

- **Die Datenbank-URL schlägt den Token.** Der stdio-Server hält
  Postgres-Zugangsdaten; der Token bestimmt Mandant, Stufen und Namen, nicht
  die Isolation. Deshalb gehört der Server neben die Engine (Container,
  Sidecar), nicht auf einen Laptop mit Produktionszugang. HTTP-Transport
  hinter der bestehenden Authentifizierung ist der nächste Schritt.
- **Trennung von Code und Szenarien über MCP ist Konfiguration** (eine
  Sitzung je Stufe), nicht von der Engine erzwungen. Die Regel „wer
  vorschlägt, hat die Szenarien nicht geschrieben“ ist die Rückfallebene.
- **Unvertrauenswürdiger Text erreicht das Modell des Clients** (Kriterien,
  Szenarionamen, Inhalte, Signale). Dagegen schützt die Umgebung des
  Clients; Starts über MCP gelten in der Engine als fremd.
- **Gleiche Paketliste** für `serve` und `mcp` ist Konfiguration
  (`WORKFLOW_AUTHORING_PACKS`).
- **Aus früheren Phasen offen:** Phase 2.2a (Modell-Probe, braucht einen
  EdenAI-Schlüssel), Worker im Netz eines Kunden (ADR-0020), Webhook-Adapter,
  `race()` gegen ein Signal.
