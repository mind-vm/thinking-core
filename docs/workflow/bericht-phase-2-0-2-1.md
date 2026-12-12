# Bericht: Phase 2.0 und 2.1 der Workflow-Engine — Simulation

Stand: 12.12.2026 · Grundlage: [Fachkonzept Phase 2](fachkonzept-phase-2.md),
[Bericht Phase 1.1](bericht-phase-1-1.md)

## Ergebnis in einem Absatz

Ein Agent lässt sich jetzt gefahrlos ausprobieren. Ein Szenario legt Eingabe,
Modellantworten und die Antworten der Funktionen fest. Die Engine führt den
Agent dann mit ihrem eigenen Loop, ihrer Policy, Taint-Prüfung und
Freigabelogik aus, aber kein Aufruf erreicht die echte Welt. Heraus kommt ein
Bericht mit jedem Aufruf, jeder Freigabe, die gefragt worden wäre, jedem
Effekt, der rausgegangen wäre, und dem Ergebnis der Erwartungen. Das geht
offline (`workflow simulate`) und über die API (`POST /v1/simulations`), wo
der spätere Assistent es nutzen wird.

- **Ausfallsicher:**
  - Eine schreibende oder nach außen gehende Funktion ohne Simulation wird
    abgelehnt, nie echt ausgeführt.
  - Zusätzlich ersetzt die simulierte Sandbox alle echten Handler außer bei
    reinen Rechenfunktionen durch Sperren, sodass auch ein Fehler im Gate
    nichts Echtes auslöst.
- **Isoliert:** Eine Simulation über die API schreibt nur in ihre eigenen
  Tabellen. Der Test zeigt 0 Zeilen in 13 Tabellen der Agents, darunter
  Outbox, Events und Webhooks.
- **Glaubwürdig:**
  - Der Injection-Korpus läuft durch Simulator und echte Engine, und beide
    kommen in allen 16 Fällen zum selben Ergebnis.
  - Schaltet man eine Schutzschicht ab, scheitern in beiden Hälften dieselben
    Fälle.
- **Kein Prompt hat sich geändert**, deshalb ist kein Bench nötig.

## Releases

| Version | Inhalt |
| --- | --- |
| `v0.12.0` | Core: Simulation im Gate ([ADR-0025](../adr/0025-simulation-is-a-gate-seam-that-fails-closed.md)), `FuncSpec.Simulate`/`NoSimulation`, `SimState`, `Config.Entropy`; Simulationen für alle eingebauten Packs, mit virtuellem Workspace |
| `workflow/v0.3.0` | Engine: Szenario-Format, Treiber, Bericht v1, `workflow simulate`, Simulationen als Jobs über die API ([ADR-0026](../adr/0026-simulations-are-jobs-over-in-memory-runs.md)), Korpus im neuen Format |

## Gemergte PRs

| PR | Inhalt | Umfang |
| --- | --- | --- |
| [#71](https://github.com/mind-vm/thinking-core/pull/71) | Fachkonzept Phase 2 | Doku |
| [#72](https://github.com/mind-vm/thinking-core/pull/72) | S2: Szenario-Format, Bericht v1, Erwartungen | +2163/−0 |
| [#73](https://github.com/mind-vm/thinking-core/pull/73) | S1: Loop aus Teilen statt aus der Postgres-Engine | +179/−32 |
| [#74](https://github.com/mind-vm/thinking-core/pull/74) | C1: Simulation im Gate, ausfallsicher | +1305/−17 |
| [#75](https://github.com/mind-vm/thinking-core/pull/75) | S3a: Antworten, geskriptetes Modell, virtuelle Uhr | +587/−0 |
| [#76](https://github.com/mind-vm/thinking-core/pull/76) | C2a: Simulationen für Sandbox- und Browser-Packs | +357/−82 |
| [#77](https://github.com/mind-vm/thinking-core/pull/77) | Konzept: Das Diagramm ist die Sicht des Kunden | Doku |
| [#78](https://github.com/mind-vm/thinking-core/pull/78) | C2b: Simulationen für ext-Packs, virtueller Workspace | +844/−54 |
| [#79](https://github.com/mind-vm/thinking-core/pull/79) | S3b: der Treiber `workflow.Simulate` | +1957/−12 |
| [#80](https://github.com/mind-vm/thinking-core/pull/80) | V1: Engine verlangt Core `v0.12.0` | +3/−3 |
| [#81](https://github.com/mind-vm/thinking-core/pull/81) | S4: `workflow simulate` | +507/−0 |
| [#82](https://github.com/mind-vm/thinking-core/pull/82) | S6: Injection-Korpus durch Simulator und Engine | +782/−433 |
| [#83](https://github.com/mind-vm/thinking-core/pull/83) | Ungültige Definitionen sind 400; Worker warnen bei fehlenden Packs | +47/−11 |
| [#84](https://github.com/mind-vm/thinking-core/pull/84) | Konzept: Diagramm und Live-Stand für Flowit vorbereitet | Doku |
| [#85](https://github.com/mind-vm/thinking-core/pull/85) | S5: Simulationen über die API als isolierte Jobs | +1711/−1 |
| #86 | Doku: dieser Bericht, Stand im Fachkonzept | Doku |

## Was Reviews vor dem Merge gefunden haben

- **Der Plan (Opus) fand beim Lesen des Codes zwei Stellen, die ohne Korrektur
  echte Zugriffe ausgelöst hätten:**
  - Argumentprüfungen von `editFile`, `writeFile` und `exec` lesen die echte
    Festplatte. Sie lesen in einer Simulation jetzt den virtuellen Workspace.
  - `browser.ask` war als reine Rechenfunktion eingestuft, liest aber die
    geöffnete Seite. Es ist jetzt `Read`.
- **Unabhängiger Opus-Review des Gates (#74)** bestätigte, dass kein
  schreibender Handler in einer Simulation laufen kann, und fand:
  - `ai()` und `aiJSON()` sind Rechenfunktionen, machen aber echte,
    kostenpflichtige Modellaufrufe und schicken Daten nach außen. Sie wären in
    einer Standard-Simulation echt gelaufen. Jetzt gilt im Core: Eine
    Rechenfunktion mit erklärter Haltung zur Simulation läuft nur echt, wenn
    der Host es erlaubt.
  - Die ADR behauptete, simulierte Ergebnisse würden immer gecacht. Für
    `Sensitive`-Funktionen stimmt das nicht; deren Simulationen müssen
    idempotent sein.
  - Eine geteilte Zufallsquelle hätte Läufe unwiederholbar gemacht.
- **Meine eigenen Reviews:**
  - #72: `world` nahm nur Strings auf; jetzt beliebiges JSON.
  - #76: `browser.sleep` hätte in einer Simulation echte Zeit gewartet.
  - #78: Der virtuelle Workspace nutzte `testing/fstest` im
    Produktionscode; jetzt ein eigenes kleines Dateisystem.
  - #81: Ein Tippfehler im Pack-Namen einer Definition wäre in einer
    Simulation nur als „Lücke“ aufgefallen; jetzt eine klare Fehlermeldung.
- **Gegenproben:** Jeder PR mit Sicherheitsbezug hat gezeigt, dass seine Tests
  ohne den Code scheitern, zum Beispiel:
  - C1 mit 800 Fällen in der Eigenschafts-Tabelle;
  - S3b mit 13 Gegenproben;
  - S6 in beiden Hälften des Korpus.

## Nebenbefund, behoben in #83

- **Ungültige Definitionen ergaben `500`.** Kaputtes Pricing oder ein
  fehlendes Modell beantwortete die API mit `500 internal error` statt mit
  `400` und einer Begründung.
- **Fehlende Packs werden jetzt gemeldet.** Ein Pack, das eine Definition
  nennt, das aber kein Worker bereitstellt, wurde stillschweigend übergangen.
  Jetzt warnt der Worker.
- **Mein erster Ansatz war falsch.** Ich wollte solche Definitionen schon beim
  Speichern ablehnen. Die E2E-Tests zeigten, dass das falsch ist: Die
  Verwaltung läuft oft über das Standard-Binary, das die Packs der Worker nicht
  kennt.

## Bewusste Abweichungen vom Fachkonzept

Stehen im [Fachkonzept Phase 2](fachkonzept-phase-2.md), Abschnitt
„Abweichungen, die ausgeliefert wurden“. Die wichtigsten:
- **Read nie echt:** Funktionen der Klasse Read laufen in Simulationen bis zum
  Schattenlauf nie echt.
- **Modell-Proben noch nicht:** `model: real` wird bis Phase 2.2 abgelehnt.
- **Eigenes Konto:** Simulationen haben ein eigenes Kostenkonto, das
  Agent-Budgets nie berührt.

## Arbeitsweise und was schiefging

- **Ablauf:** Plan mit Opus, Umsetzung mit Sonnet in eigenen Worktrees, bis
  zu drei Agents parallel. Jeder PR wurde reviewt und nur bei grüner CI
  gemergt. Für das Gate gab es einen unabhängigen Opus-Review.
- **Ein Merge-Aufruf brach ab.** Der Doku-PR #77 blieb deshalb eine Weile
  offen; ich habe ihn nachgeholt.
- **Fehlerhafte Prüfung beim Speichern.** Mein Fix für unbekannte Packs
  lehnte zunächst gültige Setups ab. Die E2E-Tests haben das vor dem Push
  gefangen.

## Offene Punkte

1. **Bench für `v0.10.x`:** steht weiter aus und braucht API-Zugang. Für
   `v0.11.0` und `v0.12.0` ist keiner nötig.
2. **Entscheidungen, die du bestätigen solltest:**
   - das eigene Simulationsbudget (Fachkonzept §24, Frage 4);
   - das Leitbeispiel Rechnungsfreigabe (§24, Frage 1).
3. **Kleinere Grenzen:**
   - Wartezeiten bis 1 s warten in einer Simulation noch echt.
   - Der Exit-Code 3 von `workflow simulate` hat keinen Test.
   - Simulationen werden nicht automatisch gelöscht.
   - Leere Ordner und Dateiinhalte, die kein gültiges UTF-8 sind, gibt es im
     virtuellen Workspace nicht.
4. **Nächste Phasen** laut Roadmap:
   - 2.2: Modell-Probe und Wiederholung echter Läufe;
   - 2.3: Workflows als Code;
   - 2.3a: Diagramm für Kunden und Flowit.
