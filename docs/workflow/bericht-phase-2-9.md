# Bericht: Phase 2.9 der Workflow-Engine — Bearbeiten im Diagramm

Stand: 15.12.2026 · Grundlage: [Fachkonzept Phase 2](fachkonzept-phase-2.md)
(Abschnitt 20.6 und „Abweichungen und Entscheidungen (Stand Phase 2.9)“),
[ADR-0037](../adr/0037-a-diagram-edit-is-a-typed-source-change-that-enters-the-authoring-loop-as-a-case-of-its-own.md),
[ADR-0034](../adr/0034-an-assistant-proposes-and-the-engine-checks-a-person-publishes.md),
[Bericht Phase 2.8](bericht-phase-2-8.md)

## Ergebnis in einem Absatz

Ein Kunde kann jetzt im Diagramm drei Dinge ändern: eine Schwelle („über
Limit“ von 10 000 auf 15 000 EUR), eine Frist (Mahnfrist von 30 auf 45 Tage)
und eine Freigabe hinzufügen (Controlling nach Finance). Das Diagramm sagt an
jedem Knoten, was dort geht und warum etwas nicht geht. Aus der Änderung wird
eine Änderung am Code, die als eigener Fall durch dieselbe Prüfschleife läuft
wie jede andere: Kriterien, Szenarien, Vorschlagsprüfung, Veröffentlichung
durch eine zweite Person. Niemand veröffentlicht, was er selbst geändert hat,
und wer geändert hat, bestätigt den Fall auch nicht. Live auf einer echten
Datenbank: Die Mahnfrist 45 d lief mit alice (ändert), bob (bestätigt,
veröffentlicht) und carol (Szenarien) bis Version 2, ohne dass ein Szenario
brach. Die Schwelle 15 000 wurde blockiert, mit genau den drei Szenarien, die
das Konzept vorhergesagt hatte. Das Controlling über MCP wurde blockiert, weil
kein Szenario die neuen Wege nimmt. Eine veraltete Basis ist ein 409. Es
gibt keinen Fehler, der nicht im Plan stand; eine Annahme des Plans war falsch
(Selbstveröffentlichung durch einen Admin) und wurde im Bau behoben. Sieben
Punkte sind mit Auslöser zurückgestellt oder als bewusst angenommene Grenze
festgehalten.

## Releases

| Version | Inhalt |
| --- | --- |
| `workflow/v0.12.0` (setzt der Teamlead) | Migration 0030 (`authoring_cases.origin`, `carried_from`, `withdrawn`; Tabelle `diagram_edits`; `proposals.diagram_edit`); `diagram.Apply` und `data.edits` am Diagramm, `Changes.edited`; `Engine.EditDiagram`, `ProposeDiagramDraft`, `WithdrawScenarios`; fünf HTTP-Routen; `workflow diagram edit` (offline und mit Datenbank), `workflow case propose-edits`, `workflow case withdraw`; MCP-Werkzeuge `diagram_edit`, `case_diagram`, `diagram_edit_propose`, `case_withdraw_scenarios` in der Stufe `author`. |

Kein Core-Release (Core v0.16.1), keine neue Skript-Funktion, kein Prompt
verändert (die vier Prompt-Goldens sind in keinem PR gewandert). Verhaltensänderung
für Hosts: Das Diagramm trägt `data.edits` an den Knoten (die Hülle
ändert sich dadurch, `DiagramVersion` bleibt 1), und ein Fall hat jetzt eine
Herkunft. Das Tag setzt der Teamlead.

## Was jetzt geht

- **Das Diagramm nennt die Änderungen.** `data.edits` am Knoten: Schwelle mit
  Wert, Operator und Konstante; Frist mit Feld und Wert („Standard“, wenn
  `input.mahnfrist ?? ms("30d")`); „Freigabe hinzufügen“ mit den erlaubten
  Positionen. Eine Stelle, die fast passt, nennt den Grund (am Beispiel:
  `rechnung/agent:anschreiben` steht in einem `all`/`race` und bekommt
  `blocked: placement`).
- **Drei Änderungen, jede nur an ihrer Stelle.** Schwelle, Frist, Freigabe
  hinzufügen. Jede ändert nur die eine Textstelle im Code; alle anderen Zeichen
  bleiben. Bis zu zehn Änderungen je Aufruf, ganz oder gar nicht.
  Beschriftungen („über 10 000 €“) folgen der Zahl, Kommentare nicht (Warnung
  mit Zeilen).
- **Ein eigener Fall.** `POST /v1/workflows/{id}/edits` öffnet einen Fall mit
  `origin: diagram` auf der neuesten Version, mit Kriterien, Schnittstelle und
  Szenarien aus dem Fall, der die Basis veröffentlicht hat (Szenarien als
  `carried`). Die Bestätigung kommt nicht mit.
- **Vorschlag und Vorlage.** `POST /v1/authoring/cases/{id}/edits/propose`
  (oder gleich in der Änderung, wenn der Fall schon bestätigt ist). Die Vorlage
  zeigt `edits` in Kundenworten mit Person und Weg („über MCP“), `regressions`
  (übernommene Szenarien, die bei der Basis bestanden und jetzt scheitern) und
  `withdrawn`.
- **Zurückziehen vor der Bestätigung.** `POST .../scenarios/withdraw` nimmt
  übernommene Szenarien heraus; die Prüfsumme der Kriterien ändert sich, eine
  frühere Bestätigung passt nicht mehr.
- **Vier Wege.** HTTP, die CLI, MCP (Stufe `author`, nie `scenarios`) und die
  Engine. Offline: `workflow diagram edit --file DEF.json --edits E.json`
  gibt den Unterschied des Codes aus. Drei Beispiele liegen unter
  `examples/rechnungsfreigabe/edits/`.

## Wie es funktioniert

- **Eine Erkennung, nicht zwei.** Der Diagramm-Bauer merkt sich, wo der Wert
  im Code steht, und `Apply` liest nur diese Stellen. Eine Änderung wird
  genau dann ausgeführt, wenn der Knoten sie ohne `blocked` anbietet. Ein
  Eigenschaftstest („angeboten heißt ausführbar“) und ein Fuzz-Test halten das
  zusammen.
- **Beweis durch Neuerzeugen.** Nach jeder Änderung entsteht das Diagramm neu
  (das prüft auch das Skript). Alle alten Knoten sind noch da, neu sind nur die
  angekündigten, die Kanten stimmen, und der Wert liest sich zurück. Sonst
  gilt die Änderung als nicht sicher ausführbar, und der Code bleibt, wie er
  war.
- **Der Entwurf behält die Agent-Versionen der Basis.** Ein Entwurf ohne feste
  Version würde `klassifizieren@1` zur neuesten Version auflösen, und eine
  Schwellenänderung hätte stillschweigend einen Agent ausgetauscht.
- **Keine Selbstveröffentlichung, kein Selbst-Bestätigen.** Wer ändert,
  braucht `author` (oder Admin); `agent:` wird abgelehnt. Wer den Fall eröffnet
  oder darin geändert hat, bestätigt ihn nicht und veröffentlicht nichts davon,
  auch nicht als Admin. Ein neuerer Eingriff am selben Fall macht frühere
  Vorschläge veraltet.
- **Keine Simulation in der Anfrage.** Die Antwort ist eine statische Vorschau;
  die Vorschlagsprüfung urteilt auf dem Worker, wie bei jedem Vorschlag.
- **Der Assistent im Prozess bekommt nichts.** Kein Prompt bewegt sich.

## Der Lauf auf einer echten Datenbank

Das volle Protokoll mit allen Befehlen: `live-2-9.md` (im Arbeitsordner der
Phase; die Auszüge hier sind wörtlich). Aufbau: frische Datenbank auf dem
lokalen Postgres, das Beispiel-Binary mit `migrate` und `serve --role=all
--mcp`, ein Mandant, die Prinzipale alice (`author, simulator`), bob
(`publisher`), carol (`author, simulator`, schreibt die Szenarien), fiona
(`finance`), carla (`controlling`). Kein Modell: Die Szenarien sind
geskriptet.

**a. Das Leitbeispiel über einen Vorschlag.** alice eröffnete den Fall mit den
fünf Kriterien K1 bis K5, bob bestätigte, carol reichte die acht Szenarien
ein, alice schlug den Code vor. Nach wenigen Sekunden `ready`.

```
alice POST /v1/proposals/f37441e8-.../publish  -> 403 this needs the tenant token or the role publisher
bob   POST /v1/proposals/f37441e8-.../publish  -> 200 published_version 1
```

**b. Das Diagramm.** `GET /v1/workflows/rechnungsfreigabe/diagram?version=1`:

```
prüfung/branch:über Limit           {"set_threshold":{"const":"LIMIT","line":9,"op":">","value":10000}}
prüfung/approval:finance            {"add_approval":{"positions":["before","after"]},"set_deadline":{"field":"ttl","value":"2d"}}
rechnung/fork:1                     {"set_deadline":{"field":"timeout","value":"10m"}}
zahlung/wait:signal zahlungseingang {"add_approval":{...},"set_deadline":{"default_for":"input.mahnfrist","field":"timeout","value":"30d"}}
rechnung/agent:anschreiben          {"add_approval":{"blocked":"placement","reason":"Hier lässt sich keine Freigabe einfügen: der Schritt steht in einem parallelen Zweig (all/race). Den Assistenten bitten."}}
```

**c. Mahnfrist 45 d, der gute Weg.** alice schickte
`{"op":"set_deadline","node":"zahlung/wait:signal zahlungseingang","value":"45d"}`
auf Version 1:

- 201: Fall `origin: diagram`, `carried_from` der erste Fall, fünf Kriterien,
  acht Szenarien („by carol“, `carried: true`), Status `criteria`; Schritt
  „Mahnfrist (Standard) 30d → 45d“, `renamed {}`, keine Warnungen;
  `changes.edited: [zahlung/wait:signal zahlungseingang, timeout, 30d, 45d]`.
- `next`: „a publisher other than alice confirms the criteria of case … ;
  carried scenarios this edit makes false are withdrawn before that, and an
  author who wrote none of the scenarios proposes the edit afterwards“.
- alice und carol bestätigen: 403 „this needs the tenant token or the role
  publisher“; bob: 200 `confirmed`.
- alice schlägt vor (`edits/propose`): `ready`, Vorlage `origin: diagram`,
  `edits[0]`: „Mahnfrist (Standard) 30d → 45d“, alice, `api`; `regressions []`,
  `blockers []`.
- alice veröffentlicht: 403; bob: 200, `published_version 2`. Die 403 kommt
  hier schon vom Rollenschutz der Route (alice ist nur `author`). Die neue
  Engine-Regel gegen Editoren und Eröffner greift erst bei Admin oder
  Mandanten-Token; sie ist in den Tests von #170 belegt (Admin ändert, carol
  schlägt vor, Admin wird abgelehnt, bob veröffentlicht).
- **Auslöser übernommen.** Das Beispiel hat keine Cron-Auslöser. Darum ein
  Zusatzdurchlauf: Version 3 mit `monatsende "0 6 1 * *"` über `definition
  put`, dieselbe Mahnfrist-Änderung (der Fall ist hier leer, weil Version 3
  keinen Vorgänger-Fall hat), Kriterien, Bestätigung, Szenarien, Vorschlag,
  Veröffentlichung. Danach: `monatsende "0 6 1 * *" UTC … version 4`.

**d. Die Schwelle 15 000.**

- Gegen die alte Version 1, nachdem Version 2 da war:
  `409 version 2 of rechnungsfreigabe was published since you loaded version 1; reload the diagram and edit again`.
- Gegen Version 2: 201, Schritt „Schwelle 10 000 → 15 000“ (Knoten
  `prüfung/branch:über Limit`), Warnung „lines 1, 16 still name 10 000; the
  diagram does not change comments or text“, `renamed {}` (die Beschriftung
  „über Limit“ hat keine Zahl), `changes.edited: threshold 10000 → 15000`,
  `added/removed/relabeled` leer. Derselbe Idempotency-Key liefert denselben
  Fall; derselbe Key mit anderem Inhalt: `409 this Idempotency-Key was used for another request`.
- Vorschlag: `blocked`. Die Vorlage zeigt `edits[0]` „Schwelle 10 000 → 15 000“
  (alice, api) und die Regressionen `freigabe_laeuft_ab`, `ueber_limit_abgelehnt`,
  `ueber_limit_freigegeben` (bei `ueber_limit_freigegeben`: „approvals: asked [];
  not asked: approve:finance“). Dazu „criterion K1 has no passing scenario“, K3
  ebenso. Der Text-Auszug zeigt `K1 NOT covered`, `K3 NOT covered` und im Diff
  `-const LIMIT = 10000;` / `+const LIMIT = 15000;`.
- bob veröffentlicht: `409 proposal … is blocked; only a ready proposal is published`.

**e. Wer ändert, bestätigt nicht.** Auf der Route reicht schon die Rolle: Wer
nur `author` ist, bekommt 403 („this needs the tenant token or the role
publisher“). Die Regel der Engine greift dort, wo die Rolle reicht: Ein
Prinzipal kann `author` und `publisher` nicht zugleich haben (`principal
create` lehnt es ab), also mit dem Mandanten-Token. Der Mandant änderte die
Mahnfrist (`edit.by: tenant`) und bestätigte dann den Fall:

```
403 workflow: forbidden: tenant opened this case; another person confirms its criteria
```

**f. Controlling über MCP.** `workflow mcp --tools read,author` als alice, mit
einem kleinen JSON-RPC-Skript. Die Werkzeugliste enthält `diagram_edit`,
`case_diagram`, `diagram_edit_propose`, `case_withdraw_scenarios` und kein
Werkzeug zum Veröffentlichen oder Bestätigen.

- `diagram_edit` (Controlling nach Finance, Daten aus Finance): Fall angelegt,
  `added: prüfung/approval:controlling "Freigabe durch controlling"` und
  `prüfung/end:2`, `edit.via: mcp`, `renamed {}`.
- `case_diagram` liefert den Entwurf (`meta.code_hash` 41b366ec…) mit dem neuen
  Knoten.
- `case_withdraw_scenarios ["ueber_limit_freigegeben"]` ändert die Prüfsumme;
  bob mit dem alten Hash: `409 the criteria changed since you read them`;
  mit dem neuen: bestätigt, `withdrawn [{ueber_limit_freigegeben, alice}]`.
- Vorschlag mit falschem Hash (`deadbeef`, und der Hash der Basis):
  `case e00bd2fc-… holds a newer draft than the one you read; read it with
  case_diagram (or GET /v1/authoring/cases/e00bd2fc-…/diagram) and try again`.
  Es steht kein Hash im Text. Ohne Hash: „name the code hash of the edit you
  read … so a draft is never proposed unseen“.
- Vorschlag mit dem richtigen Hash: `blocked`; die Vorlage zeigt `edits[0]`
  „Freigabe durch controlling nach finance“, alice, `mcp`, und `withdrawn`. Die
  Blocker: `the way Freigabe durch controlling: approved is taken by no
  scenario`, `… rejected …`, „Freigabe 'controlling' wird immer erteilt: kein
  Szenario merkt es“, „Bedingung von 'nicht freigegeben durch controlling'
  umgekehrt: kein Szenario merkt es“.

**g. Offline.** `workflow diagram edit --file … --edits …` mit den drei
Beispieldateien, jeweils Exit 0 und der Unterschied des Codes auf stdout:

```
schwelle_15000  -const LIMIT = 10000;  +const LIMIT = 15000;      warning: lines 1, 16 still name 10 000 …
mahnfrist_45d   … ?? ms("30d") -> ?? ms("45d")                    step: Mahnfrist (Standard) (30d -> 45d)
controlling     + const freigabe_controlling = approve("controlling", { kunde: k.kunde, betrag: k.betrag }, { ttl: ms("2d") });
 (--roles       + if (when("nicht freigegeben durch controlling", !freigabe_controlling)) return {"status":"abgelehnt"};
  controlling)
```

Ohne `--roles controlling`: Exit 1, `unknown_role: there is no role "controlling";
the roles are finance; pick one of them`. Das Ergebnis mit `--out` besteht
`workflow check`.

Danach: Server per PID beendet, Datenbank gelöscht.

## Gemergte PRs

| PR | Inhalt |
| --- | --- |
| #165 | PR0: ADR-0037, Entscheidungen der Phase, Fachkonzept 20.6 |
| #166 | PR1: `data.edits` am Diagramm, `Changes.edited` (reines `diagram`) |
| #167 | PR2: `diagram.Apply`, die drei Änderungen als Textersatz mit Beweis |
| #168 | PR3: Migration 0030, `Engine.EditDiagram`, eigener Fall |
| #169 | PR6a: `workflow diagram edit` offline, drei Beispieldateien |
| #170 | PR4: Vorschlag aus dem Diagramm-Fall, Zurückziehen, keine Selbstveröffentlichung, Vorlage |
| #171 | PR5: fünf HTTP-Routen |
| #172 | PR6b: `diagram edit --tenant`, `case propose-edits`, `case withdraw` |
| #173 | PR7: MCP-Werkzeuge in der Stufe `author` |
| dieser PR | PR8: Bericht, ADR-0037 auf Working, Fachkonzept |

## Was die Reviews gefunden haben

Jeder Bau-PR außer #169 wurde von einem unabhängigen Opus-Agent geprüft; #169
hat der Teamlead selbst gelesen. Gefunden und vor dem Merge behoben:

- **#166 (Diagramm):**
  - Kurzschreibweisen von Eigenschaften (`{ LIMIT }`, `const { LIMIT } = x`)
    zählten nicht als Verwendung der Konstante; eine Schwelle hinter einer
    geteilten Konstante wäre angeboten worden.
  - Altes Oktal (`010000`), `ms(` + Template-String `)` und maskierte Strings
    ließen sich als Wert lesen. Jetzt `literal_form`.
  - Optionsobjekte mit doppelten Schlüsseln, Spread, berechneten Schlüsseln
    oder Methoden sind jetzt `options_unreadable`.
  - Gesperrte Stellen trugen ihren Wert nicht; `Changes.edited` las ihn nicht
    durch die Ablehnung.
  - Jeder neue Test lief gegen den Code vor dem Fix und scheiterte dort.
- **#167 (Apply):**
  - „Nach“ einer gefalteten Freigabe wurde auch angeboten, wenn die
    Ablehnung den Ablauf nicht beendet. Jetzt nur bei `return`/`throw` und ohne
    `else`; der Beweis liest auch die Kanten.
  - Eine Beschriftung mit einer Zahl, die nicht die alte ist („über 10 Tausend“,
    „über 10k“, „über 9 999“), wurde stehen gelassen. Jetzt `ambiguous_label`.
  - `label_required` am Knoten und die Ablehnung in `Apply` kommen aus
    derselben Funktion.
  - `on_reject` wird aus dem gelesenen JSON geschrieben (ein maskierter
    `__proto__`-Schlüssel wird abgelehnt); `-0` ist `bad_value`;
    Zeilenwarnungen trennen auch an CR, CRLF und U+2028/9.
  - Der eigene Fuzz-Test des PR scheiterte nach Sekunden (angeboten, dann
    `ambiguous_label`); daraus wurde `label_required`.
- **#168 (Engine):** Die Rolle, die ein Folge-Eingriff hinzufügt, ging am
  Prüfer der Schnittstelle vorbei (Grenze bei 101 Rollen); übernommene
  Kriterien setzten `added_after_freeze` nicht zurück; eine neue Änderung ohne
  Basisversion wurde nicht abgelehnt; der Text der Absicht konnte die Grenze
  überschreiten; Migration ohne zusammengesetzten Fremdschlüssel und ohne
  Indizes. Außerdem fand der Prüfer, dass der Plan die Selbstveröffentlichung
  falsch beschrieben hatte: ein Admin, der geändert hat, hätte
  veröffentlichen können, sobald ein anderer Autor vorgeschlagen hat. Das
  wurde in #170 behoben.
- **#169 (CLI offline):** kein eigenes Review; der Teamlead hat den Diff und
  die drei Beispiel-Diffs gelesen. Der volle Testlauf des Autors wurde auf dem
  geteilten Rechner nicht fertig; gemergt wurde auf die grüne CI.
- **#170 (Vorschlag, Selbstveröffentlichung):**
  - Eine frühere Fassung desselben Falls ließ sich nach einer späteren
    Änderung noch veröffentlichen und hätte sie stillschweigend verloren.
    Jetzt veraltet sie.
  - Wer geändert hatte (auch der Admin), durfte die Kriterien des Falls
    bestätigen. Jetzt nicht mehr, ebenso nicht, wer zurückgezogen hat.
  - Ein vom Entwurf abgelehnter Vorschlag verwarf die Änderung. Jetzt bleibt
    sie, und `next` nennt die Ablehnung.
  - Die Vorlage zeigte bei älteren Fassungen alle Änderungen; jetzt die bis zur
    eigenen Nummer (`edits_not_in_draft` für von Hand geschriebene Entwürfe).
  - Kleinigkeiten: ein offener Vorschlag derselben Änderung wird zurückgegeben,
    zurückgezogene Namen sind nicht mehr verwendbar, Eröffner und Editor haben
    verschiedene Ablehnungstexte.
  - Die vier Hauptbehebungen wurden mutiert (Schutz abgeschaltet), und ein
    Test scheiterte; für die Kleinigkeiten gibt es Tests, aber keine Mutation.
- **#171 (HTTP):** keine blockierenden Befunde; der Prüfer hat rund 50
  Anfragen gegen Engine und Datenbank geschickt (fremder Mandant, Rollen,
  `via`/`by` im Body, Grenzen, Idempotenz). Behoben wurden: Das Diagramm der
  Antwort entsteht jetzt in der Engine-Transaktion, und der ungeprüfte
  exportierte Leser ist weg; `GET …/diagram` bietet auf geschlossenen Fällen
  und Publishern keine Änderungen mehr an; „nicht gefunden“ nennt bei
  unbekannter Version wieder den Grund; fehlende Tests (fremder Mandant auf
  allen fünf Routen, Hash der Folgeänderung, `via`/`by` abgelehnt, erfolgreicher
  Rückzug) ergänzt.
- **#172 (CLI mit Datenbank):** `--authoring-packs` für `diagram edit --tenant`
  und `case propose-edits` (die Pack-Prüfung sagte sonst „the host allows:
  none“); `LatestDiagramEdit` unterschied „fremder Mandant“ und „kein
  Diagramm-Fall“ nicht; die beiden neuen Befehle bekamen eigene Flags (fremde
  Flags sind jetzt Nutzungsfehler, Exit 2); `--idempotency-key`.
- **#173 (MCP):**
  - Es gab kein Werkzeug, den Entwurf zu lesen, und ein Fehler wegen eines
    veralteten Hash nannte den aktuellen Hash. Beides zusammen hätte einen
    Entwurf ungesehen vorschlagbar gemacht. Jetzt gibt es `case_diagram`, und
    der Hash steht nicht mehr in der Fehlermeldung.
  - Die Fallansicht trägt Herkunft, `carried` und die Rückzüge; Anzahl und
    Länge der Eingaben sind begrenzt.
  - Zusätzlich vom Teamlead als bewusst so angenommen (siehe unten): jeder
    Autor darf einen fremden Diagramm-Fall weiterbearbeiten und Szenarien
    vor der Bestätigung zurückziehen; Idempotenzschlüssel gelten je Mandant.

## Abweichungen vom Plan

- **Selbstveröffentlichung (Plan falsch).** Der Plan nahm an, die bestehende
  Regel decke den Admin ab. Tut sie nicht (nur der Vorschlagende wird
  verglichen). Jetzt verweigern `PublishProposal` und `ConfirmCriteria` jeden,
  der den Fall eröffnet, geändert oder zurückgezogen hat, mit eigenem Text und
  eigenem Test.
- **Eine neuere Änderung überholt ältere Vorschläge** und **ein abgelehnter
  Entwurf behält die Änderung** (beides aus den Reviews zu #168 und #170).
- **MCP bekommt ein Lesewerkzeug** (`case_diagram`) und nennt in Fehlern den
  Hash nicht (Review zu #173); der Plan hatte kein Lesewerkzeug.
- **`shadowed_ms` entfällt.** Die Skriptprüfung läuft zuerst und lehnt ein
  Skript, das `ms` selbst deklariert, schon ab.
- **Mehr Fehlercodes** als geplant: `options_unreadable`, `no_edits`,
  `too_many_edits`, `unknown_op`, `unknown_node`, `not_editable`, `bad_label`,
  `bad_position`, `bad_data_from`, `bad_on_reject`. Dazu `label_required` am
  Knoten.
- **U+00A0** gehört zu den erkannten Schreibweisen einer Zahl in der
  Beschriftung.
- **Die Hinweise am Knoten sind deutsch** (Worte, die ein Kunde liest), die
  Fehlermeldungen der Engine englisch.
- **Der Admin der CLI bekommt das Authoring-Pack** nur für die zwei Befehle,
  die einen Vorschlag machen können (`diagram edit --tenant`, `case
  propose-edits`).
- **Im Plan geschlossen, im Code schon da:** „Live-Stand rät Zweige ohne
  Aufruf“ war seit #119 (2.4) ausgeliefert.

## Arbeitsweise und was schiefging

Geplant hat ein Opus-Agent, gebaut haben Sonnet-Agents in eigenen Worktrees,
geprüft hat je Bau-PR ein unabhängiger Agent, gemergt wurde bei grüner CI. Die
Reihenfolge war PR0, PR1, PR2, dann PR3 und PR6a nebeneinander, PR4, dann PR5
und PR6b nebeneinander, PR7, PR8.

- **Eine falsche Annahme im Plan** (Admin kann nicht selbst veröffentlichen)
  wurde erst beim Prüfen von #168 mit einem Nachstellen gefunden. Lehre: Eine
  Zeile „die bestehende Regel deckt das ab“ im Plan braucht einen Test, der sie
  aus Sicht des Rollen-Randfalls (Admin, CLI) ausführt.
- **Zweiter Anlauf bei fast jedem Bau-PR.** Die Reviews haben bei #166, #167,
  #168, #170, #171, #172 und #173 echte Fehler oder Lücken gefunden. Alle wurden mit einem Test
  behoben, der gegen den vorherigen Code scheiterte, und mit einer Mutation
  (Schutz abgeschaltet, ein Test scheitert) belegt. Die Tabelle der Mutationen
  steht in den PR-Beschreibungen.
- **Ein Test war gleichwertig, nicht lückenhaft.** In #170 überlebte die
  Mutation „Regression nur, wenn das Szenario bei der Basis bestand“: Eine
  veröffentlichte Basis hat immer lauter bestandene Szenarien. Das ist
  dokumentiert und kein Test dazu geschrieben.
- **Geteilter Rechner.** Beim CLI-PR (#169) kam der volle Testlauf in der
  Umgebung des Autors nicht zu Ende; die übrigen PRs liefen vollständig mit
  der lokalen Datenbank durch (eigene Datenbank je Test).
- **Ein Review ohne Werkzeuge.** Der erste Prüfer (#166) lief als Agent-Typ
  ohne Shell und konnte nichts ausführen; seine Befunde stammen aus dem Lesen.
  Sie stimmten, aber erst die Tests des Autors und eine Mutation des Teamleads
  haben sie belegt. Alle späteren Reviews liefen mit Shell und eigenen Proben.
- **Last auf der geteilten Test-Datenbank.** Mehrere Agents testeten
  gleichzeitig gegen dieselbe Postgres-Instanz; zwei Replay-Tests liefen dabei
  in ihr 30-s-Limit und bestanden einzeln und in der CI.
- **Der Live-Lauf fand nichts Neues**, was den Plan bricht. Die
  Auffälligkeiten stehen unten.

## Zahlen

- Neun PRs (#165 bis #173): 53 Dateien, 8 770 neue und 143 gelöschte Zeilen
  (ohne Dokumente: 48 Dateien, 8 489 neue und 135 gelöschte); davon rund 3 660
  neue Zeilen in Testdateien. 110 neue `func Test…` und ein Fuzz-Test
  (`FuzzApply`, 60 bis 75 Sekunden sauber).
- Eine Migration (0030), kein Core-Release, ein Workflow-Release
  (`workflow/v0.12.0`).
- Im Live-Lauf: drei Änderungen am Beispiel (Mahnfrist, Schwelle, Controlling),
  vier Versionen der Definition, fünf Diagramm-Fälle (zwei bis zur Veröffentlichung),
  fünf Einträge in `diagram_edits` (viermal über HTTP, einmal MCP).

## Offene Punkte

Zurückgestellt, jeweils mit Auslöser (Begründung im
[Fachkonzept](fachkonzept-phase-2.md) und in ADR-0037):

- **Gespeicherte Positionen im Diagramm.** Die Anordnung gehört dem
  Anzeigenden. Auslöser: die erste Flowit-Ansicht, die Versionen anordnet und
  vergleicht.
- **Operator ändern** (`>` zu `>=`). Das ändert, was eine Kontrolle tut, nicht
  wie viel sie verlangt. Auslöser: ein Mandant, der es im Diagramm braucht
  (dann ein eigener Eintrag).
- **Eine Freigabe löschen.** Dasselbe, nur schwerer: Eine Kontrolle fällt weg.
  Auslöser wie oben, und dann nur mit zweiter Bestätigung.
- **Eine Frist hinzufügen, wo keine ist.** Es ändert, was beim Ablauf passiert.
  Auslöser: ein Mandant, der es verlangt; dann mit Angabe, was bei Ablauf gilt.
- **Eine engere Rolle `editor`.** Heute braucht die Änderung `author`, und der
  kann auch Code über den Assistenten schreiben. Auslöser: ein Mandant, dessen
  Kunden nur im Diagramm ändern dürfen.
- **Der Assistent setzt einen Diagramm-Fall fort.** Dafür müsste er den Entwurf
  lesen (ein gespeicherter Entwurf im Werkzeug), und das ändert den Prompt.
  Auslöser: ein Assistent, der einen Diagramm-Fall fortsetzen soll.
- **Eine Person mit zwei Zugängen** kann die Regeln umgehen, denn sie
  vergleichen Namen. Der Eintrag zeigt beide Namen und den Weg. Auslöser: ein
  Mandant, der das als Risiko einstuft.

Als Grenzen bewusst angenommen (ADR-0037, „What it cannot do“):

- **Jeder Autor darf einen fremden Diagramm-Fall weiterbearbeiten** (auch einen
  bestätigten; er schlägt dann neu vor, und wer veröffentlicht, liest die
  Vorlage) **und übernommene Szenarien vor der Bestätigung zurückziehen** (die
  Prüfsumme ändert sich, die Vorlage zeigt es). Auslöser für ein Schloss je
  Autor: ein Mandant, in dem Autoren einander nicht trauen.
- **Idempotenzschlüssel gelten je Mandant**, nicht je Person, wie überall im
  Schreibweg der Fälle.
- **Kommentare werden nicht umgeschrieben.** Ein Kommentar „über 10 000 EUR“
  bleibt nach einer Änderung auf 15 000 stehen und kommt als Warnung zurück.
  Ein Kriterium in Worten kann nur ein Mensch gegen die Vorlage lesen.

Aus dem Live-Lauf, ohne Auswirkung auf das Verhalten (die ersten drei sind in v0.12.1 behoben):

- **Zeitformate (behoben in v0.12.1):** `withdrawn[].at` in UTC (`…Z`), `edits[].at` mit Offset
  (`+01:00`) in derselben Vorlage.
- **`next` bei einem Fall ohne Vorgänger-Fall (behoben in v0.12.1)** sagt „confirms the criteria“,
  obwohl noch keine Kriterien da sind.
- **Die Vorlage von `email_nur_aus_agent` (behoben in v0.12.1: leere Antwort heißt jetzt „no answer, the run waits“)** nennt „approval by approver: “ mit
  leerem Namen. Das gab es vor 2.9 schon und gehört nicht zu dieser Phase.
- **Das Beispiel hat keinen Cron-Auslöser.** Die Übernahme der Auslöser wurde
  mit einer eigenen Version 3 gezeigt; eine Prüfung am Leitbeispiel selbst
  wäre sinnvoll, wenn es einmal einen bekommt.
