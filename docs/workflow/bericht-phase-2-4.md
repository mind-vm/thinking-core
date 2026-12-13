# Bericht: Phase 2.4 der Workflow-Engine — Auslöser und Versionen

Stand: 13.12.2026 · Grundlage: [Fachkonzept Phase 2](fachkonzept-phase-2.md)
(Abschnitte 13, 15 und „Abweichungen und Entscheidungen (Stand Phase 2.4)“),
[ADR-0030](../adr/0030-signals-are-buffered-per-instance-and-consumed-by-the-wait-at-commit.md),
[ADR-0031](../adr/0031-migrating-a-waiting-instance-rewrites-its-script-after-a-replay-proves-it.md),
[Bericht Phase 2.3a](bericht-phase-2-3a.md)

## Ergebnis in einem Absatz

Ein Workflow reagiert jetzt auf die Welt draußen, und laufende Instanzen
lassen sich auf eine neue Version bringen. `signal()` wartet auf ein
Ereignis von außen, `correlate()` macht eine Instanz über einen
Geschäftsschlüssel wie die Rechnungsnummer erreichbar. Cron startet
Instanzen zu festen Zeiten, ein signierter Webhook startet Instanzen oder
liefert Signale. Eine Instanz, die wartet, zieht nach einem Beweis per
Trockenlauf auf eine neue Version um; `version()` erlaubt Weichen im Code.
Die Rechnungsfreigabe wartet seit dieser Phase auf das Signal
„zahlungseingang“ zur Rechnungsnummer, statt 30 Tage zu schlafen.

## Releases

| Version | Inhalt |
| --- | --- |
| `workflow/v0.6.0` | `signal()`, `correlate()`, Signale über API, CLI, Simulator und Diagramm, Cron, eingehende Webhooks, Eingaben von außen als Taint-Quelle. Migrationen 0018 bis 0021. |
| `workflow/v0.7.0` | Zweig-Protokoll in der Live-Ansicht, `version()`, Trockenlauf und Umzug wartender Instanzen. Migrationen 0022 und 0023. |

Kein Core-Release war nötig, und kein Prompt hat sich geändert.

## Was jetzt geht

| Baustein / Endpunkt | Was er tut |
| --- | --- |
| `signal(name, {timeout})` | wartet auf ein Ereignis, `null` bei Fristablauf |
| `correlate(key)` | macht die Instanz über einen Schlüssel erreichbar |
| `POST /v1/workflows/…/signals`, `workflow signal` | Signal senden (Rolle `signaler`), idempotent |
| Auslöser `cron` in der Definition | startet zu festen Zeiten genau eine Instanz pro Zeitpunkt |
| `POST /hooks/{tenant}` | signierter Webhook: Instanz starten oder Signal liefern |
| `version()` | Version, mit der der aktuelle Run begann |
| `POST /v1/definitions/{id}/migrations`, `workflow migrate-instances` | Trockenlauf und Umzug wartender Instanzen |

## Wie es funktioniert

- **Signale genau einmal.**
  - Ein Signal wird pro Instanz gepuffert und der Reihe nach verbraucht.
  - Verbraucht wird beim Commit oder beim Senden, immer unter der
    Zeilensperre der Instanz. Eine eindeutige Spalte (Instanz, Seq, Index)
    verhindert doppelten Verbrauch.
  - Ein Test über 50 Instanzen mit beiden Reihenfolgen zeigt genau eine
    Zustellung je Warten.
- **Auslöser sind Zeilen in einer Tabelle**, kein flüchtiger Scheduler.
  - Ein Takt alle 30 Sekunden in eigener Warteschlange startet die fälligen.
  - Jeder Zeitpunkt hat einen festen Schlüssel und eine feste Instanz-ID.
    Damit gibt es keinen doppelten Start, auch nicht mit zwei Engines.
  - Für Auslöser zu fester Uhrzeit gilt die Regel des klassischen
    Unix-cron: Bei der Zeitumstellung läuft er einmal.
  - Eine gesperrte Version startet ein Auslöser nie.
- **Webhooks:**
  - Signiert wird HMAC-SHA256 über Zeit, Webhook-Id und Body, mit einem
    Fenster von 5 Minuten.
  - Wiederholungen derselben Webhook-Id bekommen die gespeicherte Antwort.
  - Jeder Fehler beim Identitätsnachweis bekommt dieselbe 401.
- **Eingaben von außen sind kein Text vom Menschen.** Die Eingabe eines
  Webhook-Starts und jede Signal-Nutzlast sind Quellen für die
  Taint-Prüfung, auch für Kind-Agents. Eine Adresse daraus braucht vor dem
  Versand eine Freigabe.
- **Umzug nur nach Beweis.**
  - Der Trockenlauf spielt den aktuellen Run mit dem neuen Code im Speicher
    noch einmal ab.
  - Jeder Aufruf vor dem Warten muss dem Skript seine gespeicherte Antwort
    ohne Fehler liefern. Das Skript muss an derselben Stelle wieder warten.
  - Beim Anwenden wird der Beweis unter der Zeilensperre noch einmal
    geführt. Erst dann wird das gespeicherte Skript umgeschrieben.
  - Das bricht bewusst die Unveränderlichkeit der Schritte. Der Product
    Owner hat das am 13.12.2026 freigegeben; ADR-0031 hält die Ausnahme
    fest.

## Gemergte PRs

| PR | Inhalt |
| --- | --- |
| #110 | ADR-0030 und Entscheidungen im Fachkonzept |
| #111 | Eingaben von außen als Taint-Quelle |
| #112 | `signal()` in der Engine |
| #113 | Cron-Auslöser |
| #114 | Signale im Simulator |
| #115 | Signale im Diagramm und in der Live-Ansicht |
| #116 | Signale über API und CLI |
| #117 | Eingehende signierte Webhooks |
| #118 | `correlate()`; Rechnungsfreigabe wartet auf die Zahlung |
| #119 | Live-Ansicht folgt beobachteten Zweigen |
| #120 | `version()` |
| #121 | Trockenlauf vor dem Umzug |
| #122 | Umzug anwenden, ADR-0031 |

## Was die Reviews gefunden haben

Jeder Bau-PR ging durch ein Opus-Review, das Code ausführt. Alle Funde
wurden vor dem Merge behoben. Die wichtigsten:

- **#111, Taint-Prüfung:** Drei Wege, auf denen eine fremde Adresse aus
  einer Webhook-Eingabe ohne Freigabe hinausging:
  - die Adresse als JSON-Schlüssel;
  - ein Geheimwert als Zahl, dessen Schwärzung die ganze Quelle zerstörte;
  - eine geschwärzte Quelle, die nicht mehr zur echten Adresse passte.
- **#112, Signal-Größe:** Ein Absender von außen konnte jede wartende
  Instanz zum Scheitern bringen. Er schickte ein Signal, das die Engine
  annahm, das beim Zustellen aber über die Größengrenze wuchs.
- **#113, Cron:**
  - Ein Auslöser um 02:30 Europe/Berlin lief im Herbst zweimal und im
    Frühjahr gar nicht.
  - Ein langer Ausfall startete einen veralteten Zeitpunkt.
  - Ein Neuveröffentlichen verlor einen fälligen Zeitpunkt.
- **#114, Simulation:** Simulator und Engine waren sich bei zu großen und
  bei geschwärzten Nutzlasten nicht einig.
- **#117, Webhook-Endpunkt:**
  - Mit wechselnder Groß- und Kleinschreibung der Mandanten-ID startete ein
    signierter Aufruf mehrere Instanzen.
  - Ein langsamer Body hielt Verbindungen offen.
- **#121, Trockenlauf:** Er meldete „umziehbar“, wo der Umzug einen
  Seiteneffekt wiederholt oder eine Instanz zum Scheitern gebracht hätte.
  Das Review hat die Folgen durch einen von Hand nachgestellten Umzug
  gezeigt.
- **#122, Umzug:**
  - Eine Blockade des Datenbank-Pools konnte die ganze Engine anhalten.
  - Ein Umzug auf eine gerade gesperrte Version war möglich.
  - Ein Fehler bei einer Instanz brach den Umzug aller ab.

Auch dort, wo die Reviews nichts fanden, haben sie vieles ausprobiert:
- Dutzende Arten, die Anmeldung über präparierte Pfade zu umgehen;
- Rennen zwischen Frist und Signal;
- doppelte Umzüge.

## Abweichungen vom Plan

- **Reihenfolge:** Cron (PR7) kam vor dem Webhook-PR und brachte die
  Auslöser-Spalte gleich mit.
- **Neue Tabellen:** `branch_accounts` (Zweig-Protokoll im Betrieb) und
  `run_version` kamen hinzu. Die Migrationen wurden dafür neu nummeriert.
- **Trockenlauf ohne Simulator:** Er läuft nicht mehr im Simulator.
  Stattdessen wird jeder Aufruf abgewiesen, den der Cache nicht beantwortet.
  So prüft die Validierung gegen dieselbe Welt wie die Produktion.
- **Sensible Aufrufe:** Sensible Schreibaufrufe vor dem Warten gelten als
  nicht beweisbar, weil ihre Argumente nicht gespeichert werden. Ein
  HMAC-Hash der Argumente käme später.
- **Neue reservierte Namen:** `version`, `signal` und `correlate`.
  Gespeicherte Workflows, die diese Namen als Variablen nutzen, laufen
  weiter. Sie lassen sich aber nicht unverändert neu veröffentlichen, und
  ihr Diagramm wird abgewiesen.

## Arbeitsweise und was schiefging

Geplant hat ein Opus-Agent, gebaut haben Sonnet-Agents in eigenen
Worktrees, geprüft hat jeweils ein Opus-Agent. Gemergt wurde nur bei
grüner CI.

- **Parallelarbeit:** Bis zu vier PRs liefen gleichzeitig. Das führte
  zweimal zu Merge-Konflikten (#116), die mit Neuaufsetzen gelöst wurden.
- **Wiederholte Berichte:** Mehrere Bau-Agents schickten ihren Bericht
  wiederholt, weil eigene Wartetimer noch liefen. Sie wurden gestoppt,
  nachdem ihre Arbeit gepusht war.
- **Regelverstoß:** Ein Agent rief einmal `pkill` auf, entgegen der Regel,
  nur eigene Prozesse zu beenden. Getroffen hat es keinen Prozess.

## Zahlen

- Etwa 13 000 Zeilen, davon rund 5 900 Zeilen Tests, in 140 Dateien.
- Sechs Migrationen (0018 bis 0023).
- Exactly-once-Tests:
  - 50 Instanzen für Signale;
  - 30 Auslöser mit zwei Engines für Cron;
  - acht gleichzeitige Webhook-Starts.

## Offene Punkte

- **Sensible Aufrufe vor dem Warten** blockieren einen Umzug. Ein
  verschlüsselter Hash der Argumente im Cache würde das lösen.
- **Webhook-Adapter** für fremde Formate (etwa Stripe) fehlen noch. Bisher
  gibt es nur das eigene signierte Format.
- **`race()` gegen ein Signal**, also ein Agent mit Signal als Alternative,
  ist nicht möglich.
- **Ein Signal mit `when` zusammenlegen** im Diagramm (Griffe „empfangen“ und
  „Frist“) fehlt noch.
- **Last:** Jede offene Live-Verbindung berechnet den Stand bei jeder
  Änderung neu. Das gilt weiter aus Phase 2.3a.
- **Abdeckung über alle Szenarien** gibt es weiter nur in der CLI, nicht in
  der API.
- **Bench** und Phase 2.2 bleiben blockiert, bis ein neuer EdenAI-Schlüssel
  da ist.
- **Schattenlauf (2.5)** und Frage Q5 im Fachkonzept sind offen.
