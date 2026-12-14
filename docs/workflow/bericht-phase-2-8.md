# Bericht: Phase 2.8 der Workflow-Engine — Modell-Probe und offene Punkte

Stand: 14.12.2026 · Grundlage: [Fachkonzept Phase 2](fachkonzept-phase-2.md)
(„Abweichungen und Entscheidungen (Stand Phase 2.8)“),
[ADR-0036](../adr/0036-a-model-probe-runs-a-scenario-n-times-on-the-real-model-against-its-own-budget.md),
[ADR-0035](../adr/0035-the-engine-is-reachable-as-an-mcp-server-publishing-is-not-a-tool.md),
[Bericht Phase 2.7](bericht-phase-2-7.md)

## Ergebnis in einem Absatz

Ein Szenario kann jetzt N-mal gegen das echte Modell laufen und sagt am Ende,
ob die Häufigkeit reicht: `model: real` plus `probe: {runs: 20, pass: 18}`
ergibt „erfüllt“, „verfehlt“ oder „unvollständig“. Das geht offline mit
`workflow simulate --probe` und auf dem Server mit einem eigenen
Monatsbudget je Mandant, getrennt vom Schattenbudget; ohne gesetztes Budget
wird jede Probe abgelehnt. Live gemessen: `claude-haiku-5.5` erfüllte 20 von
20 für 0,0038 USD, `gpt-4o-mini` verfehlte mit 15 von 20 für 0,0067 USD
(abgeschnittene Firmennamen aus einem vom Modell geschriebenen regulären
Ausdruck). Dazu kommen MCP über HTTP (`serve --mcp`, Sitzung am Token),
Signale mit Cursor, Abdeckung über mehrere Simulationen, `ai` im Schattenlauf
nur noch, wenn die Engine es gebaut hat, und ein neuer Bench-Lauf. Sechs
Punkte sind mit Auslöser zurückgestellt.

## Releases

| Version | Inhalt |
| --- | --- |
| `workflow/v0.11.0` | Migration 0029 (`simulation_usage` mit Art im Schlüssel; bestehende Zeilen werden `shadow`); Szenarioformat `model: real` mit `probe`; `SimulationInput.Probe`; Probe-Budget (Standard NULL) und `workflow tenant probe-budget`; `workflow simulate --probe --max-cost-micros --parallel`; `serve --mcp`; `SignalsPage`, `SimulationsCoverage`, `GET /v1/simulations/coverage`; `Review.probes`. |

Kein Core-Release (Core v0.16.1), kein Prompt verändert. Verhaltensänderung
für Hosts, die das Pack `ai` überschreiben: Im Schattenlauf wird `ai` nur
freigegeben, wenn die Engine es selbst gebaut hat. Das Tag setzt der
Teamlead.

## Was jetzt geht

- **Probe offline:** `workflow simulate --probe --max-cost-micros N` mit
  `OPENAI_API_KEY` und `OPENAI_BASE_URL`. Ohne `--probe` werden Probe-Dateien
  aufgelistet und nicht ausgeführt. Die Definition braucht `pricing`, weil die
  Kosten daraus gezählt werden. Exit 3 heißt „unvollständig“, ein Preis fehlt
  ist Exit 2.
- **Probe auf dem Server:** `POST /v1/simulations` nimmt eine Probe an, mit dem
  Mandanten-Token oder der Rolle `simulator` (nur veröffentlichte Versionen).
  Der Datensatz trägt `probe: {required, verdict}`, der Verbrauch steht als
  Art `probe` im Konto. `workflow tenant probe-budget --tenant ID (--micros N
  | --clear)` setzt das Budget.
- **Der Vorschlag zeigt die Probe:** `Review.probes` listet die letzte Probe je
  festgelegter Agent-Version mit Datum. Die Vorschlagsprüfung selbst startet
  keine Probe, und MCP (`start_simulation`, `submit_scenarios`) lehnt sie ab.
- **MCP über HTTP:** `serve --mcp` hängt `/v1/mcp` an den Listener der API,
  standardmäßig aus. Ein Prinzipal je Token, Stufen je Sitzung über
  `?tools=`.
- **Signale mit Cursor:** `?after=` an der Signalliste und `SignalsPage`; auch
  über MCP erreichbar, was nach dem tausendsten Signal vorher fehlte.
- **Abdeckung über mehrere Simulationen:** bis zu 50 Ids, alle fertig und mit
  gleichem Stand, sonst wäre die Summe bedeutungslos.
- **Bench neu:** [docs/bench/04](../bench/04-after-the-loop-refactor.md): auf
  den fünf gemeinsamen Modellen vorher und nachher 115 von 120.

## Wie es funktioniert

- **Keine Probe ohne ausdrückliches Ja.** Geld wird nur ausgegeben, wenn der
  Aufrufer `SimulationInput.Probe` setzt. `Simulate` benutzt nie
  `Options.LLM`. Eine Datei mit `model: real` ohne `probe` wird weiter
  abgelehnt.
- **Rollen erzwingt die Engine.** Simulator oder Admin; `agent:` wird
  abgelehnt. Ein Entwurf bringt seine eigenen Preise mit, und das Budget wird
  in diesen Preisen gezählt, deshalb braucht eine Server-Probe eines Entwurfs
  den Mandanten-Token.
- **Unvollständig ist nicht verfehlt.** Ein Lauf, dem das Modell nicht
  antworten konnte (Budget, Anbieter), endet als Fehler und macht das Urteil
  „unvollständig“. Nur echte Fehlschläge des Szenarios zählen als „verfehlt“.
- **Ein Konto, zwei Arten.** `simulation_usage` unterscheidet `shadow` und
  `probe`; beide Budgets sind getrennt, das Konto ist eines. Das Zählen
  richtet sich nach der Preisliste der Definition, nicht nach der Rechnung des
  Anbieters.
- **`ai` nach dem Bauer.** Die Engine merkt sich, ob sie das Pack `ai` selbst
  gebaut hat (`loopEnv.ownAI`). Nur dann gibt der Schattenlauf `ai` frei; ein
  vom Host gebautes Pack bleibt gesperrt. Ein Test deckt den Fall „Engine-`ai`
  und Host-`ai`“ ab.
- **HTTP-Sitzung am Token.** Das SDK bindet die Sitzung an den Token; wer die
  Sitzungs-Id eines anderen mit eigenem Token vorlegt, bekommt 403. Der Token
  wird bei jedem Aufruf neu aufgelöst, ein Widerruf wirkt sofort. Origin und
  Host werden geprüft. Verifiziert mit einem echten HTTP-Client: 21 Werkzeuge,
  kein Werkzeug zum Veröffentlichen.

## Gemergte PRs

| PR | Inhalt |
| --- | --- |
| #157 | ADR-0036, Entscheidungen der Phase |
| #159 | `ai` im Schattenlauf nur freigegeben, wenn die Engine es gebaut hat |
| #160 | Signal-Cursor und Abdeckung über mehrere Simulationen |
| #158 | Bench neu, nach dem Umbau des Loops |
| #161 | Modell-Probe offline |
| #162 | MCP über HTTP, Sitzung am Token |
| #163 | Modell-Probe auf dem Server (Migration 0029, Budget, Konto mit Art) |
| dieser PR | Bericht, Fachkonzept, ADR-Stände |

## Was die Reviews gefunden haben

Jeder Bau-PR wurde von einem unabhängigen Opus-Agent geprüft. Gefunden und
vor dem Merge behoben:

- **#159:** nichts. Der Test „Engine-`ai` und Host-`ai` ergibt einen
  Baufehler“ kam später mit #161.
- **#161:**
  - Das `ai()` eines skriptierten Kindes wurde in einer Workflow-Probe
    freigegeben.
  - Eine vom Skript abgefangene Budgetablehnung zählte weiter als bestanden
    oder verfehlt; jetzt ist es ein Fehler und damit „unvollständig“.
  - Die CLI verlor bezahlte Berichte, wenn eine spätere Datei scheiterte.
    Jetzt laufen alle Prüfungen vor der ersten Ausgabe.
  - Eine Probe ohne Preis endete mit Exit 3; jetzt Exit 2.
  - Ein Anbieter ohne Angabe der Token hätte die Obergrenze wirkungslos
    gemacht; jetzt stoppt die Probe.
- **#162:**
  - Jede Sitzung wurde doppelt gebaut und protokolliert.
  - `--mcp-allowed-origins` versprach Zugriff aus dem Browser. Der ist nicht
    unterstützt und jetzt so dokumentiert; fehlerhafte Einträge brechen den
    Start ab.
  - Das SDK ruft `getServer` bei jeder Anfrage auf (beim Bauen gefunden).
  - `http.CrossOriginProtection` lässt GETs von fremden Origins durch;
    deshalb eine ausdrückliche Prüfung.
- **#163:** Ein Simulator konnte das Probe-Budget mit einem selbst bepreisten
  Entwurf umgehen. Server-Proben von Entwürfen brauchen jetzt den
  Mandanten-Token.

## Abweichungen vom Plan

- **Entwürfe nur mit Mandanten-Token** auf dem Server (Befund aus #163); der
  Plan erlaubte sie dem Simulator.
- **Ein Server je MCP-Sitzung, nicht je Anfrage** (Befund aus #162): Das SDK
  fragt bei jeder Anfrage nach dem Server; gebaut und protokolliert wird er
  jetzt nur einmal, beim Anlegen der Sitzung.
- **`--mcp-allowed-origins` ohne Browser-Zugriff**, anders als zuerst
  beschrieben.
- **Bench:** `gemini-3.5-flash-lite` wird vom Anbieter nicht bedient und fehlt
  im Vergleich.

## Arbeitsweise und was schiefging

Geplant hat ein Opus-Agent, gebaut haben Sonnet-Agents in eigenen Worktrees,
geprüft hat je Bau-PR ein Opus-Agent. Gemergt wurde nur bei grüner CI.

- **Echtes Geld, eng begrenzt:** Alle Läufe mit echten Modellen zusammen
  blieben unter 0,25 USD (Bench rund 0,15 USD, Proben und Server-Verifikation
  der Rest).
- **Bench:** Auf den fünf gemeinsamen Modellen 115 von 120 vorher und nachher.
  Der Rückgang bei `gpt-oss-20b` geht auf den Anbieter zurück (Antworten nur
  mit Begründung); der alte Loop scheitert genauso.
- **Agents, die weiterliefen:** Mehrere Agents hielten nach ihrem Bericht
  Hintergrundarbeit offen und wurden gestoppt.
- **Verhalten statt Golden:** Eine Mutation, die in 2.7 nur eine Golden-Datei
  bemerkte, führte zu Verhaltenstests; die Probe-Rollen und die Ablehnungen
  sind so geprüft.
- **Der EU-Endpunkt** lehnte `gpt-4o-mini` ab. Das war kein Fehler der Probe:
  Die Läufe endeten als Fehler, es entstanden keine Kosten, und das Urteil war
  „unvollständig“, wie vorgesehen.

## Zahlen

- Rund 4 960 neue und 170 gelöschte Zeilen in 71 Dateien (#157 bis #163),
  63 neue `func Test`.
- Live-Probe offline: `claude-haiku-5.5` 20/20 erfüllt (0,0038 USD),
  `gpt-4o-mini` 15/20 verfehlt (0,0067 USD).
- Live-Probe auf dem Server: `devstral-small` 5/5 erfüllt, 520 Mikro-USD im
  Konto.
- Eine Migration (0029), kein Core-Release, ein Workflow-Release.

## Offene Punkte

Zurückgestellt, jeweils mit Auslöser (Begründung im
[Fachkonzept](fachkonzept-phase-2.md), „Zurückgestellt“):

- **`race()` gegen ein Signal.** Ändert die Warte-Semantik aus ADR-0028 und
  ADR-0030. Auslöser: ein echter Workflow, der „Ergebnis des Agents oder
  Abbruchsignal“ braucht.
- **Sensible Aufrufe vor einem Warten blockieren eine Migration.** Braucht
  einen Hash mit Schlüssel im Core (dann zuerst Core `v0.17.0`). Auslöser: ein
  Mandant, den das in einer echten Migration blockiert.
- **Webhook-Adapter (Stripe, GitHub).** Auslöser: der erste Kunde, der ein
  Format nennt.
- **Live-Strom faltet je Verbindung neu.** Auslöser: ein Profil oder mehr als
  etwa 50 gleichzeitige Ströme je Instanz.
- **Mutanten, die in `all()`/`race()`-Thunks „approve“ erzwingen.** Auslöser:
  eine Lücke, die die Abdeckung nicht zeigt.
- **Worker im Netz eines Kunden** (ADR-0020). Auslöser: eine Anfrage.

Außerdem bleiben:

- **Eine Probe ist eine Häufigkeit, kein Beweis.** Die Anbieter ändern ihre
  Modelle; „erfüllt“ von gestern sagt wenig über morgen. Die Vorschlagsprüfung
  zeigt das Datum.
- **Das Konto zählt nach der Preisliste der Definition**, nicht nach der
  Rechnung des Anbieters. Läuft ein Aufschlag auf, muss `pricing` den echten
  Satz tragen. Gleichzeitige Läufe können um die laufenden Aufrufe
  überziehen.
- **HTTP-MCP ist eine neue Netzfläche** an der API. Sie ist standardmäßig
  aus; eine Nutzung aus dem Browser ist nicht unterstützt.
