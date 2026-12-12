# Bericht: Phase 1.1 der Workflow-Engine — Härtung

Stand: 12.12.2026 · Grundlage: [Fachkonzept](fachkonzept.md) §14,
[Bericht Phase 1](bericht-phase-1.md)

## Ergebnis in einem Absatz

Phase 1.1 schließt die Lücken, die die ausgelieferte Engine noch hatte. Es gibt
keine neue Grundfunktion, aber jede Zusage der Engine hält jetzt auch in den
Fällen, in denen sie vorher brach:

- **Effekte genau dann, wenn die Phase committet hat:** über eine Outbox mit
  stabilem Schlüssel statt „mindestens einmal, vielleicht doppelt“.
- **Eine Freigabe gilt für genau einen Aufruf**, nicht mehr für jeden
  späteren gleichen Aufruf in der Session.
- **Prompt-Injection:** Eine erlaubte Sendung an eine Adresse, die nur aus
  fremdem Text stammt, braucht eine Person. Ein Code-Check weist `eval` und
  Prototyp-Zugriffe ab, bevor ein Skript läuft.
- **Freigeben dürfen nur Berechtigte:** Prinzipale mit Rollen statt eines
  frei setzbaren `X-Actor`.
- **Ein Agent, der Worker abstürzen lässt, wird gestoppt**, statt reihum
  jeden Worker mitzureißen; Worker beenden sich selbst vor dem OOM-Kill.
- **Jemand erfährt, dass eine Freigabe wartet:** signierte Webhooks.
- **Nachvollziehbarkeit:** ein Trace pro Run, ein Span pro Phase und pro
  Pack-Aufruf.
- **Ein Injection-Korpus in der CI** prüft das alles gegen ein absichtlich
  bösartiges Skript-Modell.

## Releases

| Version | Inhalt |
| --- | --- |
| `v0.11.0` | Core: `FuncSpec.Untrusted` markiert Ergebnisse, die Dritte geschrieben haben (fetch, http, Suche, MCP, Browser-Lesefunktionen). Additiv, kein Prompt geändert. |
| `workflow/v0.2.0` | Engine mit allem aus Phase 1.1. Bricht die Go-API von `v0.1.0` (siehe unten). |

Weil sich kein Prompt geändert hat, ist für `v0.11.0` kein Bench fällig. Der
Bench für `v0.10.x` steht weiterhin aus.

## Gemergte PRs

| PR | Inhalt | Umfang |
| --- | --- | --- |
| [#58](https://github.com/mind-vm/thinking-core/pull/58) | CI: Engine-Tests gegen Postgres; ein übersprungener Test lässt den Job scheitern. Dazu ein Deadlock-Fix in `migrate` | +73/−10 |
| [#59](https://github.com/mind-vm/thinking-core/pull/59) | Core (C1): `FuncSpec.Untrusted` | +112/−1 |
| [#60](https://github.com/mind-vm/thinking-core/pull/60) | W4a: eine `Phase` hält Cache-Einträge bis zum Commit zurück | +188/−11 |
| [#61](https://github.com/mind-vm/thinking-core/pull/61) | W2: AST-Check vor jedem Skript | +529/−1 |
| [#62](https://github.com/mind-vm/thinking-core/pull/62) | W1: Einmal-Freigaben, außer für Hosts | +340/−14 |
| [#63](https://github.com/mind-vm/thinking-core/pull/63) | W6: Prinzipale mit Rollen entscheiden Freigaben | +586/−60 |
| [#64](https://github.com/mind-vm/thinking-core/pull/64) | W3: Absturzschutz und Speicher-Watchdog, Worker als eigener Dienst | +478/−8 |
| [#65](https://github.com/mind-vm/thinking-core/pull/65) | W4b: Outbox für Effects | +1393/−15 |
| [#66](https://github.com/mind-vm/thinking-core/pull/66) | W5: Taint-Prüfung | +537/−9 |
| [#67](https://github.com/mind-vm/thinking-core/pull/67) | W7: signierte Webhooks mit SSRF-Schutz | +1222/−3 |
| [#68](https://github.com/mind-vm/thinking-core/pull/68) | W9: Injection-Korpus | +566/−0 |
| [#69](https://github.com/mind-vm/thinking-core/pull/69) | W8: OpenTelemetry pro Run und Phase | +704/−33 |
| [#70](https://github.com/mind-vm/thinking-core/pull/70) | D1: Fachkonzept, ADR-0024 (Outbox), ADR-0022 revidiert, dieser Bericht | Doku |

## Was die einzelnen Teile jetzt garantieren

- **Outbox (#60, #65).** Ein `Effect` führt im Skript nichts aus, sondern legt
  eine Absicht ab und gibt eine Quittung `{id, status: "queued"}` zurück. Die
  Absicht wird in derselben Transaktion wie die Phase geschrieben; ein
  River-Job stellt danach zu, mit dem Schlüssel `agentID:seq:index` für die
  Gegenseite. Wird die Phase gefenced, verworfen oder zurückgerollt, gibt es
  weder Absicht noch Zustellung. Ein Sweep reiht Einträge neu ein, deren Job
  verloren ging. Weicht ein Skript beim erneuten Lauf von einer schon
  festgeschriebenen Absicht ab, wird der Agent mit Begründung gestoppt, statt
  die neue stillschweigend zu verwerfen. Der Beweis ist ein E2E-Test: Der
  Worker wird nach dem Effect-Aufruf, aber vor dem Commit per `SIGKILL`
  beendet, und am Ende gibt es genau eine Zustellung.
- **Einmal-Freigaben (#62).** Ein Ja deckt den einen Aufruf, über alle
  Wiederholungen seines Skripts hinweg, und sonst nichts. Ausnahme sind
  Funktionen, deren Freigabe ein Host ist (`fetch`, `allowUrls`): Ein
  freigegebener Host bleibt für den Agent freigegeben. MCP-Tools fragen jetzt
  bei jeder Nutzung.
- **Taint (#59, #66).** Eine erlaubte Irreversible-Funktion wird zur Freigabe,
  wenn ihr Ziel (Adresse, Host) in Text vorkommt, den eine `Untrusted`-Funktion
  geliefert hat, aber in keinem Text einer Person. Geprüft wird über die ganze
  Geschichte des Agents, weil `state` über Runs hinweg trägt. Die Begründung
  nennt die Quelle, zum Beispiel `readInbox`.
- **Code-Check (#61).** Geprüft wird das Skript in der Form, in der die Sandbox
  es ausführt. Ein Treffer kostet das Modell einen Zug, mit einem Hinweis, was
  es stattdessen schreiben soll. Ist der Check selbst fehlerhaft, lässt er das
  Skript durch, statt den Worker abstürzen zu lassen: Die Laufzeit-Sperren
  sind die erste Linie, der Check die zweite.
- **Rollen (#63).** Das Tenant-Token ist Admin. Prinzipale haben eigene Tokens
  und Rollen, und Regeln in der Tenant-Policy legen fest, welche Rolle welche
  Funktion oder Klasse freigeben darf. `X-Actor` zählt nur noch beim
  Tenant-Token.
- **Absturzschutz (#64).** Jede Phase wird beim Start gezählt und bei jedem
  geordneten Ende wieder abgezogen, auch beim Shutdown; ein Commit setzt den
  Zähler auf null. Ein Agent, dessen Phasen mehr als `MaxCrashes` (Standard 3)
  Worker getötet haben, wird gestoppt. Ein Worker mit Speicherlimit beendet
  sich bei 90 % selbst (Exit 3).
- **Webhooks (#67).** Die Zustellzeilen entstehen in der Transaktion des
  Ereignisses, also nur für Ereignisse, die es wirklich gibt. Signiert mit
  HMAC-SHA256, mit Wiederholung unter gleicher `Webhook-Id`. Der Standard-Client
  prüft die tatsächlich gewählte IP (auch nach DNS-Rebinding), folgt keinen
  Redirects und verlangt https.
- **Tracing (#69).** Ein Trace pro Run über alle Prozesse hinweg. Spans für
  Phase, Pack-Aufruf, Commit, Effect-Zustellung und Webhook. Argumente und
  Ergebnisse landen nie in Spans, Fehler laufen durch den Redactor.
- **Injection-Korpus (#68).** 16 Fälle als Daten. Für jede Schutzschicht wurde
  geprüft, dass ihr Abschalten genau ihre Fälle scheitern lässt: Taint
  (3 Fälle), Code-Check (2), Host-Allowlist (1), Freigabepflicht (6),
  Redaction (1). Keine Abwehr hat versagt.

## Was Reviews und die CI vor dem Merge gefunden haben

- **Der neue CI-Job fand beim ersten Lauf einen echten Fehler (#58).**
  Mehrere gleichzeitige Migrationen über einen kleinen Pool blockierten sich
  gegenseitig: Jeder Wartende hielt eine Verbindung, und der Lock-Halter
  brauchte eine weitere. Lokal fiel das wegen mehr CPU-Kernen nie auf. Der
  Test nutzt jetzt einen Pool mit zwei Verbindungen und hängt ohne den Fix
  überall.
- **Unabhängiger Opus-Review der Outbox (#65)** bestätigte die Kernzusage und
  fand trotzdem:
  - Ein abweichender Wiederholungslauf hätte eine Absicht stillschweigend
    verworfen: Das Skript hätte eine Quittung für einen Effect bekommen, der
    nie zugestellt wird. Jetzt wird der Agent mit Begründung gestoppt.
  - Ein Hard-Kill während einer laufenden Zustellung hätte den Eintrag als
    `cancelled` markiert, obwohl zugestellt wurde.
  - `EffectTimeout` größer als `JobTimeout` hätte jede Zustellung an einem
    langsamen Empfänger scheitern lassen.
  - Ein Effect namens `sleep` oder `input` hätte die eingebaute Funktion
    stillschweigend überschrieben.
  - Ein Test war wirkungslos, und der wichtigste Fall (Effect, danach Suspend
    im selben Skript) hatte keinen Test.
- **Meine eigenen Reviews:**
  - #65: Stirbt ein Worker beim letzten Zustellversuch, wäre der Eintrag für
    immer `pending` geblieben. Dafür gibt es jetzt den Sweep.
  - #61: Der Code-Check läuft per Reflection über den AST; eine Panic hätte
    den ganzen Worker gerissen. Jetzt fängt er sie ab und lässt durch.
  - #59: Auch `browser.ask` und `browser.askMarks` sind `Untrusted`, weil ihre
    Antwort aus dem Seiteninhalt stammt.
  - #66: Nachweis verlangt, dass die Tests ohne die Prüfung scheitern (taten
    sie: drei Tests).
  - #61: Nachweis verlangt, dass der Engine-Test ohne die Verdrahtung scheitert.
- **Ein Test-Rennen, das nur die CI zeigte (#65).** Ein Test startete den
  Worker und rief die Phase danach selbst auf; der Worker war schneller, und
  der direkte Aufruf wurde zu Recht gefenced. Am Code lag es nicht.

## Bewusste Abweichungen vom Fachkonzept

Stehen ausführlich im [Fachkonzept §0](fachkonzept.md). Die wichtigsten:

- Taint gilt über die ganze Geschichte des Agents und eskaliert nur erlaubte
  Irreversible-Aufrufe; External-Aufrufe nicht, weil ein erlaubter Host als
  Ziel vertrauenswürdig ist. Antworten auf `ask()` zählen als vertrauenswürdig,
  Ergebnisse von `Sensitive`-Funktionen sieht die Prüfung nicht.
- Webhooks laufen über eine Zeilen-Queue in der Transaktion des Ereignisses,
  nicht über River.
- Nur Funktionen, die als `Effect` registriert sind, gehen durch die Outbox.
  Andere Irreversible-Packs bleiben „mindestens einmal“; die Engine warnt im
  Log.
- Nachrichten an Agents (`POST …/messages`) sind Admin-only.

## Breaking Changes in `workflow/v0.2.0`

- `Decision.By` ist ersetzt durch `Decision.Actor`, und `Engine.Answer` nimmt
  einen `Actor`.
- `X-Actor` gilt nur mit dem Tenant-Token; Prinzipale bekommen 403 auf
  Admin-Routen.
- Freigaben gelten einmal; mehr Rückfragen, besonders bei MCP-Tools.
- Neue `Options`: `Effects`, `EffectWorkers`, `EffectTimeout`, `MaxCrashes`,
  `WebhookClient`, `TracerProvider`.
- `serve` hat einen Speicher-Watchdog; der Compose-Stack ist in Server und
  Worker geteilt.
- Migrationen 0005–0009, nur vorwärts.

## Arbeitsweise und was schiefging

- **Ablauf wie zuvor:** Plan mit Opus, Umsetzung mit Sonnet in getrennten
  Worktrees, bis zu sechs Agents parallel. Jeder PR wurde von mir reviewt und
  nur bei grüner CI gemergt, die CI inklusive Postgres.
- **Falsche Statusmeldung.** Ich habe dir einmal gemeldet, W4a sei fertig,
  bevor der Agent berichtet hatte. Ich habe das in der nächsten Nachricht
  korrigiert.
- **Konflikte durch parallele Arbeit.** Mehrere PRs ergänzten dieselbe README
  und dieselbe Go-API. Ein PR (#66) wurde nach dem Rebase rot, weil er noch
  das von #63 entfernte `Decision.By` nutzte. Die CI hat das gefangen, ich habe
  es behoben.
- **Ein Konfliktmarker** landete in einem Zwischencommit von #61; der PR wurde
  deshalb als Squash gemergt.
- **`pkill -f workflow.test`.** Ein Agent hat bei den Gegenproben alle
  laufenden Testprozesse beendet und damit womöglich Testläufe anderer Agents
  abgebrochen. Der betroffene Agent hat seine Tests danach wiederholt.

## Offene Punkte

1. **Bench.** Für `v0.10.x` weiter offen; er braucht API-Zugang
   (`~/.config/thinking-core/bench.env`). Für `v0.11.0` ist keiner nötig.
2. **Compose-Stack und OTLP-Export sind jetzt erstmals gelaufen.** Mit
   einem lokalen Fake-LLM liefen Postgres, API-Server und Worker als eigene
   Container. Der Worker las sein Limit von 1 GiB aus der cgroup, und ein
   Agent lief über die API bis `completed`. Ein Worker-Prozess hat seine
   Spans per OTLP/HTTP an einen lokalen Empfänger geschickt: Phase,
   Pack-Aufruf, Commit, LLM-Aufruf. Einen echten Collector oder ein echtes
   Modell gab es dabei nicht.
3. **Docker auf diesem Rechner** hat keine freien Adressbereiche für neue
   Netze mehr (`all predefined address pools have been fully subnetted`).
   Für den Test habe ich ein eigenes Subnetz gesetzt, statt deine Netze
   aufzuräumen. `docker network prune` würde das beheben, ist aber deine
   Entscheidung.
4. **Zurückgestellt** (Fachkonzept §14):
   - Nachrichten mitten in einer Run (braucht einen Prompt-Step im Core und
     dann einen Bench);
   - `FuncSpec.Replayed`;
   - Betragsgrenzen und Vier-Augen-Prinzip;
   - ein Prozess pro Skript;
   - Blobs, `/replay`, Aufbewahrung;
   - Queues pro Tarif, Token-Bucket pro Provider.
5. **Kleinere bekannte Grenzen:**
   - Ein Zustellversuch, der beim Shutdown abgebrochen wird, zählt als Versuch.
   - Webhook-Secrets liegen im Klartext, weil sie zum Signieren gebraucht
     werden.
   - Effect-Argumente liegen unredigiert in der Outbox, weil `Deliver` sie
     braucht; Secrets gehören in die Closure von `Deliver`.
