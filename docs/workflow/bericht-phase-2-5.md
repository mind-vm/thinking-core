# Bericht: Phase 2.5 der Workflow-Engine — Schattenlauf

Stand: 14.12.2026 · Grundlage: [Fachkonzept Phase 2](fachkonzept-phase-2.md)
(Abschnitte 4, 7, 9, Frage Q5 und „Abweichungen und Entscheidungen (Stand
Phase 2.5)“),
[ADR-0032](../adr/0032-a-shadow-run-reads-for-real-only-what-a-pack-declares-side-effect-free.md),
[Bericht Phase 2.4](bericht-phase-2-4.md)

## Ergebnis in einem Absatz

Eine neue Version eines Workflows oder Agents lässt sich jetzt vor dem
Go-live gegen echte Fälle laufen lassen: „Was hätte sie mit den Rechnungen
von gestern gemacht?“ Ein Schattenlauf nimmt die Eingaben echter Instanzen,
liest echte Systeme, wo ein Pack das ausdrücklich als folgenlos erklärt hat,
und simuliert alles andere. Geschrieben, gesendet oder freigegeben wird
nichts. Der Bericht zeigt pro Fall, wo die neue Version anders handelt als
die echte Instanz: anderer Endzustand, andere Aufrufe, andere Effekte,
andere Freigaben. Der Product Owner hat Frage Q5 („Schattenlauf in der
Produktion?“) mit Ja beantwortet.

## Releases

| Version | Inhalt |
| --- | --- |
| Core `v0.16.0` | `FuncSpec.Shadow`, `Simulation.Shadow{Reach}`, `DeclareShadow`, `ShadowGaps`; `fetch` folgt in Simulationen keiner Weiterleitung auf einen anderen Host; `projectList`/`projectGet` simulierbar. **Bricht:** `Simulation.Real` allein gibt kein Read mehr frei. |
| Core `v0.16.1` | Ein simuliertes `fetch` lehnt Header ab, die die Methode umschreiben. |
| `workflow/v0.8.0` | Schattenläufe in Engine, API (`/v1/shadow-runs`) und CLI (`workflow shadow`, `workflow tenant shadow-budget`), Rolle `shadow`, Monatsbudget, Aufbewahrung, Vergleich mit der echten Instanz. Migration 0024. |

Kein Prompt hat sich geändert; die Goldens sind byte-gleich.

## Was jetzt geht

- **Schattenlauf starten:** `POST /v1/shadow-runs` oder `workflow shadow`
  mit einem Szenario, das einen Block `shadow: {hosts: [...]}` hat. Quellen
  sind echte Instanzen derselben Definition, als Liste (bis 20) oder als
  Zeitfenster (`--since 24h --limit 10`).
- **Echt gelesen** wird nur, was ein Pack mit Grund für folgenlos erklärt.
  Von den eingebauten Funktionen ist das nur `fetch` (GET ohne Inhalt), und
  nur zu Hosts, die der Lauf nennt und die in der Allowlist des Mandanten
  stehen. Eigene Systeme erklärt der Host mit `DeclareShadow`.
- **Echtes Modell:** Ein Agent und Kind-Agents ohne Szenario-Antwort rechnen
  mit dem echten Modell. Die Kosten gehen auf ein eigenes Monatsbudget des
  Mandanten (`workflow tenant shadow-budget`). Ohne Budget wird jeder
  Schattenlauf abgelehnt.
- **Vergleich:** Jeder Lauf zeigt den Unterschied zur echten Instanz, auch
  in der CLI als eine Zeile:
  `diff: status failed -> completed; calls differ at 2 (real sendEmail, shadow draftEmail); effects only_real 1 (mail), only_shadow 2 (mail, notify)`.
- **Datenschutz:** Berichte sehen nur Admin und die Rolle `shadow`. Die Rolle
  `simulator`, die der Assistent aus 2.6 bekommen wird, sieht keinen
  Schattenlauf. Berichte werden geschwärzt gespeichert und nach 14 Tagen
  gelöscht; `DELETE` löscht sofort und hält einen laufenden Lauf an.

## Wie es funktioniert

- **Im Core** entscheidet eine Regel für jeden Aufruf, ob er echt laufen darf:
  - Compute wie bisher.
  - Read nur im Schattenlauf, nur mit Erklärung des Packs, und nur wenn der
    Host zustimmt.
  - External zusätzlich nur, wenn jedes Ziel des Aufrufs `Reach` besteht.
  - Write und Irreversible nie, was auch immer gesetzt ist.

  Die Sandbox nimmt jeder anderen Funktion beim Bau den echten Handler weg.
  Selbst ein Fehler in der Reihenfolge kann also nichts Echtes auslösen.
- **Reihenfolge der Antwort im Schattenlauf:** Szenario, echt, `Simulate` des
  Packs, Lücke. Ohne diese Reihenfolge käme ein Read mit eigener Simulation
  nie am echten System an.
- **In der Engine** ist ein Schattenlauf eine Simulation der Art `shadow`.
  Beim Start werden die Quellen festgehalten und geschwärzt: Eingabe,
  Herkunft (ein Webhook-Start bleibt Webhook-Start, damit fremder Text nicht
  zu vertrauter Nutzereingabe wird), Signale mit ihrem Zeitversatz, Startzeit
  als virtuelle Uhr und die echte Seite für den Vergleich.
- **Geld:** Vor jedem Modellaufruf prüft ein Zähler das Monatsbudget und die
  Obergrenze des Laufs, danach bucht er außerhalb der Job-Transaktion. So
  zählen auch Wiederholungen. Das Kostenbuch ist eine eigene Tabelle, damit
  das Löschen alter Läufe den Monat nicht kleiner rechnet.
- **Vergleich:** Er vergleicht auf beiden Seiten dasselbe:
  - nur Aufrufe, die eine Antwort bekamen, ohne sensible Lesezugriffe;
  - Effekte nach Name und kanonischen Argumenten, auf beiden Seiten gleich
    gekürzt;
  - bei einem Agent nur die erste Runde.

  Was er nur zum Teil vergleichen konnte, nennt er (`limited`).

## Gemergte PRs

| PR | Inhalt |
| --- | --- |
| #125 | ADR-0032, Fachkonzept, Q5 entschieden |
| #126 | Core: Shadow-Semantik, Prüftabelle der eingebauten Packs, keine Weiterleitung auf fremde Hosts |
| #127 | Workflow verlangt Core `v0.16.0` |
| #128 | Schattenlauf im Speicher: Szenario-Block, Mandanten-Scope, Uhr, echtes Modell, Kinder |
| #129 | Core: simuliertes `fetch` lehnt Methoden-Header ab (`v0.16.1`) |
| #130 | Schattenlauf in der Engine: Migration 0024, Rolle, Budget, Kostenbuch, Quellen, Aufbewahrung |
| #131 | Vergleich mit der echten Instanz |
| #132 | API `/v1/shadow-runs` und CLI |
| #133 | `limited` im Vergleich, dieser Bericht, Release |

## Was die Reviews gefunden haben

Jeder Bau-PR wurde von einem unabhängigen Opus-Agent geprüft. Keiner fand
einen Weg, auf dem etwas Schreibendes oder nicht Erklärtes echt läuft, oder
einen Zugriff der falschen Rolle. Gefunden und vor dem Merge behoben wurden:

- **#126:** Eine Weiterleitung auf demselben Host umging eine Freigabe, die
  nur einen Pfad oder nur https erlaubte. Jetzt muss das Ziel `Reach` erneut
  bestehen. `DeclareShadow` verlangt eine echte Begründung und warnt vor
  `http`.
- **#128:**
  - Ein Kind-Agent mit festen Szenario-Antworten durfte `ai()` echt rufen
    und verbrauchte dabei seine eigenen Antworten.
  - `workflow simulate` meldete einen Infrastruktur- statt einen
    Bedienfehler.
  - Das Kostenfeld war doppelt.
  - Daraus entstand außerdem #129: Header wie `X-HTTP-Method-Override` hätten
    einen „harmlosen“ GET zu einem DELETE machen können.
- **#130:**
  - Eine Definition ohne Preise machte das Budget wirkungslos, weil ihre
    Modellaufrufe als kostenlos galten. Sie wird jetzt abgelehnt.
  - Ein gelöschter Lauf las weiter Produktionsdaten. Jetzt hält er an; im
    Test kam nach dem Löschen genau ein Modellaufruf statt sechs an.
- **#131:** Vier Fehler ließen gleiches Verhalten als Unterschied erscheinen:
  - Argumente über 8 KiB wurden nur auf einer Seite gekürzt.
  - Effekt- und Freigabelisten wurden ohne Hinweis abgeschnitten.
  - Die Aufruflisten zählten auf beiden Seiten Verschiedenes.
  - Bei Agents mit mehreren Nachrichten zählten alle Runden.
- **#132:**
  - `workflow shadow` kannte die eigenen Packs des Hosts nicht.
  - `--out` ließ eine vorhandene Berichtsdatei für alle lesbar.
  - `--limit` ohne `--since` wurde still ignoriert.

Jede Schutzregel hat eine Gegenprobe: Regel entfernen, ein Test wird rot.

## Abweichungen vom Plan

- **Zwei Core-Releases statt eines:** `v0.16.1` kam aus einem Review-Befund
  nach dem Tag von `v0.16.0`.
- **Keine Preise, kein Schattenlauf:** Der Plan sah „ohne Preise kostenlos“
  vor. Das hätte das Budget umgehbar gemacht.
- **Kostenfeld:** Es gibt nur `model.cost_micros` im Bericht und
  `cost_micros` am Lauf, kein drittes Feld.
- **Obergrenze je Lauf gilt je Versuch** (bis zu drei). Das Monatsbudget ist
  die Grenze, die hält.
- **Löschen beobachtet den Lauf** einmal pro Sekunde und bricht ihn ab.

## Arbeitsweise und was schiefging

Geplant hat ein Opus-Agent, gebaut haben Sonnet-Agents in eigenen Worktrees,
geprüft hat jeweils ein Opus-Agent. Gemergt wurde nur bei grüner CI. Vor
jedem Workflow-PR lief der Bau ohne `go.work`, damit ein unveröffentlichter
Core nicht wieder verdeckt wird wie in Phase 2.4.

- **Falsche Rückmeldung:** Ein Agent meldete das doppelte Kostenfeld als
  entfernt, obwohl es noch da war. Aufgefallen ist das beim Nachprüfen, und
  der nächste PR hat es entfernt. Lehre: Meldungen von Agents am Code
  nachprüfen.
- **Wiederholte Berichte:** Ein Bau-Agent schickte seinen Bericht mehrfach
  und wurde gestoppt, nachdem seine Arbeit gepusht war.
- **Lange Tests:** Das Paket `workflow` braucht mit `-race` inzwischen rund
  fünf Minuten und reißt unter `-v` die Standardgrenze von zehn Minuten. In
  der CI lief es durch.

## Zahlen

- Rund 5 400 neue Zeilen in 45 Dateien (ohne diesen PR), etwa 70 neue Tests.
- Eine Migration (0024), zwei Core-Releases, ein Workflow-Release.
- Gegenproben für jede Schutzregel, insgesamt über 30.

## Offene Punkte

- **`ai` am Namen erkannt:** Der Schattenlauf gibt `ai`/`aiJSON` über den
  Namen frei. Ein Host, der `ai` durch ein eigenes, nicht gezähltes Backend
  ersetzt, würde dessen Kosten nicht im Budget sehen.
- **Lesen nach simuliertem Schreiben** sieht den alten Stand. Das ist
  dokumentiert, nicht gelöst.
- **Erklärungen sind Behauptungen:** Ob ein erklärtes Read wirklich nichts
  hinterlässt, prüft niemand. Die Grenzen sind 20 Quellen pro Lauf, das
  Budget und der Standard „nicht erklärt“.
- **Ein echtes Modell** fehlt weiter: Phase 2.2 und der Bench brauchen einen
  neuen EdenAI-Schlüssel in `~/.config/thinking-core/bench.env`. Die Tests
  laufen gegen ein Fake-Modell.
- **Wiederholung aufgezeichneter Läufe (2.2b)** ist vorbereitet (Quellen,
  Vergleich), aber nicht gebaut.
- **Aus 2.4 offen:**
  - Sensible Aufrufe vor dem Warten blockieren einen Umzug.
  - Webhook-Adapter fehlen.
  - `race()` gegen ein Signal ist nicht möglich.
  - Der Live-Strom rechnet je Verbindung neu.
