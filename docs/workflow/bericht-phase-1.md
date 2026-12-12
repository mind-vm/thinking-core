# Bericht: Phase 1 der Workflow-Engine — der Engine-Kern

Stand: 12.12.2026 · Grundlage: [Fachkonzept](fachkonzept.md) §14,
[Bericht Phase 0](bericht-phase-0.md)

## Ergebnis in einem Absatz

Die Engine existiert und läuft. `workflow/` ist ein eigenes Go-Modul auf
Postgres und River. Es betreibt viele Agents parallel, jeden Schritt in einer
eigenen Transaktion mit Epoch-Fencing.

- **Warten ohne Ressourcen:** Freigaben, Rückfragen und Timer belegen keinen
  Prozess.
- **Kosten und Fairness:** Budget pro Agent und Tenant und eine Begrenzung
  gleichzeitiger Phasen pro Tenant.
- **Bedienung:** eine HTTP-API mit SSE-Stream und ein Binary `workflow` mit
  Docker- und Compose-Setup.
- **Das Kernversprechen ist durch einen Test belegt.** Ein Worker wird mitten
  in einer Phase per `SIGKILL` beendet. Ein neuer Worker schließt den Agent ab,
  jeder Seiteneffekt ist genau einmal gelaufen, und es gab keinen zusätzlichen
  LLM-Aufruf.

## Releases

| Version | Inhalt |
| --- | --- |
| `v0.10.0` | Core nach Phase 0: Zustandsmaschine, Prüfstelle, Suspend, Breaking Changes |
| `ext/mcp/v0.2.0` | MCP-Modul auf `v0.10.0` angehoben |
| `v0.10.1` | Patch: der Redactor erkennt Secrets auch in JSON-escapter Form |

Der Bench für `v0.10.0` steht noch aus, so mit dir vereinbart.

## Gemergte PRs

| PR | Inhalt | Umfang |
| --- | --- | --- |
| [#48](https://github.com/mind-vm/thinking-core/pull/48) | Core: Argumente in der Freigabeanfrage; Contract-Test für den Antwort-Cache | +282/−3 |
| [#49](https://github.com/mind-vm/thinking-core/pull/49) | Modul `workflow/`, Migrationen, eine Test-Datenbank pro Test aus einem Template | +648/−2 |
| [#50](https://github.com/mind-vm/thinking-core/pull/50) | Postgres-Stores und eine gepufferte `Phase`, die beim Commit in einer Transaktion schreibt | +1181/−7 |
| [#51](https://github.com/mind-vm/thinking-core/pull/51) | `ext/mcp` auf `v0.10.0` | +3/−1 |
| [#52](https://github.com/mind-vm/thinking-core/pull/52) | Worker `agent_phase`, Lebenszyklus, Einordnung der Ergebnisse, Fencing, Kill | +2914/−3 |
| [#53](https://github.com/mind-vm/thinking-core/pull/53) | Freigaben, Rückfragen, Steuerbefehle, Policy, Ablauf, Sweep | +1883/−28 |
| [#54](https://github.com/mind-vm/thinking-core/pull/54) | Core: Redaction JSON-escapter Secrets | +162/−0 |
| [#55](https://github.com/mind-vm/thinking-core/pull/55) | Budget, Begrenzung pro Tenant, Obergrenzen in der Prüfstelle | +805/−15 |
| [#56](https://github.com/mind-vm/thinking-core/pull/56) | HTTP-API, SSE, Binary, Docker/Compose, schnelle Freigabe nach Absturz | +2623/−3 |

## Was ein Review vor dem Merge noch gefunden hat

Für die nebenläufigen Teile (#52, #53) habe ich zusätzlich zu meiner Prüfung
einen unabhängigen Review mit Opus laufen lassen. Die Tests waren jeweils schon
dreimal mit `-race` grün. Trotzdem fand der Review diese Fehler, die alle vor
dem Merge mit Tests behoben wurden:

- **#52:**
  - Eine Zeitüberschreitung beim LLM-Aufruf wurde nicht als solche erkannt und
    endlos wiederholt.
  - Nach dem letzten Versuch blieb ein Agent ohne Job auf `running` hängen.
  - Ein Job konnte länger laufen, als `JobTimeout` erlaubt.
  - Eine Nachricht ging verloren, wenn ihre Phase verworfen wurde.
  - Eine Nachricht, die während einer Phase eintraf, wurde nie verarbeitet.
  - Ein alter Job konnte den Kill-Eintrag seines Nachfolgers löschen.
- **#53:**
  - Eine Freigabe konnte ihren Ablauf-Timer bei Pause und Resume für immer
    verlieren.
  - In `agents.suspension`, `pending_resume` und `inputs.answer` lagen Secrets
    unredigiert.
  - Resume startete eine überflüssige Run.
- **Core (#54):** Ein Secret mit `&`, `<`, `>` oder `"` entging dem Redactor,
  sobald es in JSON stand. Das ging als Patch `v0.10.1` raus.

In meinen eigenen Reviews kamen zwei Dinge dazu:

- **#55:** Bei unlesbarem Pricing wäre ein Agent ganz ohne Kostenmessung
  gelaufen. Jetzt wird so eine Definition schon beim Speichern abgelehnt, und
  zur Laufzeit wird der Agent pausiert.
- **#56:**
  - Ein abgestürzter Worker hätte einen Agent bis zu einer Stunde blockiert,
    weil River Jobs erst nach `RescueStuckJobsAfter` (Standard 1 h) neu
    vergibt. Jetzt geschieht das nach `JobTimeout + 1 min`.
  - Der erste E2E-Test bewies nur einen Neustart im Leerlauf. Jetzt gibt es
    einen echten Absturz mitten in einer Phase.

## Bewusste Abweichungen vom Fachkonzept

- **CI baut nur.** Die Engine-Tests brauchen Postgres und laufen lokal
  (`WORKFLOW_TEST_DATABASE_URL`), so wie der Rest des Repos. Die Entscheidung
  vom 03.09. für eine minimale CI wollte ich nicht nebenbei kippen.
- **`sessions` bleibt als eigene Tabelle.** `agents` verweist 1:1 darauf, weil
  der Contract des `SessionStore` sie braucht.
- **Freigaben sind wiederverwendbar** pro (Session, Funktion, Schlüssel) und
  nicht einmalig. Einmal-Freigaben kommen in 1.1.
- **Nachrichten warten, bis die Run endet.** Eine Nachricht an einen laufenden
  oder wartenden Agent kommt erst danach an, weil der Core keinen User-Step
  mitten in einer Run kennt.
- **Ein pausierter Agent mit offener Freigabe** lässt sich erst nach `Resume`
  entscheiden. `Resume` stellt das Warten dann direkt wieder her.
- **Ohne Pricing kostenlos:** Eine Definition ohne Pricing wird für Kosten nicht
  gemessen, gedacht für freie oder lokale Modelle.

## Arbeitsweise und was schiefging

- **Ablauf wie in Phase 0:** Pläne mit Opus, Umsetzung mit Sonnet in getrennten
  Worktrees, und jeder PR von mir selbst gegen eine lokale Postgres-Instanz
  verifiziert.
- **PR #51 zu früh gemergt.** Er wurde gemergt, bevor seine Checks überhaupt
  angelaufen waren. Die CI auf `main` war danach grün, und erst dann habe ich
  `ext/mcp/v0.2.0` gesetzt. Seitdem wartet das Merge-Skript ausdrücklich auf
  ein `pass`.
- **Tests liefen in der gemeinsamen Datenbank.** Ein Umsetzer bemerkte, dass
  seine E2E-Subprozesse in der gemeinsamen `postgres`-Datenbank statt in der des
  Tests liefen, und behob das selbst.
- **Eine Zahl ohne Test durchgerutscht.** Ein anderer Umsetzer meldete den
  Docker-Build als erfolgreich, ohne den Exit-Code geprüft zu haben. Ich habe
  das nachgeholt; der Build war grün.

## Offene Punkte

1. **Bench.** Der Bench für `v0.10.x` steht noch aus. Er braucht einen
   API-Zugang (`~/.config/thinking-core/bench.env`).
2. **Engine-Tests nicht in der CI.** Wenn du einen Postgres-Service in der CI
   willst, ist das ein kleiner PR. Die Entscheidung liegt bei dir.
3. **Rescue-Takt.** Die Wiederaufnahme nach einem Absturz hängt am 30-s-Takt
   von Rivers Rescuer, den River v0.51.2 nicht konfigurierbar macht. Im
   ungünstigsten Fall dauert sie also `JobTimeout + 1 min + 30 s`.
4. **Compose-Stack nicht hochgefahren.** Geprüft sind nur `docker compose
   config` und der Image-Build.
5. **Phase 1.1** (aus dem Plan):
   - Outbox und Taint-Prüfung;
   - Injection-Korpus in der CI;
   - Worker als eigener Prozess mit cgroup;
   - AST-Prüfung als `ScriptCheck`;
   - `FuncSpec.Replayed`, sobald die Engine Host-Packs anbietet;
   - Einmal-Freigaben und Nachrichten mitten in einer Run;
   - Webhooks und ein Rollenmodell für Freigaben;
   - OTel pro Phase.
