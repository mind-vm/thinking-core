# Bericht: Phase 2.6 der Workflow-Engine — Assistent als Autor

Stand: 14.12.2026 · Grundlage: [Fachkonzept Phase 2](fachkonzept-phase-2.md)
(Teil C, Abschnitte 16 bis 18, und „Abweichungen und Entscheidungen (Stand
Phase 2.6)“),
[ADR-0034](../adr/0034-an-assistant-proposes-and-the-engine-checks-a-person-publishes.md),
[Bericht Phase 2.5](bericht-phase-2-5.md),
[Bericht Phase 2.2b](bericht-phase-2-2b.md)

## Ergebnis in einem Absatz

Ein Assistent kann jetzt eine Änderung an einem Workflow schreiben, ohne dass
man ihm glauben muss. Die Engine, nicht sein Prompt, erzwingt, dass erst die
Kriterien feststehen und von einer Person bestätigt sind, dass ein zweiter
Agent die Szenarien schreibt, dass jede Stufe und jeder Zweig von einem
Szenario erreicht wird und dass jede absichtlich falsch gemachte Kopie des
Codes von mindestens einem Szenario bemerkt wird. Erst dann ist ein Vorschlag
`ready`. Eine Person mit der Rolle `publisher` liest die Vorlage (Kriterien,
Szenarien als Geschichten, Code-Diff, geänderte Felder, erweiterte Rechte,
Diagramm, Abdeckung, Gegenproben) und veröffentlicht oder lehnt ab. Der
Assistent selbst kann weder bestätigen noch veröffentlichen. Ein Beispiel
(Rechnungsfreigabe, Betragsgrenze) läuft von Anfang bis Ende gegen den
echten Server.

## Releases

| Version | Inhalt |
| --- | --- |
| `workflow/v0.9.0` | Zusammen mit Phase 2.2b. Fälle, Kriterien, Vorschläge, Prüfung, Vorlage und Veröffentlichen in Engine, API (`/v1/authoring`, `/v1/proposals`) und CLI (`workflow case`, `workflow proposal`, `workflow propose-check`); Packs `author` und `author.scenarios`; Rollen `author` und `publisher` (und `replay` aus 2.2b); `Options.Authoring` ist opt-in. Migrationen 0025 bis 0027 (0025 Wiederholungen, 0026 Fälle und Vorschläge, 0027 Art des Idempotenzschlüssels). Dazu die Korrektur aus 2.5 (`forgotten_at`). |

Es gibt keine Core-Änderung und keinen Core-Release. Kein Prompt hat sich
geändert; die Goldens sind byte-gleich. Der Release ist Sache des Team Leads.
Der Plan sah erst `v0.10.0` vor; weil `main` schon die Authoring-Grundlage
(Migration 0026) trug, hätte ein Tag nur für 2.2b halb Gebautes ausgeliefert.

## Was jetzt geht

- **Fall eröffnen:** Ein Prinzipal mit `author` nennt Absicht und Kriterien
  (`K1`, `K2`, …). Die Kriterien haben einen Hash.
- **Kriterien zuerst:** Eine Person mit `publisher`, nicht die, die den Fall
  eröffnet hat, bestätigt den Hash, den sie gelesen hat. Ändern sich die
  Kriterien, ist die Bestätigung hinfällig (`409`). Szenarien sind vorher
  nicht möglich. Spätere Kriterien sind als `added_after_freeze` markiert.
- **Zweiter Agent für Szenarien:** Wer ein Szenario des Falls schrieb, darf
  den Vorschlag nicht machen (`403`). Szenarien nennen die Kriterien, die sie
  belegen.
- **Vorschlag und Prüfung:** Die Engine läuft selbst:
  - Grundlage (Szenarien bestehen),
  - jedes Kriterium hat ein bestandenes Szenario,
  - Abdeckungspflicht: jede Stufe und jeder Ausgang eines Zweigs oder einer
    Freigabe wird erreicht, Leerlauf zählt als nicht abgedeckt,
  - Gegenproben: vier Arten absichtlich falscher Kopien (`when` negiert,
    `>` zu `>=`, Freigabe auf `true`, Aufruf entfernt) müssen jeweils von
    einem Szenario getötet werden.

  Ein Überlebender blockiert den Vorschlag. Es gibt keinen Override; der Weg
  heraus ist ein Szenario.
- **Vorlage:** `GET /v1/proposals/{id}` oder `workflow proposal show --text`.
  Sie zeigt auch, was der Vorschlag *erweitert* (Packs, unumkehrbare
  Rechte, Grenzen, Rechte über angeheftete Agents) und ob sich die Richtlinie
  seit der Prüfung geändert hat.
- **Veröffentlichen:** In einer Transaktion: nächste Version der Definition,
  Auslöser und Beobachtung der Basis übernommen, Agents auf `name@version`
  festgelegt, Fall geschlossen. Ist seit dem Vorschlag eine Version
  erschienen, wird der Vorschlag `stale` (Konflikt). Wer veröffentlicht, hat
  nicht vorgeschlagen.
- **Der Assistent im Prozess:** Er ruft die Engine direkt als `agent:<id>` mit
  `simulator` und `author` auf, nie als Admin, ohne HTTP-Token. Die Packs
  `author` und `author.scenarios` geben ihm Katalog, Skriptprüfung,
  Simulation, Abdeckung und Vorschlag. Externe Autoren (zum Beispiel ein
  CI-Bot) benutzen dieselben Methoden über HTTP.
- **Rollenregeln:** `CreatePrincipal` verweigert `author` zusammen mit
  `publisher`, `shadow` oder `replay`. Die letzte Kombination kam in diesem
  Bericht dazu: Wiederholungen lesen Produktionsdaten, und wer Code schreibt,
  soll sie nicht sehen (ADR-0034, wie bei `shadow`).

## Wie es funktioniert

- **Ein Vorschlag ist keine Version.** Fälle und Vorschläge haben eigene
  Tabellen (Migration 0026). Veröffentlicht wird über denselben Weg wie jede
  Definition (`PutDefinition`), in einer Transaktion mit dem Zustandswechsel.
- **Die Prüfung ist ein Job** auf der Simulationswarteschlange, im Speicher,
  mit einer Frist unter dem Job-Timeout. Wer wartet, bekommt den Abschluss als
  Signal (`authoring.checked`); die Engine sendet es in der Transaktion des
  Zustandswechsels, damit kein Weckruf verloren geht.
- **Namen mit `authoring.` gehören der Engine.** Die Bestätigung der Kriterien
  kommt von der Engine, nie von einem Signal, das ein Skript senden könnte.
- **Schreibzugriffe sind wiederholungssicher.** Ein `Idempotency-Key` ist an
  Art und Inhalt der Anfrage gebunden (Migration 0027) und wird in einer
  eigenen Transaktion beansprucht. Bestätigen, Veröffentlichen, Ablehnen und
  Schließen sind über den Zustand idempotent.
- **Der Assistent sieht keinen Code über den Fall** (`caseBrief` liefert keinen
  Code) und keine Schattenläufe: `simulator` sieht sie nicht, `author` auch
  nicht.

## Gemergte PRs

| PR | Inhalt |
| --- | --- |
| #137 | Prüfung eines Vorschlags: Pflichten, Gegenproben, Kriterien (PR1) |
| #138 | ADR-0034 (PR0) |
| #140 | Fälle, Kriterien zuerst, Rollen `author` und `publisher` (PR2) |
| #142 | Vorschläge, Prüfung in der Engine, Vorlage, Veröffentlichen (PR3) |
| #144 | API und CLI (PR4) |
| #145 | Packs für den Assistenten (PR5) |
| #148 | Beispiel: der Assistent schreibt eine Änderung der Rechnungsfreigabe von Anfang bis Ende (PR6) |
| dieser PR | Bericht, `author` + `replay` verweigert, keine Scheinänderung bei den Preisen in der Vorlage, ADR auf Working (PR7) |

Nebenbei kam #147 (ADR-0020 nennt Worker im Netz eines Kunden als Grund für
eine Änderung); er gehört nicht zu 2.6.

## Was die Reviews gefunden haben

Jeder Bau-PR wurde von einem unabhängigen Opus-Agent geprüft. Gefunden und vor
dem Merge behoben wurden:

- **#137 (Prüfung):**
  - Ein Abbruch durch den Aufrufer während der Gegenproben meldete `ready`.
  - Szenarien ohne `expect` zählten mit.
  - Lauter ungültige Gegenproben bestanden.
  - Eine leere Kriterienliste bestand.
- **#140 (Fälle und Rollen):**
  - Schreibzugriffe waren bei „mindestens einmal“ nicht idempotent; doppelte
    Kriterien hätten den Fall für immer blockiert.
  - Die Bestätigung ließ sich über Signale blockieren oder fälschen. Daraus
    wurden: Namen mit `authoring.` reserviert, Quelle `engine`, Zustellung
    rollt nie zurück.
  - Ein leeres `expect`.
  - Reihenfolge von 404 und 403 bei `CloseCase`.
- **#142 (Vorschläge, Veröffentlichen):**
  - Die Prüfung blieb über das Job-Timeout hinaus in `checking`.
  - Kriterien, die nach der Prüfung dazukamen, hinderten das Veröffentlichen
    nicht.
  - Reichweite wuchs über die Packs angeheftete Agents.
  - Ein geschlossener Fall ließ sich noch veröffentlichen.
  - Eine geänderte Richtlinie war in der Vorlage nicht zu sehen.
- **#144 (API und CLI):**
  - Ein wiederverwendeter `Idempotency-Key` gelang still mit anderem Inhalt.
    Jetzt Art plus Hash des Inhalts, Migration 0027.
  - Schlüssel mit `agent:` konnten Menschen vorab belegen.
  - Der Autor konnte seinen eigenen Vorschlag ablehnen.
- **#145 (Packs):**
  - `reviseCriteria` löschte die Schnittstelle.
  - Erfolgreiche Schreibzugriffe konnten an der Ergebnisgröße scheitern und
    wurden dann doppelt geschrieben.
  - Agents konnten in Fälle anderer Instanzen schreiben.
  - `simulate` und `coverage` waren nicht `Untrusted`.
- **#148 (Beispiel):** Runde 1 hatte zwei Blocker: einen Überlebenden an der
  Grenze und K3 ohne bestandenes Szenario. Von 11 Gegenproben fingen 10 an,
  nach Runde 2 alle 11.

Jede Schutzregel hat eine Gegenprobe: Regel entfernen, ein Test wird rot.

## Abweichungen vom Plan

- **Release `v0.9.0` zusammen mit 2.2b** statt `v0.10.0` (siehe oben).
- **Migration 0027** kam dazu (Art des Idempotenzschlüssels).
- **`author` + `replay` verweigert** (nicht im Plan).
- **Keine Härtung:** Die Modell-Probe (2.2a) braucht einen API-Schlüssel;
  Schritt 5 aus Abschnitt 16 entfällt.
- **PR1 begann früh,** parallel zu 2.2b, statt danach.

## Arbeitsweise und was schiefging

Geplant hat ein Opus-Agent, gebaut haben Sonnet-Agents in eigenen Worktrees,
geprüft hat jeden Bau-PR ein Opus-Agent. Gemergt wurde nur bei grüner CI.

- **Parallelarbeit:** 2.6 PR1 startete früh neben 2.2b. Die Konflikte, die
  daraus entstanden, wurden durch Rebase gelöst.
- **Agents liefen nach ihrem Bericht weiter** und wurden gestoppt, nachdem ihre
  Arbeit gepusht war.
- **Die meisten Befunde** kamen aus Reviews und aus Gegenproben, nicht aus dem
  ersten Bau: Lesen bestätigte jedes Mal die falsche Antwort, Ausführen fand
  sie.

## Zahlen

- Über die sieben Bau-PRs (#137, #138, #140, #142, #144, #145, #148): rund
  11 550 neue und 770 gelöschte Zeilen (Summe der Einzel-PRs, mit Tests,
  Beispiel und Docs).
- 118 neue Testfunktionen in diesen PRs.
- Drei Migrationen (0025 bis 0027, davon 0025 aus 2.2b), ein Release, keine
  Core-Änderung.
- 11 Gegenproben im Beispiel, davon 10 in Runde 1 gefangen, alle 11 in Runde 2.

## Offene Punkte

- **Freigaben in `all()` und `race()`** lassen sich nicht auf `true` mutieren.
  Die Abdeckung fängt die Lücke, die Gegenprobe läuft nicht.
- **Keine Härtung:** Modell-Probe (2.2a) braucht einen Schlüssel.
- **Isolation des Szenario-Schreibers über HTTP** bindet nur Agents, nicht
  fremde Prinzipale mit beiden Rollen.
- **Phase 2.7 ist geplant:** Herkunft an jeder Instanz, die Engine als
  MCP-Server.
- **Exportierte Wiederholungsfälle** laufen als normale Simulationen und
  würden Produktionsdaten in Berichte tragen, die der Simulator sieht. Das
  wird in 2.7 entschieden.
