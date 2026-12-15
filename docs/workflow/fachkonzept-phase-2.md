# Fachkonzept Phase 2: Simulation und Workflows als Code

Stand: 12.12.2026 · Status: 2.0 und 2.1 ausgeliefert; Rest abgestimmt in der Richtung, Details offen (Abschnitt 24) · Grundlage:
[Fachkonzept](fachkonzept.md), [Bericht Phase 1.1](bericht-phase-1-1.md)

## 0. Worum es geht

Die Engine führt heute einen Agent mit einem Ziel zuverlässig aus. Er überlebt
Abstürze, wartet ohne Ressourcen auf Menschen und Timer, hält Budgets und
Freigaberegeln ein, und seine Effekte gehen genau dann raus, wenn seine Phase
committet hat. Zwei Dinge fehlen, bevor man ihr echte Geschäftsabläufe
anvertraut:

1. **Man kann nicht gefahrlos ausprobieren, was ein Agent tun würde.** Jedes
   Skript, das er schreibt, geht in die reale Welt. Es gibt keinen Trockenlauf,
   in dem jede Funktion Daten bekommt und Daten zurückgibt, ohne dass etwas
   passiert.
2. **Einen festen Ablauf kann man nicht vorgeben.** „Erst A, dann B, ab
   10 000 € eine Freigabe durch die Buchhaltung“ lässt sich heute nur im Prompt
   erbitten, nicht garantieren.

Dieses Konzept beschreibt beides. Die Simulation (Teil A) kommt zuerst, weil
erst sie Workflows (Teil B) testbar macht. Teil C verbindet beides zu dem
Ablauf, für den die Engine gedacht ist: Ein Mensch beschreibt seine Absicht,
ein Assistent schreibt den Workflow und prüft ihn in Simulationsläufen, und
erst nach der Freigabe durch einen Menschen wird er scharf geschaltet.

## 1. Leitbild: deterministischer Kern, Welt an den Rändern

Convex und Temporal teilen Funktionen nach demselben Prinzip ein, und die
Engine tut es mit ihren Klassen schon halb:

| Convex | Temporal | Engine heute | Eigenschaft |
| --- | --- | --- | --- |
| Query | – | `Read`, `Compute` | liest, ändert nichts |
| Mutation | Workflow-Code | Skript mit `state` | deterministisch, wiederholbar, transaktional |
| Action | Activity | `Write`, `External`, `Irreversible` | erreicht die Welt, nicht wiederholbar |
| `scheduler.runAfter` aus einer Mutation | Activity-Aufruf aus dem Workflow | `Effect` über die Outbox | Seiteneffekt atomar mit dem Commit eingeplant |

Wichtig ist die Präzisierung bei Convex: Eine Action ist nicht bloß eine
Kombination aus Queries und Mutations. Sie ist der einzige Ort, an dem die
Außenwelt erreichbar ist und Nichtdeterminismus erlaubt ist. Deshalb wird sie
weder transaktional ausgeführt noch automatisch wiederholt. Queries und
Mutations dagegen hält die Laufzeit deterministisch (eingefrorene Zeit,
geseedeter Zufall, kein `fetch`). Genau deshalb darf Convex sie beliebig
wiederholen.

Die Engine hat diese Bausteine schon:
- **Determinismus:** Uhr und Zufall pro Skript-Schritt festgehalten
  (`sandbox/determinism.go`).
- **Wiederholung:** Antworten pro Aufruf im Cache, geschlüsselt nach
  (Session, Seq, Index).
- **Atomar eingeplante Effekte:** die Outbox ([ADR-0024](../adr/0024-outbox-for-effects.md)).

Phase 2 macht aus diesem Prinzip zwei Regeln:

- **Regel 1: Alles, was die Welt erreicht, geht durch genau eine Stelle, das
  Gate.** Dort lässt es sich simulieren, aufzeichnen und abspielen.
- **Regel 2: Ein Workflow ist deterministischer Code.** Er erreicht die Welt
  nur über Agents, Effects und gegatete Funktionen, so wie eine Mutation nur
  über Actions.

## Abweichungen, die ausgeliefert wurden (Stand Phase 2.0/2.1)

- **Read ist in Simulationen nie echt**, auch nicht mit `Real`, bis der
  Schattenlauf (2.5) die Regeln dafür klärt. Write, External und
  Irreversible laufen in einer Simulation unter keinen Umständen echt.
  Die Regeln stehen jetzt im Abschnitt „Abweichungen und Entscheidungen
  (Stand Phase 2.5)“ und in [ADR-0032](../adr/0032-a-shadow-run-reads-for-real-only-what-a-pack-declares-side-effect-free.md):
  Ein Read ist nur im Schattenlauf echt, und nur, wenn sein Pack es erklärt.
- **Compute mit erklärter Haltung ist nicht echt.** Eine Compute-Funktion,
  die `Simulate` oder `NoSimulation` angibt (z. B. `ai`, `aiJSON`), läuft in
  einer Simulation nur echt, wenn der Host es ausdrücklich erlaubt. `ask` und
  `sleep` bleiben echt, weil sie in der Engine nur suspendieren; der Treiber
  beantwortet die Suspension.
- **`browser.ask` und `browser.askMarks` sind jetzt `Read`**, weil sie die
  geöffnete Seite lesen; für die Policy macht das keinen Unterschied.
- **Simulationen von `Sensitive`-Funktionen müssen idempotent sein.** Deren
  Ergebnisse werden nicht gecacht, deshalb laufen sie bei jeder Wiederholung
  erneut.
- **`expect.approvals` ist eine exakte Menge**, `expect.effects` eine
  Teilmenge; `calls` und `never` zählen jeden Aufruf, auch abgelehnte.
- **`model: real` wird in 2.1 abgelehnt**; Modell-Proben kommen mit 2.2.
- **Der Injection-Korpus läuft durch Simulator und Engine.** Beide Hälften
  stimmen in allen 16 Fällen überein.
- **Unbekannte Packs:** Eine Simulation lehnt eine Definition mit
  unbekanntem Pack ab. Beim Speichern einer Definition geht das nicht, weil
  der speichernde Prozess die Packs der Worker nicht kennen muss; dort warnt
  der Worker.

## Abweichungen, die ausgeliefert wurden (Stand Phase 2.3)

Die Skizze in Abschnitt 10 ist die ursprüngliche Absicht. Ausgeliefert ist
sie so ([Leitbeispiel](../../workflow/examples/rechnungsfreigabe/README.md)):

- **Kein `await`.** Die Bausteine sind synchron; ein Skript wird an der
  wartenden Stelle angehalten und später von oben neu abgespielt. `await`,
  `async` und Generatoren lehnt `CheckWorkflow` beim Speichern ab, mit dem
  Hinweis, wie es richtig geht.
- **Kein `call()`.** Eine gegatete Funktion ruft das Skript direkt auf
  (`createInvoice(k)`). Auch `call(...)` und `signal(...)` werden mit einem
  Verweis auf den 2.3-Weg abgelehnt, statt erst zur Laufzeit zu scheitern.
- **`signal()` ist auf 2.4 verschoben.** Es braucht eine Eingangsfläche, eine
  Tabelle, die ein Signal vor dem Warten puffert, einen Korrelationsschlüssel
  und Fristen: genau die Auslöser von 2.4. Das Leitbeispiel schläft stattdessen
  (`sleep(input.mahnfrist ?? ms("30d"))`) und liest danach den Zahlungsstand
  mit einer `Read`-Funktion. Die Absicht aus Abschnitt 16 bleibt. Wie 2.4 es
  löst, steht unter [Abweichungen und Entscheidungen (Stand Phase 2.4)](#abweichungen-und-entscheidungen-stand-phase-24)
  und in ADR-0030.
- **`when("Beschriftung", bedingung)` um jede Bedingung, `stage()` nur auf der
  obersten Ebene.** Damit bleibt jede veröffentlichte Version zeichenbar
  (Abschnitt 20). Folge: Eine Stufe lässt sich nicht innerhalb eines Zweigs
  setzen; ein abgelehnter Lauf endet in der Stufe, in der er abgelehnt wurde.
- **Die Bausteine nimmt der Skript-Prüfer beim Namen:** Keine Aliase, kein
  Überdecken, nicht als Wert weitergegeben, nicht über `globalThis`.
- **Ausgabe-Schema:** Eine Teilmenge (`type`, `properties`, `required`,
  `items`, `enum`, `minimum`, `maximum`); jedes andere Schlüsselwort wird beim
  Speichern abgelehnt. Das Modell sieht das Schema im Systemprompt und bei
  einer Verletzung eine Korrektur als Schritt; nach der Korrektur-Grenze
  liefert `agent()` den Fehler, und der Simulator urteilt über eine
  vorgegebene Antwort genauso wie die Engine. Ohne Schema ändert sich nichts.
- **`approve(rolle, daten, {ttl})` geht durch das Gate**, nicht um es herum:
  Die Frage ist an die Rolle gerichtet, die Regeln des Mandanten spielen keine
  Rolle, jeder Aufruf ist eine eigene Frage. Das Nein und der Ablauf der Frist
  werden zu `false`; jeder andere Fehler wirft weiter. Im Skript sind
  Ablehnung und Ablauf nicht zu unterscheiden.
- **Kinder sind Agents** mit Eltern-Verweis; ein Workflow darf nur Agents
  aufrufen, keine Workflows. Jedes Kind hat sein eigenes Budget, ein Gesamtbudget
  je Instanz gibt es nicht; höchstens 20 Kinder je Lauf.
- **`all`/`race` nehmen Zweige der Form `() => agent(name, eingabe)`** (oder
  `approve` in `all`). Eine Frist (`{timeout}`) gibt es nur dort, nicht an
  `agent()` oder `approve()` allein; sie wirft `WorkflowTimeout`. `all` meldet
  den ersten gescheiterten Zweig in Listenreihenfolge, `race` gewinnt das
  Kind, das zuerst fertig ist, und beendet die übrigen. Wirft ein Skript,
  nachdem es Kinder gestartet hat, werden sie beendet (Modus `cancel`).
- **`kill --version` setzt die Version außer Dienst.** Eine neue Instanz auf
  ihr ist ein Konflikt; sonst würde ein späterer Auslöser genau die Version
  starten, die man gerade angehalten hat.
- **`continueAsNew` trägt Daten nur im Zustand**, nie als Nutzertext: Was ein
  Agent geliefert hat, würde sonst als von einem Menschen geschrieben gelten und
  die Prüfung auf fremde Ziele umgehen. Die Simulation endet an der
  Fortsetzung; sie ist als Aufruf mit Argument sichtbar, wird aber nicht als
  zweite Instanz gefahren.
- **Aufrufgrenze:** Ein Workflow darf höchstens 500 gegatete Aufrufe je Lauf
  machen (eine Definition kann sie senken); `continueAsNew` ist der Weg darüber.
- **Beobachtung** gilt für jede Definition, nicht nur für Workflows; das
  Webhook-Ereignis heißt `watched`.
- **Eigene Funktionen braucht der Host.** Der Standard-Befehl `workflow
  simulate` kennt `createInvoice`, `zahlungsstatus` und `notify` nicht; das
  Beispiel bringt einen Befehl mit, der sie anmeldet.

## Abweichungen und Entscheidungen (Stand Phase 2.4)

Grundlage ist [ADR-0030](../adr/0030-signals-are-buffered-per-instance-and-consumed-by-the-wait-at-commit.md).
Ausgeliefert mit Core `v0.16.0`/`v0.16.1` und `workflow/v0.8.0`
([Bericht](bericht-phase-2-5.md)).

**Signale**

- **Ein Signal gehört einer Instanz.** Der Absender nennt die Instanz-ID oder
  einen Geschäftsschlüssel (`key`). Der Schlüssel ist je Definition unter den
  laufenden Instanzen eindeutig.
- **Der Puffer liegt in einer Tabelle**, je Instanz, in Eingangsreihenfolge
  (FIFO). Ein Signal, das vor dem Warten ankommt, geht nicht verloren. Höchstens
  100 ungenutzte je Instanz; an eine beendete Instanz gibt es keins (409).
- **Genau einmal verbraucht, beim Commit unter der Zeilensperre.** Absender und
  Commit der Phase sperren dieselbe Instanzzeile. Wiederholt sich ein Aufruf,
  bekommt er dasselbe Signal wieder (Schlüssel: Schritt und Aufrufnummer).
- **Eine Frist liefert `null`**, sie wirft nicht. Ohne Frist wartet die Instanz,
  bis jemand sie beendet; höchstens 365 Tage.
- **Nutzlast:** ein JSON-Objekt bis 64 KiB. Sie gilt als fremde Daten: Adressen
  daraus lösen eine Rückfrage aus.
- **Namen werden bei der Veröffentlichung festgelegt** (Zeichen `A-Za-z0-9_.-`,
  höchstens 64, als Zeichenkette im Code). Ein unbekannter Name ist ein 422.
- **`signal()` nur auf der obersten Ebene**, nach den Regeln von `approve`.

**Auslöser**

- **Cron steht in einer Tabelle**, nicht im Speicher von River. Ein
  periodischer Job prüft alle 30 Sekunden. Jeder Zeitpunkt startet höchstens
  eine Instanz.
- **Webhooks:** ein eigener signierter Umschlag, `POST /hooks/{tenant}`, mit
  Wiederholungsschutz. Adapter für bestimmte Absender kommen später.
- **Eingang von Dritten gilt als fremd.** Der Startinhalt eines Webhooks ist
  keine Nutzereingabe; Adressen darin lösen eine Rückfrage aus. Das gilt auch
  für die Kinder dieser Instanz.

**Entschieden (Team-Leitung, bis der Product Owner anders entscheidet)**

1. **Gepufferte Signale überleben `continueAsNew`:** ja, je Instanz.
2. **Webhook-Format:** nur der eigene signierte Umschlag.
3. **Skript einer wartenden Instanz umschreiben:** ja, aber erst nach einem
   Trockenlauf, der es beweist, mit Ereignis `migrated` und ADR-0031. Das wird
   vor PR 10 noch einmal geprüft.
4. **Verpasste Cron-Zeitpunkte:** standardmäßig einmal nachholen, je Auslöser
   auf „überspringen“ stellbar.

## Abweichungen und Entscheidungen (Stand Phase 2.5)

Grundlage ist [ADR-0032](../adr/0032-a-shadow-run-reads-for-real-only-what-a-pack-declares-side-effect-free.md).
Ausgeliefert mit Core `v0.16.0`/`v0.16.1` und `workflow/v0.8.0`
([Bericht](bericht-phase-2-5.md)).

**Read-Semantik**

- **Read ist nie von sich aus echt.** Eine Funktion läuft im Schattenlauf nur
  echt, wenn ihr Pack einen Grund angibt (`FuncSpec.Shadow`): was sie liest und
  warum sie nichts hinterlässt (keine Lesebestätigung, kein Audit-Eintrag,
  kein Kontingent). Ohne Angabe wird simuliert. Erlaubt ist das nur für `Read`
  und `External`.
- **`Real` kann nur einschränken.** Bisher konnte der Host mit `Real` allein
  ein Read freigeben. Das entfällt (bricht die Schnittstelle, steht in der
  Tag-Nachricht des Core). Write und Irreversible laufen nie echt.
- **External ist echt, wenn jedes Ziel erreichbar ist.** Der Host entscheidet
  das je Aufruf (`Shadow.Reach`). Ohne Ziel ist der Aufruf nicht echt.
- **Reihenfolge der Antwort:** Szenario, echt, `Simulate` des Packs, Lücke.
  Sonst käme ein Read mit reinem `Simulate` nie an das echte System.
- **`fetch` folgt keinem Weiterleiten auf einen anderen Host.** Sonst liest
  ein erlaubter Host über eine Weiterleitung einen fremden.
- **Eingebaute Packs:** erklärt ist nur `fetch` (GET ohne Inhalt). Nicht
  erklärt: `http`, Dateizugriffe (der Baum ist mit simulierten Schreibzugriffen
  geteilt), `secret`, MCP-Tools, Browser, Suche und Speicher. Ein Host
  erklärt eigene Funktionen mit `DeclareShadow`. Ein Test hält die Tabelle fest.

**Schattenlauf in der Engine**

- **Ein Schattenlauf ist eine Art Simulation**, mit Block `shadow: {hosts}` im
  Szenario. Die Eingaben kommen aus echten Instanzen derselben Definition
  (Liste oder Zeitfenster, höchstens 20), nicht aus der Datei.
- **Hosts müssen in der Allowlist des Tenants stehen.**
- **Abwehr bleibt echt:** Prüfung, Policy, Taint, Freigaben. Freigaben
  beantwortet nur das Szenario. Effects liefern eine Quittung, `Deliver` wird
  nie aufgerufen. In Freigaben, Agents, Outbox, Ereignisse und Webhook-
  Zustellungen wird nichts geschrieben.
- **Ein Webhook-Start behält seine Herkunft.** Sonst würde fremder Text zu
  vertrauter Nutzereingabe. Kinder-Instanzen sind als Quelle verboten.
- **Rolle `shadow`** (und Admin) starten, lesen, listen und löschen. Die Rolle
  `simulator` sieht keinen Schattenlauf; das erzwingt die Engine, nicht nur
  die API. Der Assistent aus 2.6 bekommt die Rolle nie.
- **Budget:** Ein Monatsbudget je Tenant. Ohne Budget wird jeder Start
  abgelehnt. Eigenes Konto, das Aufbewahrung nicht verkleinert; Agent-Budgets
  bleiben unberührt.
- **Aufbewahrung:** Standard 14 Tage, danach wird gelöscht.
- **Vergleich mit der echten Instanz** gehört dazu (Phase 2.5, PR 5).
- **Wiederholung (2.2b) bleibt getrennt.**
- **Grenze:** Ein simuliertes Schreiben wird von einem echten Lesen nicht
  gesehen. Das ist dokumentiert, nicht gelöst.

**Entschieden beim Bau (aus den Reviews)**

- **Eine Weiterleitung muss `Reach` erneut bestehen**, auch auf demselben
  Host. Sonst umgeht ein 302 eine Freigabe, die nur einen Pfad oder nur https
  erlaubt.
- **Ein simuliertes `fetch` lehnt Header ab, die die Methode umschreiben**
  (`X-HTTP-Method-Override` und Verwandte; Core `v0.16.1`).
- **Eine Definition ohne Preise wird abgelehnt.** Sonst wären ihre Modellaufrufe
  „kostenlos“ und das Monatsbudget wirkungslos.
- **Löschen hält einen laufenden Schattenlauf an**, beim nächsten Modellaufruf
  oder spätestens nach einer Sekunde.
- **Die Obergrenze je Lauf gilt je Versuch** (bis zu drei Versuche). Was hält,
  ist das Monatsbudget, das jeden Versuch zählt.
- **Der Vergleich zählt auf beiden Seiten dieselben Aufrufe:** nur solche, die
  eine Antwort bekamen, ohne sensible Lesezugriffe. Argumente werden auf beiden
  Seiten gleich gekürzt. Bei einem Agent zählt nur die erste Runde. Was nur
  zum Teil verglichen wurde, nennt der Bericht (`limited`).

## Abweichungen und Entscheidungen (Stand Phase 2.2b)

Entschieden am 14.12.2026, vor dem Bau ([ADR-0033](../adr/0033-a-replay-answers-a-new-version-from-an-ended-instances-record-and-reports-where-it-leaves-it.md)).

- **Nur Workflows, kein Modell.** Eine Wiederholung spielt eine beendete
  Workflow-Instanz gegen eine andere Version ab. Das braucht keinen
  Schlüssel und lässt sich deshalb prüfen.
- **Agents werden abgelehnt.** Ihre Aufrufe folgen dem, was das Modell
  schrieb. Mit einem neuen Prompt weicht der Lauf früh ab, und der Rest wäre
  Lücke. Für neue Prompts auf echten Eingaben gibt es den Schattenlauf; die
  Häufigkeit misst die Modell-Probe (2.2a).
- **Wartende Instanzen werden abgelehnt.** Dafür gibt es den Trockenlauf der
  Migration. So teilen sich beide die Arbeit, ohne sich zu überlappen.
- **Die Aufzeichnung antwortet nur bei gleicher Identität.** Gleiche Stelle,
  gleicher Name, gleiche Argumente. Eine eingefügte Funktion verschiebt alle
  späteren Stellen. Der Bericht nennt die erste Abweichung. Danach antwortet die
  Aufzeichnung nur noch dort, wo die Identität stimmt.
- **`wf.*`, `sleep` und `ask` antwortet immer die Engine.** Sie steuern
  Stufen, Kinder und Wartezeiten. Aus einer Zeile beantwortet würden sie diesen
  Zustand überspringen.
- **Uhr und Zufall kommen aus der Aufzeichnung.** Sonst weicht ein Skript, das
  `Date.now()` oder `Math.random()` liest, von seiner eigenen Geschichte ab.
- **Eingaben werden erst im Job roh gelesen.** Verglichen werden Hashes von
  Argumenten. Ein geschwärzter Wert würde jede davon abgeleitete Eingabe zur
  falschen Abweichung machen. Beim Start wird nur die geschwärzte reale Seite
  mit einem Fingerabdruck der Aufzeichnung gespeichert. Der Bericht geht durch
  den Redactor.
- **Neue Rolle `replay`.** `shadow` und Admin dürfen ebenfalls wiederholen,
  denn sie sehen dieselbe Art von Daten. `simulator` nie, auch nicht über die
  Engine: der Assistent trägt diese Rolle.
- **Aufbewahrung 14 Tage**, wie beim Schattenlauf. Quote und Sperre teilen sich
  alle drei Arten.
- **Der Fall lässt sich als Szenario exportieren.** Daraus entsteht der
  Regressionstest für die CI, ohne Datenbank. Die Erwartungen stammen von der
  realen Seite. Die Datei enthält Produktionsdaten und sagt das in ihrem Kopf.
- **Fehler in 2.5, hier behoben:** Die reale Seite des Schattenvergleichs las
  nur Zeilen ohne `forgotten_at`. Ein beendetes Skript gilt als vergessen,
  also war die reale Seite beendeter Instanzen leer. Vergessen heißt erledigt,
  nicht ersetzt.

**Entschieden beim Bau (aus den Reviews)**

- **Eine abgebrochene Verzweigung verbraucht ihre Stelle in der Antwortfolge.**
  Ein bei `all()` oder `race()` abgebrochenes Kind zählt für die Reihenfolge der
  Antworten mit, und eine leere Folge ist abgelehnt. Sonst bekäme das nächste
  Kind die Antwort des abgebrochenen.
- **Der Verlierer eines `race()` endet nie.** Er wird nicht als Fehler
  geliefert, denn dann würde der erste gelistete Zweig gewinnen oder `race()`
  werfen. Der aufgezeichnete Gewinner gewinnt.
- **Ein aufgezeichneter Fehler kommt roh an**, ohne die Vorsilbe der
  Wiederholung, sonst weicht jeder Fehlerpfad scheinbar ab. Ein sensibler
  Aufruf ohne Zeile wird trotzdem verglichen und im Bericht genannt.
- **Eine Instanz, die beim Warten beendet wurde, bleibt dort wartend.** Die
  Wiederholung gleichen Codes weicht dort nicht ab, und die virtuelle Uhr
  springt nicht.
- **Der Fall hat drei Lücken, die der Kopf nennt:** sensible Lesezugriffe ohne
  Zeile (die Datei hat dort eine Lücke und schlägt geschlossen fehl, bis jemand
  antwortet), `Math.random` (die Datei läuft mit eigenem Startwert) und Kinder,
  die abgebrochen wurden (die Datei kann nur „fehlgeschlagen“ sagen).
- **Die Erwartung eines getöteten Falls hat keinen Status.** Töten ist ein Akt
  des Betreibers, kein Ergebnis, das neuer Code wiederholen soll.
- **Die Datei ist auf 1 MiB begrenzt** und wird sonst mit einem Hinweis
  abgelehnt. Der Ausgabeordner der CLI ist 0700, die Dateien 0600.

## Abweichungen und Entscheidungen (Stand Phase 2.6)

Entschieden am 14.12.2026, vor dem Bau, gebaut bis zum selben Tag ([Bericht](bericht-phase-2-6.md); [ADR-0034](../adr/0034-an-assistant-proposes-and-the-engine-checks-a-person-publishes.md)).

- **Die Engine prüft, nicht der Assistent.** Was Teil C verlangt, steht im
  Code der Engine. Ein geänderter Prompt kann es nicht aufheben. Ein Bericht,
  den der Assistent mitbringt, wird weder gespeichert noch gezeigt.
- **Der Assistent ruft die Engine direkt auf.** Er ist ein fester Akteur mit
  den Rollen `simulator` und `author`, nie Admin. Er hat kein HTTP-Token. Die
  Rollenprüfung sitzt in jeder Engine-Methode, nicht nur in der API.
- **Zwei neue Rollen.** `author` eröffnet Fälle, schreibt Kriterien, reicht
  Szenarien ein und schlägt vor. `publisher` bestätigt Kriterien,
  veröffentlicht und lehnt ab. Ein Prinzipal darf `author` nicht zusammen mit
  `publisher`, `shadow` oder `replay` tragen (Wiederholungen lesen
  Produktionsdaten).
- **Ein Vorschlag ist keine Version.** Fälle und Vorschläge haben eigene
  Tabellen. Erst das Veröffentlichen legt eine Version an, über denselben Weg
  wie heute, in einer Transaktion mit dem Zustand des Vorschlags.
- **Kriterien zuerst, durch Zustand erzwungen.** Ohne bestätigten Fall gibt es
  kein Prüfen, Simulieren, Einreichen und Vorschlagen. Die Bestätigung hängt am
  Hash der Kriterien. Wer bestätigt, darf kein `author` sein und den Fall nicht
  eröffnet haben. Danach kommen nur Kriterien hinzu, markiert als nachträglich.
- **Der Szenario-Agent sieht nie Code.** Er bekommt Absicht, Kriterien, eine
  Schnittstelle und die Lücken als Beschriftung. Wer vorschlägt, darf kein
  Szenario eingereicht haben.
- **Die Prüfung hat feste Reihenfolge.** Erst läuft jedes Szenario einmal.
  Schlägt eines fehl, laufen keine Gegenproben. Dann zählt jedes Kriterium,
  dann die Pflicht zur Abdeckung, dann die Gegenproben.
- **`idle` ist nicht abgedeckt.** Es heißt „die Läufe sagen es nicht“. Nur
  `done` zählt. Sonst würde aus „unbekannt“ ein „bewiesen“.
- **Vier Gegenproben.** Bedingung verneinen, Grenze verschieben (`>` mit `>=`,
  `<` mit `<=`), `approve(...)` zu `true`, Aufruf eines Effects streichen. Ein
  Überlebender blockiert und sagt, was die Szenarien übersehen haben, nie den
  Code. Eine ungültige Gegenprobe steht als Hinweis in der Liste und blockiert
  nicht.
- **Was ebenfalls blockiert.** Ein Abbruch durch den Elternlauf ist ein Fehler,
  nie `ready`. Ein Szenario ohne `expect` zählt nichts. Eine leere
  Kriterienliste blockiert. Sind alle Gegenproben ungültig, blockiert die
  Prüfung ebenfalls, denn sie hat nichts geprüft.
- **Bekannte Grenze.** Eine Freigabe in einem `all()`- oder `race()`-Thunk lässt
  sich nicht zu `true` ändern. Diese Gegenprobe ist ungültig. Der Zweig bleibt
  trotzdem Pflicht der Abdeckung.
- **Korrektur am Beispiel.** Streicht man beim Leitbeispiel das Szenario der
  Ablehnung, bleibt der Zweig „abgelehnt“ unabgedeckt. Die Gegenprobe
  `approve` zu `true` überlebt dann nicht, ein anderes Szenario tötet sie.
  Die Abdeckung fängt die Lücke, nicht die Gegenprobe.
- **Kein Überschreiben.** Der Weg aus einem Überlebenden ist ein Szenario. Ein
  Override wäre ein eigener ADR mit Prüfpfad.
- **Veröffentlichen schließt stille Abweichungen.** Wurde seit dem Vorschlag
  eine neue Version veröffentlicht, wird der Vorschlag `stale` (Konflikt). Die
  Auslöser (Cron, Webhook) und die Beobachtung kommen von der Basisversion.
  Agents sind beim Vorschlag auf `name@version` festgelegt. Wer veröffentlicht,
  darf nicht vorgeschlagen haben.
- **Keine Härtung in 2.6.** Schritt 5 aus Abschnitt 16 entfällt. Ohne
  API-Schlüssel sind Szenarien nur geskriptet.
- **Kein Core-Release.** Alles liegt im Workflow-Modul. Release
  `workflow/v0.9.0`, zusammen mit 2.2b.

## Abweichungen und Entscheidungen (Stand Phase 2.7)

Entschieden am 14.12.2026, vor dem Bau ([ADR-0035](../adr/0035-the-engine-is-reachable-as-an-mcp-server-publishing-is-not-a-tool.md)).

- **Jede Instanz sagt, woher sie kommt.** `origin` (api, cron, webhook, child,
  mcp), `origin_ref` und `started_by` stehen auf der Instanz. Die Engine
  schreibt sie einmal beim Anlegen. Ein Client der API kann sie nicht setzen.
  Sonst wäre die Herkunft eine Behauptung des Absenders.
- **Herkunft ist Protokoll, kein Vertrauen.** Was als fremder Text gilt, hängt
  weiter an `foreign_input`. Schattenlauf und Wiederholung lesen `origin` nicht.
  Läsen sie es, würde aus fremdem Text mit Herkunft `api` der Text einer Person.
- **Alte Instanzen bleiben unbekannt.** Es gibt keine Nachtragung. Alte Starts
  über API und CLI lassen sich nicht unterscheiden. Eine teilweise Nachtragung
  ließe NULL mal „unbekannt“, mal „api“ bedeuten. Der Filter `origin=unknown`
  findet sie.
- **Ein Kind erbt `started_by`.** So lässt sich ein ganzer Teilbaum der Person
  zuordnen, die seine Wurzel gestartet hat.
- **Der Start ist ein Ereignis, kein Schritt.** Ein Schritt wäre Eingabe für den
  Prompt und würde die Prompts verschieben. Das Ereignis `started` löst keinen
  Webhook aus.
- **Die Engine ist als MCP-Server erreichbar.** Er läuft als Unterbefehl
  `workflow mcp`, nur über stdio. HTTP wäre eine zweite Netzfläche und braucht
  eine Sitzung, die am Token hängt. Das kommt später.
- **Der Server hat eine eigene Tabelle der Rechte.** Er ruft die Engine direkt
  auf. Die Sperren, die heute nur in der API sitzen (Simulator, Signale,
  Pause, Fortsetzen, Abbruch), gelten dort nicht von selbst.
- **Ein Prinzipal je Sitzung, das Token bei jedem Aufruf neu geprüft.** Das
  Admin-Token wird abgelehnt. Entzug und Rollenwechsel wirken sofort.
- **Fünf Stufen.** `read` und `author` sind Standard. `scenarios` ist
  ausschließlich: Es lässt sich nicht mit `read` oder `author` mischen, weil
  beide Code zeigen. Das ist eine Entscheidung des Betreibers. Die Regel der
  Engine, dass Vorschlagende kein Szenario eingereicht haben dürfen, bleibt der
  Rückhalt. `contents` und `ops` sind aus und brauchen die neuen Rollen
  `mcp.contents` und `mcp.ops`. `author` darf keine von beiden tragen: Wer Code
  schreibt, soll die Produktion weder lesen noch steuern.
- **Start über MCP ist fremd.** Der Text eines MCP-Clients stammt von einem
  Modell, nicht von einer Person. Deshalb setzt der Start `Foreign`.
- **Nie ein Werkzeug.** Veröffentlichen, Ablehnen, Kriterien bestätigen, Fall
  schließen, Freigaben entscheiden, Rückfragen beantworten, Schattenläufe,
  Wiederholungen und alle Verwaltung. Ein Test hält das fest.
- **Der Datenbankzugang wiegt mehr als das Token.** Der Prozess braucht die
  Datenbank-URL. Das Token legt Mandant, Stufen und den Namen im Protokoll
  fest, es isoliert nicht. Der Server läuft neben der Engine, nicht auf einem
  Laptop mit Produktionszugang.
- **Das SDK liegt im Workflow-Modul.** Anders als bei `ext/mcp`, weil es ein
  Unterbefehl derselben Datei ist. Wer die Bibliothek einbindet, übersetzt das
  SDK nicht mit.
- **Ein exportierter Fall trägt eine Marke.** Das Szenario enthält einen Block
  `case` (Instanz, Wiederholung, Zeitpunkt). Die Engine lehnt ihn beim Start
  einer Simulation ab, außer für Admin, `replay` und `shadow`. Sonst liefe ein
  Szenario mit Antworten aus der Produktion in einen Bericht, den ein
  `simulator` liest. Das ist eine Schutzvorkehrung gegen Versehen, keine
  Sicherheitsgrenze: Eine Person kann den Block entfernen. Lokal bleibt der
  Lauf erlaubt, die Datei liegt beim Betreiber.
- **Kein Core-Release.** Release `workflow/v0.10.0`.

## Abweichungen und Entscheidungen (Stand Phase 2.8)

Entschieden am 14.12.2026, vor dem Bau, gebaut bis zum selben Tag ([Bericht](bericht-phase-2-8.md); [ADR-0036](../adr/0036-a-model-probe-runs-a-scenario-n-times-on-the-real-model-against-its-own-budget.md)).
Phase 2.8 setzt die offenen Punkte um, die 2.2a bis 2.7 liegen gelassen haben.
Sie ändert keinen Prompt und braucht keinen Core-Release.

**Modell-Probe (2.2a)**

- **Die Schwelle steht in der Szenario-Datei.** `model: real` und ein Block
  `probe: {runs: 20, pass: 19}`. Die Datei ist die einzige Quelle. So
  entscheidet die CI nach dem, was geprüft wurde, nicht nach einem Flag, das
  jemand senken kann. Ein abweichendes `--runs` wird abgelehnt. `model: real`
  ohne `probe` bleibt abgelehnt, mit einer Meldung, die den Block nennt. Die
  Läufe sind auf 50 begrenzt.
- **Nichts kostet Geld aus Versehen.** `Simulate` lehnt `model: real` ab, wenn
  der Aufrufer nicht ausdrücklich einen Client und eine Kostengrenze übergibt.
  Die Optionen der Engine nutzt es dafür nie. Der Assistent und die
  Vorschlagsprüfung rufen `Simulate` mit den Optionen des Workers auf, und die
  tragen einen Client. Ohne diese Regel gäbe der Assistent das Geld des Mandanten
  aus.
- **Die Rollen prüft die Engine.** Ein Probe-Lauf auf dem Server braucht Admin
  oder `simulator`. Akteure mit dem Namen `agent:…` werden abgelehnt. Die
  Sperre für Simulatoren sitzt sonst nur in der API. Die Probe ist die erste
  Simulation, die Geld kostet.
- **Eigenes Monatsbudget, ein gemeinsames Konto.** `probe_budget_micros_month`
  je Mandant, NULL heißt abgelehnt. Das Konto `simulation_usage` bekommt eine
  Art (Schatten oder Probe) im Schlüssel. Zwei Budgets, damit eine Schleife von
  Proben in der CI nicht das Schattenbudget für Prüfungen vor dem Go-live
  aufbraucht. Ein Konto, weil Messung und Periode gleich sind. Die Engine hat
  keinen Standardbetrag. Der Betreiber setzt ihn, die Doku nennt 10 USD im Monat
  für günstige Modelle. Die Definition braucht Preise, denn gemessen wird nur
  mit ihnen.
- **Drei Ausgänge statt zwei.** `met` und `missed` betreffen das Modell.
  `incomplete` heißt: Ein Lauf endete mit Fehler (Budget, Anbieter) und die
  Schwelle ist nicht erreicht. Die CI muss „der Prompt wurde schlechter“ von
  „das Geld ist alle“ unterscheiden können. Der Bericht zählt auch, wie oft
  jede Erwartung verfehlt wurde.
- **Ohne `--probe` listet die CLI Proben nur auf.** Der Offline-Lauf bleibt
  geskriptet und kostenlos, und der Exit-Code zählt die übersprungenen Dateien
  nicht. Der Preis: Ein vergessener CI-Job verdeckt eine Regression. Darum nennt
  die Zeile die Zahl.
- **Der Assistent bekommt kein Probe-Werkzeug.** Eine Probe kostet Geld, ein
  Workflow urteilt nicht selbst, und die Agents, die er festlegt, sind nicht
  sein eigener Text. Die Vorlage zeigt dem Veröffentlichenden die letzte
  fertige Probe jedes festgelegten Agents oder „keine“. Das ist Information,
  keine Sperre. Die Vorschlagsprüfung bleibt deterministisch und lehnt
  Probe-Szenarien ab.
- **Die Probe schickt dem Modell genau, was die Produktion schickt.** Ein Test
  vergleicht die aufgezeichneten Anfragen mit dem Prompt-Golden. Frei werden
  nur Compute-Funktionen, nie `Read` oder `External`.
- **`ai` wird nach dem Bauer freigegeben, nicht nach dem Namen.** Frei ist es nur,
  wenn die Engine das `ai`-Pack selbst gebaut hat. Ersetzt ein Host es unter
  dem Namen oder liefert er eine Funktion `ai` aus einem anderen Baustein,
  wäre sonst ein Backend ohne Messung frei. Das ist eine
  Verhaltensänderung für Hosts, die `ai` überschreiben, und Voraussetzung der
  Probe.
- **Wiederholung von Agents mit Modell ist abgeschlossen.** Der Schattenlauf
  führt echte Eingaben schon mit dem echten Modell aus, die Probe misst
  Häufigkeiten. Eine Wiederholung weicht beim ersten anderen Aufruf ab und
  würde die Abweichung messen, nicht das Modell.

**Weitere Punkte (umgesetzt)**

- **MCP über HTTP.** Entscheidung steht in ADR-0035 (Revisions). `serve --mcp`,
  Sitzung am Token, Prüfung von Origin und Host.
- **Signale über die 1000 hinaus.** Eine Seite mit Cursor `after` und
  `limit`, in API und MCP. Bisher bricht die Liste bei 1000 ab.
- **Abdeckung über mehrere Simulationen.** Die API und das MCP-Werkzeug nehmen
  bis zu 50 Ids. Alle müssen fertig sein und denselben Stand haben, sonst wäre
  die Summe bedeutungslos.
- **Bench neu laufen lassen.** Seit Phase 0 steht „Bench für v0.10.x
  ausstehend“. Der Loop wurde seitdem umgebaut. Obergrenze 3 USD.

**Zurückgestellt, jeweils mit Grund und Auslöser**

- **`race()` gegen ein Signal.** Es ändert die Warte-Semantik aus ADR-0028 und
  ADR-0030: Ein Warten hielte Kinder und ein Signal, das beim Commit unter der
  Sperre der Instanz verbraucht wird. Es berührt Skript-Prüfung, Diagramm,
  Simulation und Trockenläufe der Migration. Es braucht eine eigene Revision.
  Auslöser: ein echter Workflow, der „Ergebnis des Agents oder Abbruchsignal“
  braucht.
- **Sensible Aufrufe vor einem Warten blockieren eine Migration.** Die Lösung
  braucht eine Änderung im Core (ein Hash der Argumente mit Schlüssel an den
  markierten Aufrufen) und ändert, wie wartende Instanzen über ein Upgrade
  hinweg neu laufen. Alte Marken haben keinen Hash. Dazu kommt
  Schlüsselverwaltung in der Engine, und sensible Lesezugriffe hinterlassen
  keine Zeile. Bis dahin: Instanzen auslaufen lassen oder `kill --version`.
  Auslöser: ein Mandant, den das in einer echten Migration blockiert. Dann
  zuerst Core `v0.17.0`.
- **Webhook-Adapter (Stripe, GitHub).** Jeder Anbieter hat ein eigenes
  Signaturverfahren, GitHub ohne Zeitstempel. Es braucht ein vom Anbieter
  erzeugtes Geheimnis zum Import, und die Engine kann Geheimnisse nur selbst
  erzeugen. Dazu kommt eine Zuordnung von Ereignis zu Start oder Signal je
  Mandant. Kein Kunde hat ein Format verlangt. Auslöser: der erste Kunde, der
  eines nennt.
- **Live-Strom faltet je Verbindung neu.** Es gibt keine gemessene Last, und die
  Lösung (die Faltung je Instanz im Hub teilen) ist heikel bei Nebenläufigkeit.
  Auslöser: ein Profil oder mehr als etwa 50 gleichzeitige Ströme je Instanz.
- **Mutanten, die in `all()`/`race()`-Thunks „approve“ erzwingen.** Die
  Abdeckung findet die Lücke schon. Die Lösung wäre eine neue Art Mutant und
  würde die Ausgabe der Prüfung verschieben. Der Gewinn ist klein. Auslöser:
  eine Lücke, die die Abdeckung nicht zeigt.
- **Worker im Netz eines Kunden.** ADR-0020 nennt es selbst günstig zu
  verschieben, bis jemand fragt. Auslöser: eine Anfrage.

**Nicht Teil der Phase.** Eine Probe gegen ein anderes Modell als das der
Definition (dafür einen Entwurf proben), Proben in der Vorschlagsprüfung, ein
MCP-Werkzeug für Proben, MCP-Ressourcen und -Prompts, OAuth auf `/v1/mcp` und
das automatische Löschen von Simulationen.

- **Kein Core-Release.** Release `workflow/v0.11.0`.

## Abweichungen und Entscheidungen (Stand Phase 2.9)

Entschieden am 15.12.2026, vor dem Bau, gebaut und live geprüft bis zum selben Tag ([Bericht](bericht-phase-2-9.md); [ADR-0037](../adr/0037-a-diagram-edit-is-a-typed-source-change-that-enters-the-authoring-loop-as-a-case-of-its-own.md)).
Phase 2.9 macht aus Abschnitt 20.6 ein Bauvorhaben: Kunden ändern Schwelle,
Frist und Freigabe im Diagramm. Sie ändert keinen Prompt, braucht keine neue
Skript-Funktion und keinen Core-Release.

**Bearbeiten im Diagramm (20.6)**

- **Drei Änderungen, nicht mehr.** `set_threshold` (Schwelle ändern),
  `set_deadline` (Frist ändern), `add_approval` (Freigabe hinzufügen), jeweils
  an der festen Id eines Knotens. Jede Änderung ändert nur die Stelle im Code,
  an der sie steht, alle anderen Zeichen bleiben gleich. Was nicht eindeutig
  ist, wird mit einem Code und einem nächsten Schritt abgelehnt. Bis zu zehn
  Änderungen je Aufruf, ganz oder gar nicht.
- **Das Diagramm sagt, was es ändern kann.** Jeder Knoten nennt die erlaubten
  Änderungen mit den heutigen Werten. Eine Stelle, die fast passt, nennt den
  Grund, warum nicht. Die Diagrammversion bleibt 1.
- **Die Beschriftung folgt der Zahl.** Steht in der Beschriftung genau eine
  Schreibweise der alten Zahl („über 10 000 €“), wird sie in derselben
  Schreibweise ersetzt, und die Antwort meldet, dass sich die Id des Zweigs
  ändert. Mehrere Zahlen verlangen eine ausdrückliche neue Beschriftung. Eine
  Beschriftung ohne Zahl („über Limit“) bleibt. Kommentare, die den alten Wert
  noch nennen, werden nicht umgeschrieben, sondern als Warnung mit Zeilennummer
  gemeldet.
- **Die Änderung ist beweisbar.** Nach jeder Änderung wird das Diagramm neu
  erzeugt (das prüft auch das Skript): Alle alten Knoten sind noch da, neu sind
  nur die angekündigten, und der geänderte Wert liest sich zurück. Sonst
  scheitert die Änderung, und der Code bleibt, wie er war.
- **Der Vergleich zeigt auch Werte.** `Compare` sieht nur Ids und
  Beschriftungen. Eine Schwelle hinter „über Limit“ änderte das Diagramm nicht
  und die Vorlage zeigte nichts. Darum gibt es `Changes.edited` mit Feld, alt
  und neu.
- **Das Ergebnis ist ein eigener Fall.** Er heißt `origin = diagram` und
  entsteht auf der neuesten veröffentlichten Version. Kriterien, Schnittstelle
  und Szenarien kommen aus dem Fall, der die Basis veröffentlicht hat
  (Szenarien als „übernommen“). Die Bestätigung kommt nicht mit: Nach der
  Bestätigung dürfen Kriterien nur ergänzt werden, und ein Kriterium, das die
  Änderung falsch gemacht hat, ließe sich nie mehr berichtigen. Der Entwurf
  trägt genau die Agent-Versionen der Basis, sonst würde eine Schwellenänderung
  stillschweigend einen Agent aktualisieren. Jede Änderung steht in
  `diagram_edits`: wer, auf welchem Weg, Prüfsumme vorher und nachher.
- **Übernommene Szenarien dürfen zurückgezogen werden, aber nur vor der
  Bestätigung.** Ein Autor nennt sie, es wird festgehalten und in der Vorlage
  gezeigt, und die Kriterien-Prüfsumme deckt die verbleibenden Namen. Sonst
  blockierte ein Szenario mit der alten Schwelle die Änderung für immer, oder
  jemand könnte es unbemerkt löschen.
- **Keine Selbstveröffentlichung.** Wer im Diagramm ändert, braucht die Rolle
  `author` (oder Admin). Die Regeln aus ADR-0034 bleiben: Ein Autor
  veröffentlicht nie, und wer veröffentlicht, ist nicht, wer vorgeschlagen hat.
  Eine Änderung im Diagramm betrifft genau die Kontrollen (wer gibt frei, ab
  welcher Summe, bis wann), also braucht sie zwei Personen. Eine Person mit
  zwei Zugängen kann das umgehen. Der Eintrag zeigt beide Namen.
- **Keine Simulation in der Anfrage.** Es gibt einen Richter in der
  Simulations-Warteschlange und keine Transaktion, die eine Simulation
  aushalten soll. Die Antwort ist eine statische Vorschau (neue, entfernte,
  umbenannte und geänderte Knoten, Zweige, die ein Szenario brauchen,
  Warnungen). Die Vorschlagsprüfung urteilt. Die Vorlage zeigt die Änderungen
  in Kundenworten, die Wertänderungen und übernommene Szenarien, die bei der
  Basis bestanden und jetzt scheitern.
- **Wege.** Engine, HTTP, CLI (offline ohne Datenbank und mit Datenbank) und die
  MCP-Stufe `author`. Der Assistent im Prozess bekommt nichts Neues, die
  Prompt-Goldens bleiben.

**Abgeschlossen, ohne Bau**

- **„Live-Stand rät Zweige ohne Aufruf“.** Das war in 2.4 PR11 (#119) schon
  ausgeliefert (`branch_accounts`, die Zweig-Ereignisse beim Commit). Die Liste
  der offenen Punkte führte es noch. Es wird hier nur geschlossen.

**Zurückgestellt, jeweils mit Grund und Auslöser**

- **Gespeicherte Positionen im Diagramm.** Die Anordnung gehört dem Anzeigenden,
  und ohne eine Ansicht, die Versionen nebeneinander legt und vergleicht, wäre
  sie nur Speicher ohne Leser. Auslöser: die erste Flowit-Ansicht, die
  Versionen anordnet und vergleicht.
- **Ein Entwurf im Werkzeug des Assistenten.** Er müsste einen Diagramm-Fall
  fortsetzen können. Das ändert den Prompt. Auslöser: ein Assistent, der einen
  Diagramm-Fall fortsetzen soll.
- **Eine engere Rolle `editor`.** Heute braucht die Änderung `author`. Auslöser:
  ein Mandant, dessen Kunden nur im Diagramm ändern dürfen sollen.

**Nicht Teil der Phase.** Operatoren ändern, eine Freigabe löschen, eine Frist
hinzufügen, wo keine ist, `switch` und `&&`/`||` in Bedingungen, Änderungen
durch den Assistenten im Prozess, eine Oberfläche, Kommentare umschreiben,
selbsttätiges Vorschlagen nach der Bestätigung, jede Core-Änderung, jede neue
Skript-Funktion, synchrone Simulation, Selbstveröffentlichung.

- **Kein Core-Release.** Migration 0030, Release `workflow/v0.12.0`.

**Abweichungen und Entscheidungen beim Bau**

- **Der Plan irrte bei der Selbstveröffentlichung.** Er sagte, die bestehende
  Regel verweigere es, wenn derselbe Name veröffentlicht. Sie vergleicht aber
  nur mit dem Vorschlagenden. Ein Admin (oder der CLI-Zugang „cli“) hat keine
  Rolle `author` und kann veröffentlichen, was er selbst geändert hat, sobald
  ein anderer Autor vorgeschlagen hat; der Prüfer hat es nachgestellt. Jetzt
  verweigert `PublishProposal` bei jedem Vorschlag eines Diagramm-Falls, wer
  den Fall eröffnet hat oder in den Änderungen steht, auch den Admin.
- **Wer ändert oder zurückzieht, bestätigt nicht.** Die Bestätigung der
  Kriterien soll ein unabhängiges Lesen sein. Wer im Diagramm geändert oder
  ein Szenario zurückgezogen hat, bestätigt den Fall nicht.
- **Eine neuere Änderung überholt ältere Entwürfe.** Ein früherer Vorschlag
  desselben Falls wird veraltet („a newer diagram edit on this case replaced
  this draft“), damit niemand eine Fassung veröffentlicht, die eine spätere
  Änderung stillschweigend verliert.
- **Ein abgelehnter Entwurf behält die Änderung.** Landet eine Änderung in
  einem schon bestätigten Fall mit Szenarien, wird sofort vorgeschlagen, in
  einem Sicherungspunkt. Lehnt die Prüfung den Entwurf ab, bleibt die Änderung
  gespeichert, und `next` nennt die Ablehnung.
- **Die Vorlage zeigt die Änderungen bei jedem Vorschlag eines Diagramm-Falls.**
  Ein von Hand geschriebener Entwurf trägt das Zeichen `edits_not_in_draft`.
- **MCP bekommt ein Lesewerkzeug.** `case_diagram` liefert den Entwurf des
  Falls mit `meta.code_hash`. Fehler wegen eines veralteten Hash nennen den
  aktuellen Hash nicht mehr, damit ein Entwurf nie ungesehen vorgeschlagen
  wird. Der Plan hatte kein Lesewerkzeug vorgesehen.
- **Angenommen, im ADR vermerkt.** Jeder Autor darf den Diagramm-Fall eines
  anderen weiterbearbeiten (auch einen bestätigten) und übernommene Szenarien
  vor der Bestätigung zurückziehen; die Prüfsumme ändert sich dabei, und die
  Vorlage zeigt es. Idempotenzschlüssel gelten je Mandant, nicht je Person.
  Eine Person mit zwei Zugängen umgeht die Regeln weiter.
- **`shadowed_ms` entfällt.** Ein Skript, das `ms` selbst deklariert, lehnt
  schon die Skriptprüfung ab, bevor das Diagramm entsteht.
- **Mehr Fehlercodes als geplant.** `options_unreadable`, `no_edits`,
  `too_many_edits`, `unknown_op`, `unknown_node`, `not_editable`, `bad_label`,
  `bad_position`, `bad_data_from`, `bad_on_reject`. „Nach“ einer gefalteten
  Freigabe wird nur angeboten, wenn die Ablehnung den Ablauf beendet und es
  kein `else` gibt. Altes Oktal (`010000`), ein Template-String in `ms(...)` und
  maskierte Strings sind `literal_form`; eine Beschriftung mit einer Zahl, die nicht die alte ist,
  ist `ambiguous_label`.
- **Die Beschriftungs-Schreibweisen** enthalten zusätzlich das geschützte
  Leerzeichen (U+00A0).
- **Die Hinweise am Knoten sind deutsch** (Worte, die ein Kunde liest); die
  Fehlermeldungen der Engine bleiben englisch.
- **Das Konto der CLI.** `workflow diagram edit --tenant` und `case propose-edits`
  bekommen das Authoring-Pack für den Vorschlag; die übrigen Fall-Befehle nicht.

## Teil A: Simulation

### 2. Prinzip

Jeder Aufruf aus einem Skript durchläuft heute dieselbe Kette:

**Validate → Policy → Freigabe → Handler**

Im Trockenlauf wird nur der letzte Schritt ersetzt: Statt des echten Handlers
antwortet eine Simulation. Alles davor läuft echt. Damit prüft ein Test nicht
nur, was herauskommt, sondern auch:
- ob die Argumente gültig waren,
- ob die Policy den Aufruf erlaubt, abgelehnt oder zur Freigabe gemacht hätte,
- ob die Taint-Prüfung angeschlagen hätte,
- welche Freigaben mit welcher Begründung gefragt worden wären.

### 3. Wer die Antwort liefert

Die Antwort kommt aus drei Quellen, in dieser Reihenfolge:

1. **Das Szenario** (`Simulator`, eine neue Seam im `GateConfig`). Ein Test
   legt fest: „`crm.lookup` liefert diesen Kunden, `createInvoice` scheitert
   beim zweiten Mal“. Das Szenario sieht die Argumente und darf darauf
   antworten.
2. **Die Standard-Simulation des Packs** (`FuncSpec.Simulate`). Nur das Pack
   weiß, wie eine plausible Antwort von `sendEmail` aussieht, also gehört sie
   dorthin. Sie ist zustandslos oder arbeitet auf dem Simulationszustand
   (Abschnitt 5), nie auf der echten Welt.
3. **Der echte Handler**, aber nur wo es erlaubt ist (Abschnitt 4).

Technisch liegt die Stelle schon bereit. `CallObserver.Before` läuft nach der
Policy und kann heute schon ein Ergebnis liefern, ohne dass der Handler läuft;
so funktioniert der Antwort-Cache. Ein `Simulator` darf aber nicht einfach ein
weiterer Observer sein: Bei einem Observer bedeutet „kein Treffer“, dass der
echte Handler läuft. In der Simulation muss „kein Treffer“ bei einer
schreibenden Funktion die Verweigerung bedeuten. Deshalb ist es eine eigene
Seam mit eigener Regel und kein Flag.

### 4. Ohne Simulation wird verweigert

| Klasse | Szenario-Test | Schattenlauf |
| --- | --- | --- |
| `Compute` | echt | echt |
| `Read` | Simulation nötig | echt, **nur wenn das Pack es erklärt** (entschieden, Phase 2.5); sonst Simulation nötig |
| `Write` | Simulation nötig | Simulation nötig |
| `External` | Simulation nötig | echt nur für Hosts, die das Szenario freigibt, der Tenant erlaubt und der Host je Aufruf prüft (entschieden, Phase 2.5); sonst Simulation nötig |
| `Irreversible` | Simulation nötig | Simulation nötig |
| `Effect` | `Deliver` wird nie aufgerufen | `Deliver` wird nie aufgerufen |

Fehlt eine nötige Simulation, wird der Aufruf mit einer klaren Meldung
verweigert („für `sendEmail` gibt es keine Simulation“). Der Lauf läuft
weiter, und der Bericht führt den Aufruf als Lücke. Eine Simulation, die still
echt sendet, darf es nicht geben.

Absichern lässt sich das auf zwei Wegen:

- **Ein Test über alle Packs**, analog zu `TestEveryPackFunctionIsGated`,
  verlangt für jede Funktion außer `Compute` ein `Simulate` oder eine
  ausdrückliche Ausnahme mit Begründung.
- **Die Sandbox für eine Simulation wird ohne echte Handler gebaut.** Ihr
  `SandboxBuilder` setzt jeden Handler außer bei `Compute` (und im
  Schattenlauf bei `Read`) durch eine Funktion, die verweigert. Selbst ein
  Fehler im Gate kann dann nichts Echtes auslösen.

### 5. Eigener Zustand und fremde Systeme

Eine Lehre aus Convex: Was im eigenen Zustand passiert, lässt sich trivial
simulieren, weil man ihn kopieren und verwerfen kann. Teuer zu simulieren ist
nur die fremde Welt.

- **`state` des Agents und der Zustand eines Workflows** liegen in Postgres.
  Eine Simulation läuft in einer eigenen Session: Sie startet mit einer Kopie
  des Zustands, und am Ende wird sie verworfen oder als Testfall gespeichert.
- **Ein Simulationsspeicher pro Lauf** (Schlüssel-Wert-Speicher) steht den
  `Simulate`-Funktionen zur Verfügung. So kann `createInvoice` eine Rechnung
  „anlegen“, und ein späteres `getInvoice` findet sie wieder. Ohne das wäre
  jede Simulation zustandslos, und Abläufe über mehrere Schritte ließen sich
  nicht testen.
- **Schreibende Packs, die nur Daten der Anwendung ändern** (eigene Tabellen,
  Dokumente), sollten mittelfristig in einen Speicher schreiben, der zur Phase
  gehört. Dann sind sie automatisch transaktional und simulierbar, und nur das
  wirklich Fremde bleibt eine „Action“.

### 6. Modell, Zeit, Menschen

- **LLM:**
  - Im Szenario-Test kommen die Antworten aus dem Fake-LLM, wie in den
    heutigen Tests.
  - Im Modus „Modell-Probe“ antwortet ein echtes Modell, die Funktionen sind
    simuliert.
- **Zeit:** Eine Simulation hat eine virtuelle Uhr. `sleep("2d")` und
  Freigabefristen springen sofort weiter, und der Bericht nennt die simulierte
  Dauer. Das passt zur schon festgehaltenen Uhr pro Skript-Schritt.
- **Freigaben und Rückfragen:** Das Szenario beantwortet sie, zum Beispiel
  „finance: approve“, „ask: ‚Ja, an die Buchhaltung‘“ oder „läuft ab“. Fehlt
  eine Antwort, endet der Lauf mit dem Zustand `waiting`. Das ist dann das
  Ergebnis, kein Fehler.

### 7. Vier Modi

1. **Szenario-Test (vollständig simuliert):**
   - Eingabe, Funktionsantworten und Modellantworten sind festgelegt.
   - Die Läufe sind deterministisch und laufen in der CI.
   - Der Injection-Korpus (`workflow/corpus_test.go`) ist schon so gebaut und
     wird zum allgemeinen Format.
2. **Modell-Probe:**
   - Das Modell ist echt, die Welt simuliert.
   - Das beantwortet die eigentliche Frage: Was tut der Agent mit realistischen
     Daten?
   - Weil Modelle schwanken, läuft jedes Szenario N-mal. Ergebnis ist eine
     Quote („19 von 20 korrekt“), keine Garantie. Die Auswertung folgt dem
     Bench.
3. **Schattenlauf** (entschieden, Phase 2.5):
   - Lesen geht an die echten Systeme, alles andere ist simuliert.
   - Gelesen wird nur, was das Pack als frei von Seiteneffekten erklärt.
   - Damit lässt sich ein neuer Agent oder Workflow vor dem Go-live gegen
     echte Fälle laufen lassen („Was hätte er mit den Rechnungen von gestern
     gemacht?“).
   - Voraussetzung: Eine Funktion der Klasse `Read` ist wirklich frei von
     Seiteneffekten. Lesebestätigungen, Rate-Limits und Audit-Einträge zählen
     auch als Seiteneffekte.
4. **Wiederholung eines echten Laufs** (entschieden am 14.12.2026, Phase
   2.2b, nur für beendete Workflow-Instanzen; Agents mit Modell sind durch
   Schattenlauf und Probe abgedeckt, siehe 2.8):
   - Die Engine speichert jedes Aufrufergebnis in `pack_calls`, geschlüsselt
     nach Schritt und Index.
   - Ein Produktionslauf lässt sich mit geändertem Prompt, Modell oder
     Workflow gegen diese Antworten erneut abspielen.
   - Wo der neue Lauf abweicht (anderer Aufruf an derselben Stelle), meldet
     der Bericht das; der Mechanismus ist derselbe wie bei der Erkennung von
     Abweichungen in der Outbox.
   - So entstehen Regressionstests aus echten Fällen.

### 8. Szenario und Bericht

Ein Szenario ist eine Datei im Repository der Anwendung:

```yaml
name: rechnung-ueber-limit
agent: invoicing            # oder workflow: rechnungsfreigabe
input: "Bitte Rechnung für Auftrag 4711 an Kunde Müller schicken"
model: scripted             # scripted | real (Modell-Probe)
llm:                        # nur bei scripted
  - script: |
      const k = crm.lookup("4711"); const r = createInvoice(k.id, 12500);
      sendEmail(k.email, "Ihre Rechnung " + r.id); answer(r.id)
functions:
  crm.lookup:    { returns: { id: "K-7", email: "buchhaltung@mueller.example" } }
  createInvoice: { returns: { id: "R-1", amount: 12500 } }
  # sendEmail fehlt: die Standard-Simulation des Packs antwortet
answers:
  approvals: { createInvoice: approve }
expect:
  approvals: [createInvoice]            # Betrag über dem Limit
  effects:   [{ sendEmail: { to: "buchhaltung@mueller.example" } }]
  never:     [deleteInvoice]
  status: completed
```

Eine Modell-Probe trägt ihre Schwelle in derselben Datei:

```yaml
name: klassifizieren-probe
agent: klassifizieren
input: "Rechnung 4711, Müller GmbH, 12 500 EUR, Lieferung Pumpen"
model: real                 # echtes Modell, simulierte Welt
probe: { runs: 20, pass: 19 }   # mindestens 19 von 20
expect:
  answer: { json: { kategorie: "wareneinkauf" } }
  status: completed
```

Der Bericht einer Probe nennt Läufe, bestandene, geforderte, den Ausgang
(`met`, `missed`, `incomplete`), die Fehlschläge je Erwartung und die Kosten.

Der Bericht eines Laufs enthält:
- jeden Aufruf mit Argumenten, Klasse, Entscheidung (erlaubt, abgelehnt,
  Freigabe nötig, keine Simulation) und Ergebnis;
- die gefragten Freigaben mit Begründung;
- die Effekte, die rausgegangen wären;
- die Antwort, den Endzustand, Kosten, Modellaufrufe und simulierte Dauer;
- bei `expect`: welche Erwartungen erfüllt sind.

Aufrufbar ist das so:
- **CLI:** `workflow simulate --scenario f.yaml [--runs 20]`. Proben laufen
  nur mit `--probe` und `--max-cost-micros`.
- **API:** `POST /v1/simulations`, Ergebnis als Bericht. Simulationen laufen
  auf denselben Workern, aber mit eigenen Budgets.

### 9. Grenzen

- **Eine Simulation ist nur so gut wie ihr Fake.** Weicht ein Fake von der
  echten API ab, sind die Tests grün und die Produktion scheitert. Gegenmittel:
  - Fakes aus aufgezeichneten echten Antworten erzeugen: gebaut als Export
    eines wiederholten Falls als Szenario (Modus 4, Phase 2.2b);
  - für jedes `Simulate` ein Contract-Test gegen die echte API, der außerhalb
    der CI läuft.
- **Die Modell-Probe liefert Häufigkeiten, keine Beweise.** Sicherheit kommt
  weiter aus den deterministischen Schichten: Policy, Freigaben, Taint,
  Code-Check und Outbox.
- **Der Schattenlauf liest echte Daten.** Er braucht dieselben Rollen,
  Budgets und Datenschutzregeln wie ein echter Lauf, und sein Bericht enthält
  diese Daten. Entschieden: eigene Rolle `shadow`, eigenes Monatsbudget,
  Aufbewahrung 14 Tage, Bericht für `simulator` unsichtbar.
- **Ein Schattenlauf sieht eigene simulierte Schreibzugriffe nicht.** Er liest
  den echten Stand. Deshalb sind Dateizugriffe nie echt.

## Teil B: Workflows als Code

### 10. Modell

Ein Workflow ist ein JavaScript-Skript, das ein Mensch schreibt oder ein
Modell entwirft und ein Mensch freigibt. Es läuft in derselben Sandbox und mit
denselben Mechanismen wie ein Agent-Skript:
- Determinismus,
- Cache pro Aufruf,
- Suspend,
- Fencing pro Phase,
- Outbox.

Der Unterschied: Kein Modell schreibt den Code zur Laufzeit. Der Ablauf steht
fest, und nur innerhalb eines Schritts urteilt ein Agent.

```js
// workflow: rechnungsfreigabe  (Eingabe: { auftrag })
const k = await agent("klassifizieren", { auftrag: input.auftrag });   // Schritt mit Urteil
stage("prüfung");
if (k.betrag > 10000) {
  const ok = await approve("finance", { betrag: k.betrag, kunde: k.kunde });
  if (!ok) return { status: "abgelehnt" };
}
const [rechnung, text] = await all([
  call("createInvoice", k),                         // gegatete Funktion
  agent("anschreiben", { kunde: k.kunde }),         // zweiter Agent, parallel
]);
stage("versand");
notify(k.email, text.body, { invoice: rechnung.id }); // Effect über die Outbox
const antwort = await signal("zahlungseingang", { timeout: "30d" });
return { status: antwort ? "bezahlt" : "offen" };
```

### 11. Bausteine

| Baustein | Bedeutung | Abbildung auf die Engine |
| --- | --- | --- |
| `agent(name, input)` | startet einen Unter-Agent mit Eingabe, wartet auf sein Ergebnis | eigene Agent-Zeile mit Eltern-Verweis; der Workflow suspendiert, bis das Kind `completed` ist |
| Ausgabe-Schema | Agent-Definition legt fest, was `answer()` liefern muss | Prüfung beim Abschluss, Korrektur als Schritt wie bisher |
| `approve(rolle, daten)` | feste Freigabe, nicht von der Policy abhängig | vorhandene Freigaben mit Rollen (#63) |
| `ask`, `sleep` | wie bei Agents | vorhanden |
| `all([...])`, `race([...])` | parallele Schritte | mehrere Kinder, der Workflow wacht auf, wenn alle oder das erste fertig sind |
| `signal(name, {timeout})` | wartet auf ein Ereignis von außen | neue Tabelle `signals`; API und Webhook-Eingang liefern sie |
| `stage(name)` | sichtbarer Prozessschritt | Ereignis im Feed, Spalte am Workflow |
| `call(fn, ...)` | gegatete Funktion | wie bisher |
| Effects | Seiteneffekt nach Commit | Outbox wie bisher |

`await` ist hier syntaktische Klarheit, keine Nebenläufigkeit. Der Workflow
läuft weiter wie ein Agent-Skript: Er wird an der wartenden Stelle angehalten
und später von oben erneut abgespielt, wobei die Antworten aus dem Cache
kommen.

### 12. Ausführung und ihre Grenzen

- **Wiederholung von oben kostet mit der Länge.** Jedes Fortsetzen spielt das
  Skript bis zur wartenden Stelle aus dem Cache ab. Bei Workflows mit
  hunderten Schritten ist das teuer. Abhilfe ist ein `continueAsNew(zustand)`
  wie bei Temporal: Der Workflow beginnt neu mit dem übergebenen Zustand. Eine
  Grenze für Aufrufe pro Workflow-Durchlauf erzwingt das.
- **Determinismus wird erzwungen, nicht erbeten.** Uhr und Zufall sind
  festgehalten, `eval` ist gesperrt, und der AST-Check läuft. Zusätzlich
  verweigert ein Workflow-Skript direkte Aufrufe der Klassen `External` und
  `Irreversible`; die gehen nur über Effects oder Agents (Regel 2).
- **Abweichung ist ein Fehler.** Stimmt ein erneuter Lauf nicht mit den
  festgeschriebenen Aufrufen überein, endet der Workflow mit Begründung, wie
  heute in der Outbox. Das passiert vor allem, wenn sich der Code einer
  laufenden Instanz ändert, deshalb Abschnitt 13.

### 13. Versionen laufender Instanzen

Eine Instanz läuft bis zum Ende mit der Version, mit der sie gestartet wurde.
Eine neue Version gilt nur für neue Instanzen. Für Korrekturen an laufenden
Instanzen gibt es zwei Wege:
- **ausdrücklicher Wechsel:** `workflow migrate-instances --to v3` mit einem
  Trockenlauf, der Abweichungen vorher zeigt;
- **Weichen im Code** (`if (version() >= 3)`), wie Temporals `patched()`.

So ist es für 2.4 festgelegt:
- **Der Trockenlauf spielt den bisherigen Lauf mit dem neuen Code ab.** Jeder
  Aufruf vor der wartenden Stelle muss aus dem Aufruf-Cache kommen, und das
  Skript muss an derselben Stelle mit denselben Angaben wieder warten. Sonst
  gilt die Instanz als abweichend; der Bericht nennt Aufrufnummer, vorher,
  nachher und die Zeile im neuen Code.
- **Das gespeicherte Skript wird erst nach diesem Beweis umgeschrieben.** Eine
  laufende Instanz führt ihr gespeichertes Skript aus; nur die Versionsnummer zu
  ändern gäbe altes Skript mit neuen Packs. Das Umschreiben bricht bewusst die
  Regel, dass Schritte unveränderlich sind (ADR-0031, später).
- **`version()` liefert die Version, mit der der aktuelle Lauf begann.** Eine
  Migration ändert sie nicht, `continueAsNew` schon.

### 14. Fehler und Kompensation

- **Ein scheiternder Agent oder Effect wird zum Wert im Workflow.**
  `try/catch` funktioniert; der Workflow entscheidet, ob er wiederholt,
  eskaliert (`approve`) oder abbricht.
- **Kompensation ist Code, kein Mechanismus.** Wer eine Rechnung storniert,
  wenn der Versand scheitert, schreibt das. Ein eigenes Saga-Konstrukt ist
  bewusst nicht geplant, solange kein Anwendungsfall es braucht.

### 15. Auslöser

- **Manuell und per API:** wie heute beim Start eines Agents.
- **Zeit:** Cron-Ausdrücke pro Workflow-Definition, gespeichert in einer
  Tabelle und von einem periodischen River-Job alle 30 Sekunden geprüft.
  Fünf Felder oder Kürzel, eine Zeitzone (Standard UTC), höchstens 10 je
  Definition. Der Auslöser startet die Version, mit der er veröffentlicht wurde;
  ist sie außer Dienst, wird der Zeitpunkt als „abgelehnt“ vermerkt. Überlappung:
  überspringen (Standard) oder zulassen. Verpasste Zeitpunkte: einmal nachholen
  (Standard) oder überspringen. Die Eingabe ist fest und vom Autor geschrieben.
- **Eingehende Webhooks:** ein signierter Endpunkt pro Tenant
  (`POST /hooks/{tenant}`), der eine Instanz startet oder ein Signal an eine
  laufende liefert. Die Signatur deckt Zeitstempel, `Webhook-Id` und Inhalt ab
  und gilt fünf Minuten; dieselbe Id liefert die gespeicherte Antwort, dieselbe
  Id mit anderem Inhalt ist ein Konflikt. Ungültige Aufrufe bekommen alle
  dieselbe 401-Antwort. Der Inhalt eines Webhooks gilt als fremde Eingabe.
  Welche Workflows und Signale ein Webhook erreicht, legt die Definition fest.
- **Ereignisse der Engine:** zum Beispiel „Agent X fertig“. Das braucht man
  erst, wenn Workflows einander starten; vorher reicht `agent()`.

## Teil C: Ein Assistent schreibt Workflows

### 16. Ablauf

Ein Mensch beschreibt, was er will. Ein Assistent schreibt den Workflow,
validiert ihn in Simulationsläufen und legt ihn zur Freigabe vor. Erst dann
geht er live:

1. **Absicht:** Der Mensch beschreibt den Ablauf in eigenen Worten, zum
   Beispiel „Rechnungen über 10 000 € gibt die Buchhaltung frei, dann geht die
   Rechnung per Mail raus, nach 30 Tagen ohne Zahlung eine Erinnerung“.
2. **Abnahmekriterien zuerst:** Der Assistent leitet daraus prüfbare
   Kriterien ab, *bevor* er Code schreibt, und der Mensch bestätigt sie.
   Beispiele: „über 10 000 € nie ohne Freigabe von `finance`“, „nie mehr als
   eine Erinnerung“, „`deleteInvoice` kommt nicht vor“. Aus jedem Kriterium
   wird ein `expect` in einem oder mehreren Szenarien.
3. **Entwurf:** Der Assistent schreibt den Workflow-Code gegen den Katalog
   dessen, was er benutzen darf: Agent-Definitionen mit Ein- und
   Ausgabe-Schema, Funktionen mit Klasse, Effects, Rollen. Der Katalog wird
   ihm wie heute ein Pack-Prompt gezeigt, als TypeScript-`declare`-Zeilen.
4. **Prüfschleife:** AST- und Determinismus-Check, dann alle Szenarien
   (Modus 1). Schlägt etwas fehl, liest der Assistent den Bericht, korrigiert
   und lässt erneut laufen, bis alles grün ist oder sein Budget erschöpft ist.
5. **Härtung:** Der Assistent startet keine Modell-Probe. Sie kostet Geld, und
   die Agents, die er festlegt, sind nicht sein eigener Text. Die Vorlage
   zeigt stattdessen die letzte fertige Probe jedes festgelegten Agents oder
   „keine“, und der Veröffentlichende entscheidet. Wiederholungen echter Fälle
   (Modus 4) laufen auf Wunsch des Menschen, nicht durch den Assistenten. Siehe
   „Abweichungen und Entscheidungen (Stand Phase 2.8)“.
6. **Vorlage:** Der Mensch sieht drei Dinge: den Code als Diff zur
   Vorversion, den Bericht aller Läufe und die Abdeckung (welcher Zweig und
   welche Stufe in welchem Szenario lief).
7. **Scharf schalten:** Ein Prinzipal mit passender Rolle veröffentlicht die
   Version. Es gibt keine Probezeit, in der Effekte einzeln freigegeben werden
   müssten (Entscheidung vom 12.12.2026). Die ersten Instanzen einer neuen
   Version laufen aber **unter Beobachtung**:
   - ihre Ereignisse tragen die Version und das Merkmal `watched`;
   - ein eigenes Webhook-Ereignis meldet Start, Abschluss und jeden Fehler;
   - im Tracing sind sie markiert;
   - ein Kill aller Instanzen einer Version (`kill --version`) setzt sie
     sofort außer Kraft.

   Die Beobachtung endet nach N erfolgreich abgeschlossenen Instanzen
   (Standard 20) oder per Hand.

### 17. Warum der Assistent sich nicht selbst bestätigen darf

Schreibt derselbe Assistent Code und Tests, prüfen die Tests womöglich nur,
was der Code tut, und nicht, was der Mensch wollte. Grüne Tests würden dann
nichts beweisen. Dagegen hilft:

- **Kriterien vor dem Code, vom Menschen bestätigt** (Schritt 2). Danach darf
  der Assistent Kriterien nicht mehr ändern, nur ergänzen. Jede Änderung
  erscheint in der Vorlage.
- **Szenarien von einem zweiten Agent.** Er sieht die Absicht und die
  Kriterien, aber nicht den Code, und schreibt die Szenarien, vor allem
  Grenzfälle wie genau 10 000 €, eine abgelehnte Freigabe, eine Zahlung am
  Tag 30 oder ein fehlender Kunde.
- **Invarianten, die die Engine erzwingt.** Was in der Tenant-Policy steht
  (Freigaberegeln, Allowlists, Budgets), gilt in jedem Lauf. Ein Workflow kann
  sie nicht umgehen, also muss der Test sie auch nicht beweisen.
- **Abdeckung als Pflicht.** Jeder Zweig und jede `stage` muss in mindestens
  einem Szenario laufen. Ein Zweig, den kein Szenario erreicht, blockiert die
  Vorlage.
- **Gegenproben.** Wie beim Injection-Korpus wird der Workflow gezielt
  verändert, etwa eine Freigabe entfernt oder die Schwelle verschoben. Mindestens
  ein Szenario muss dann scheitern, sonst sind die Szenarien zu schwach.

### 18. Der Assistent ist selbst ein Agent der Engine

Der Assistent braucht nichts Neues. Er läuft als Agent in der Engine, mit
eigenen Packs:

| Funktion | Klasse | Zweck |
| --- | --- | --- |
| `catalog()` | Read | Agents, Funktionen, Effects, Rollen des Tenants |
| `openCase(...)`, `reviseCriteria(...)`, `addCriteria(...)` | Write | Fall eröffnen, Kriterien schreiben und ergänzen |
| `caseInfo(caseId?)`, `caseBrief(caseId?)` | Read, nicht vertrauenswürdig | Fall lesen; `caseBrief` für den Szenario-Agent, ohne Code |
| `checkWorkflow(caseId?, entwurf)` | Read | AST, Determinismus, Typen; liest die Agents aus der Datenbank, deshalb nicht Compute |
| `simulate(caseId?, entwurf, szenarien?)` | Read | Teil A; höchstens 20 Szenarien und 3 Läufe je Aufruf |
| `coverage(caseId?, entwurf)` | Read | Zweige und Stufen ohne Szenario |
| `checkScenario(s)` | Compute | prüft ein Szenario, rein |
| `submitScenarios(...)` | Write | Szenarien in den Fall einreichen (Szenario-Agent) |
| `proposeWorkflow(caseId?, entwurf)` | Write | legt einen Vorschlag zur Freigabe ab; die Engine prüft ihn selbst |
| `publishWorkflow(version)` | gibt es für den Assistenten nicht | nur ein Mensch mit Rolle `publisher` |

Alle Funktionen sind in einer Simulation entweder ausdrücklich ausgenommen
(Read) oder liefern eine erfundene Kennung, ohne die Engine zu berühren
(Write). Ein simulierter Lauf des Assistenten schreibt nichts.

Dieselben Funktionen stehen auch über MCP bereit, mit denselben Rollen. Das
Veröffentlichen gibt es dort ebenso wenig wie für den Assistenten.

Er kann also simulieren, so oft sein Budget reicht, aber nichts scharf
schalten. Rückfragen an den Menschen stellt er mit `ask()`, und seine Arbeit
überlebt Abstürze wie jeder Agent.

## 19. Konfiguration

Vier Schichten, jede als Datei im Repository der Anwendung versioniert:

| Schicht | Inhalt | Ändert sich |
| --- | --- | --- |
| Tenant | Policy, erlaubte Hosts, Rollen, Freigaberegeln, Budgets, Webhooks | selten, durch Betrieb |
| Agent-Definition | Modell, Prompt, Packs, Allowlists, Limits, Ausgabe-Schema | mit dem Fachwissen |
| Workflow | Skript, Auslöser, Fristen, Version | mit dem Prozess |
| Szenarien | Testfälle zu Agents und Workflows | mit jeder Änderung |

So wird ausgerollt:
- Eine Änderung wird in der CI geprüft: Schema, AST-Check und alle Szenarien
  der betroffenen Agents und Workflows (Modus 1).
- Bei Änderungen an Prompts oder Modellen läuft zusätzlich eine Modell-Probe.
  Die Schwelle steht in der Datei (`probe.pass`), nicht im CI-Aufruf.
- Erst dann veröffentlicht `workflow definition put` (bald auch
  `workflow workflow put`) die neue Version.
- Ein Schattenlauf vor dem Go-live ist optional.

## 20. Das Diagramm ist die Sicht des Kunden

Kunden sollen einen Workflow nicht als JavaScript sehen müssen, sondern als
Diagramm (Entscheidung vom 12.12.2026). Der Code bleibt die Quelle der
Wahrheit, weil nur er sich reviewen, versionieren und mit Szenarien testen
lässt. Das Diagramm ist aber nicht mehr eine spätere Zugabe, sondern das, was
Kunden freigeben und im Betrieb verfolgen.

### 20.1 Erzeugt, nie gezeichnet

Das Diagramm wird aus dem Code erzeugt, mit dem Parser, mit dem die Sandbox
das Skript ausführt (`github.com/dop251/goja/parser`, schon im Code-Check im
Einsatz). Es kann deshalb nie etwas anderes zeigen als das, was läuft. Ein
von Hand gepflegtes Diagramm würde früher oder später vom Code abweichen, und
der Kunde hätte etwas freigegeben, das so nicht ausgeführt wird.

| Code | Im Diagramm |
| --- | --- |
| `stage("prüfung")` | Abschnitt mit diesem Namen; alles bis zur nächsten `stage` gehört hinein |
| `agent("klassifizieren", …)` | Schritt „Klassifizieren“ mit der Beschreibung aus der Agent-Definition |
| `approve("finance", …)` | Freigabe durch die Rolle „finance“ |
| `if` / `else`, `switch` | Verzweigung mit Bedingung (siehe 20.2) |
| `all([…])`, `race([…])` | parallele Zweige, die sich wieder treffen |
| `sleep`, `signal` | Warten auf Zeit oder Ereignis, mit Frist |
| Effect (`notify`, …) | Aktion nach außen, z. B. „Mail an Kunde“ |
| `return` / `answer` | Ende mit Ergebnis |
| alles andere | ein Kasten „Verarbeitung“, aufklappbar zum Code für Fachleute |

### 20.2 Beschriftungen, die ein Kunde versteht

Aus `k.betrag > 10000` lässt sich „Betrag über 10 000 €“ nicht immer sicher
ableiten. Deshalb gilt:

- **Namen kommen aus dem Code und den Definitionen:** `stage`-Namen, die
  Beschreibungen der Agent-Definitionen, Rollen, Effect-Namen. Das ist
  deterministisch.
- **Bedingungen bekommen eine Beschriftung im Code:**
  `if (when("Betrag über 10 000 €", k.betrag > 10000))`. `when` gibt nur den
  Wert zurück; der Text ist für das Diagramm. Der Assistent schreibt diese
  Beschriftungen mit, der Code-Check verlangt sie für jede Verzweigung im
  Workflow.
- **Wenn eine Beschriftung fehlt,** zeigt das Diagramm die Bedingung als
  Ausdruck an. Der Mangel ist sichtbar, und es wird nichts erfunden.

### 20.3 Drei Verwendungen

1. **Freigabe durch den Kunden (Teil C, Schritt 6).** Der Kunde sieht nicht den
   Diff, sondern:
   - das Diagramm;
   - die bestätigten Abnahmekriterien;
   - die Szenarien als Geschichten („Rechnung über 12 500 €: Freigabe durch
     Buchhaltung, Mail an Kunde“);
   - welche Zweige in welchem Szenario liefen. Ein grauer Zweig ist
     ungetestet, und genau dort fragt der Kunde nach.

   Der Code-Diff bleibt für Fachleute und den Assistenten.
2. **Betrieb.** Jede Instanz zeigt ihren Stand im Diagramm: aktueller
   Abschnitt, „wartet seit 2 Tagen auf Freigabe durch Buchhaltung“. Das kommt
   aus den Ereignissen, die die Engine schon schreibt, ergänzt um die Position
   im Code.
3. **Änderungen.** Bei einer neuen Version zeigt das Diagramm, was sich
   geändert hat (Schritte neu, entfallen, anders verzweigt). Das ist die
   Grundlage, auf der der Kunde eine Änderung freigibt.

### 20.4 Was dafür gebaut wird

- **Engine:** `GET /v1/workflows/{id}/diagram` und `workflow diagram` liefern
  das Diagramm als JSON (Knoten, Kanten, Beschriftungen, Position im Code).
  Mermaid gibt es als Export. Gezeichnet wird in der Oberfläche, nicht in der
  Engine.
- **Core:** Ein Aufruf im Simulationsbericht und im Feed trägt seine
  Position im Skript (Zeile, Spalte). goja kennt sie zur Laufzeit. Damit
  lassen sich Abdeckung und Stand einer Instanz auf das Diagramm legen. Das
  ist additiv und ändert keinen Prompt.
- **Code-Check:** Für Workflows (nicht für Agent-Skripte) gelten Beschriftung
  und Struktur als Pflicht: `when` an jeder Verzweigung, keine Aufrufe der
  Welt außerhalb der erlaubten Bausteine.

### 20.5 Darstellung mit Flowit

Gezeichnet wird mit [Flowit](https://github.com/mind-vm/flowit), dem eigenen
Graph-Editor für Tabler UI (Entscheidung vom 12.12.2026). Gebaut wird die
Oberfläche später; die Engine liefert von Anfang an, was Flowit ohne
Zwischenschicht versteht. Was Flowit dafür schon kann:
- **Dokumentformat FlowJSON (`version: 1`)** mit Knoten, Kanten und Handles,
  einem JSON-Schema und eigenen Knotentypen;
- **automatisches Layout**, deterministisch, mit Hinweisen pro Knoten;
- **Status-Plugin:** `setNodeStatus`, `setStatuses` und Kantenstatus für
  Hervorhebung, Badges und animierte Kanten, auch im Nur-Lese-Modus;
- **Run-Protokoll** (`RunMessage`: `node.status`, `edge.status`, `run.end`
  usw.) mit einem Runner-Plugin, das es per SSE oder WebSocket liest.

**Was die Engine liefert:**

1. **Das Diagramm als FlowJSON in einer Hülle:**
   `{"meta": {"workflow", "version", "code_hash", "diagram_version"}, "diagram": <FlowJSON>}`.
   - Die Hülle ist nötig, weil das Schema von Flowit an der Wurzel keine
     fremden Felder erlaubt.
   - Die Engine nutzt eigene kleine Typen mit denselben Feldnamen statt das
     Go-Modul von Flowit; Flowit soll keine Go-Abhängigkeit der Engine
     werden. (Das Repository war damals privat; seit Phase 3 ist es
     öffentlich unter MIT, siehe ADR-0039.) Ein Test prüft die Ausgabe gegen eine
     Kopie von `schema/flowit.schema.json`.
2. **Keine Positionen.** Die Engine lässt `position` leer bzw. auf `{0,0}` und
   gibt höchstens Layout-Hinweise (`rank`, `order`); Flowit setzt die Knoten.
   Sollen Kunden Diagramme über die Zeit vergleichen, werden die einmal
   berechneten Positionen mit der Version gespeichert.
3. **Feste Knotentypen**, die später je ein eigener Flowit-Knotentyp werden:
   `stage`, `agent`, `approval`, `branch`, `fork`, `join`, `wait`, `effect`,
   `end`, `code`. Feste Handle-Namen: `in`, `out`, bei Verzweigungen
   `when:<Beschriftung>` und `else`, bei Freigaben `approved` und `rejected`,
   `error` von jedem Schritt in einem `try` mit gefülltem `catch` zum `catch`.
   In IDs werden nur `/`, `:`, `%`, `#` und Steuerzeichen prozentkodiert.
   `data.src` verweist auf die Stelle im Code.
4. **Stabile Knoten-IDs aus der Struktur**, nicht aus Zeilennummern:
   `<stage>/<art>:<name oder laufende Nummer>`, zum Beispiel
   `pruefung/approval:finance` oder `pruefung/branch:Betrag über 10 000 €`.
   IDs dürfen sich ändern, wenn sich der Code ändert. Deshalb trägt jede
   Instanz den `code_hash` ihrer Version, und eine Live-Ansicht zeigt immer
   das Diagramm dieser Version, nie das neueste.
   Festgelegt ([ADR-0029](../adr/0029-the-diagram-is-derived-from-the-ast-calls-are-located-by-call-site.md)):
   - Der Name der Stage steht so da, wie er im Code steht. Nur `/`, `:` und
     `%` werden mit `%` maskiert.
   - Vor der ersten `stage()` ist der Stage-Teil leer: `/agent:klassifizieren`.
   - Wiederholt sich ein Name in einer Stage, heißt der Knoten `#2`, `#3`.
   - Kanten heißen `<Quelle>#<Handle>-><Ziel>`.
   - Eine Freigabe, auf die gleich ein `when` auf ihr Ergebnis folgt, wird
     mit diesem zusammengelegt: `approved` und `rejected` sind die beiden
     Zweige, die Kante trägt die Beschriftung des `when`.
5. **Live-Stand als `RunMessage`-Strom:**
   `GET /v1/workflows/instances/{id}/flowit` (SSE) übersetzt die Ereignisse
   der Engine in `node.status` und `edge.status`.

   | Ereignis der Engine | Status in Flowit |
   | --- | --- |
   | Schritt läuft | `running` |
   | Freigabe offen | `running` mit `message: "wartet auf <Rolle>"` |
   | Freigabe erteilt / abgelehnt | `done` / `error` |
   | Effect eingeplant / zugestellt / gescheitert | `queued` / `done` / `error` |
   | Zweig nicht genommen | `skipped` |
   | noch nicht erreicht | `idle` |

6. **Momentaufnahme für Nachzügler:**
   `GET /v1/workflows/instances/{id}/flowit-state` liefert
   `{code_hash, nodes: {id: {status, message?, badge?}}, edges: {id: status}}`.
   Das ist genau die Form von Flowits `setStatuses`. Flowit hat selbst keine
   Abfrage des aktuellen Stands; diese Momentaufnahme schließt die Lücke.
7. **Abdeckung aus Simulationen in derselben Form:**
   - durchlaufene Knoten: `done` mit `badge: "3×"`;
   - nie erreichte Knoten: `skipped`, nicht `idle`. In Flowit entfernt `idle`
     einen Status, es bliebe also nichts zu sehen.
8. **Zuordnung eines Aufrufs zum Knoten über die Aufrufstelle.**
   - Der Core meldet pro Aufruf die Stellen (Zeile, Spalte) im Skript,
     innerste zuerst. Die Ordnungsnummer taugt nicht: Schleifen und genommene
     Zweige verschieben sie.
   - Der Generator kennt die Stelle jedes Bausteins im Code. Aufrufe in
     Hilfsfunktionen landen beim Knoten der äußeren Stelle.
   - Die Bibliothek des Workflows läuft unter eigenem Namen, ihre Stellen
     zählen nicht.
   - `when` bleibt ungegated. Es zu gaten würde die Nummern laufender
     Instanzen verschieben. Welcher Zweig genommen wurde, folgt aus dem Weg
     zwischen zwei besuchten Knoten. Ist der Weg nicht eindeutig, bleiben die
     Knoten `idle`.
   - Grenze: Module von JS-Packs laufen ebenfalls unter dem leeren Namen.

**Was auf der Seite von Flowit wünschenswert wäre,** aber nicht nötig ist:
- ein eigener Status „wartet“;
- echte Gruppenknoten für Abschnitte (`parentId` ist reserviert, aber noch
  ohne Wirkung);
- eine Abdeckungsansicht.

Bis dahin werden Abschnitte als eigener Knotentyp oder als Rahmen gezeigt, und
Warten als `running` mit Nachricht.

**Was jetzt schon vorbereitet wird:** Nur der Vertrag oben. Diagramm und
Live-Strom entstehen mit Phase 2.3a, weil sie Workflows als Code
voraussetzen; die Positionsangaben für Aufrufe (Abschnitt 20.4) sind die
einzige Core-Ergänzung dafür.

### 20.6 Bearbeiten im Diagramm

Kunden können einfache Änderungen im Diagramm machen: eine Schwelle ändern,
eine Frist ändern, eine Freigabe hinzufügen. Das Diagramm erzeugt daraus eine
Änderung am Code. Sie geht durch dieselbe Prüfschleife wie jede andere:
Code-Check, Szenarien und Freigabe durch eine zweite Person. Strukturelle
Änderungen außerhalb dieser Muster macht der Assistent im Code, nicht das
Diagramm. Die Entscheidung steht in
[ADR-0037](../adr/0037-a-diagram-edit-is-a-typed-source-change-that-enters-the-authoring-loop-as-a-case-of-its-own.md).

Die Liste ist geschlossen. Jede Zeile nennt, was geändert werden kann und was
abgelehnt wird:

| Änderung | Was sich ändert | Was abgelehnt wird (mit Code) |
| --- | --- | --- |
| **Schwelle** (`set_threshold`) an einem Zweig mit `>`, `>=`, `<`, `<=` | Die Zahl im Vergleich. Steht sie in einer Konstante, die nur einmal vorkommt, die Konstante. Die Zahl in der Beschriftung des Zweigs folgt, wenn sie eindeutig ist | `&&`, `||`, Verneinung, `switch` (`not_a_comparison`); Hex, Exponent, negative Zahl (`literal_form`); eine Konstante, die mehrfach vorkommt (`shared_constant`, mit den Zeilen); `let` oder `var` (`reassignable`); gleicher Wert (`unchanged`); nicht endlich oder über 1e15 (`bad_value`); mehrere Zahlen in der Beschriftung ohne neue Beschriftung (`ambiguous_label`) |
| **Frist** (`set_deadline`) an einer Freigabe (`ttl`), einem Warten auf ein Signal oder `all`/`race` (`timeout`) oder einem Schlafen (`duration`) | Der Text in `ms("…")`, auch als Standard in `x ?? ms("…")` (dann als Standard gekennzeichnet) | Keine Frist vorhanden, denn sie ändert, was beim Ablauf geschieht (`no_deadline`); eine rohe Zahl in Millisekunden (`number_deadline`); keine gültige Dauer oder über 365 Tage (`bad_duration`); ein Skript, das `ms` selbst deklariert (`shadowed_ms`) |
| **Freigabe hinzufügen** (`add_approval`) vor oder nach einem Agent, einer Freigabe, einem Effekt oder einem Warten | Zwei neue Zeilen: die Freigabe und die Ablehnung mit der angegebenen Rückgabe. Die Daten kommen aus einer bestehenden Freigabe oder fehlen, dann mit Warnung | Eine Stelle in einer Schleife, einem `switch`, einer Hilfsfunktion, einem `all`/`race`-Thunk, einer Bedingung oder einem `if` ohne Klammern (`placement`); eine unbekannte Rolle (`unknown_role`, mit den vorhandenen); Daten, die an der Einfügestelle nicht sichtbar sind (`data_scope`); keine Rückgabe bei Ablehnung (`on_reject_required`) |

Nicht möglich im Diagramm sind das Ändern eines Operators, das Löschen einer
Freigabe und eine neue Frist an einer Stelle ohne Frist. Das Diagramm zeigt am
Knoten, ob und warum eine Änderung gesperrt ist.

Der Weg danach ist der übliche und nicht verkürzt: Die Änderung wird ein
eigener Fall mit den Kriterien und Szenarien der Basis, die Vorschlagsprüfung
läuft, und eine zweite Person mit der Rolle `publisher` veröffentlicht. Wer
im Diagramm geändert hat, bestätigt und veröffentlicht den Fall nicht. Die
Vorlage zeigt die Änderungen in Kundenworten („Mahnfrist (Standard) 30 d →
45 d“), von wem und auf welchem Weg, und welche übernommenen Szenarien jetzt
scheitern. Beim Leitbeispiel scheitern bei einer Schwelle von 15 000 die
Szenarien mit 12 500 €; eine längere Mahnfrist besteht alles.

Klassisches Flow-Based Programming mit Ports und Datenströmen bleibt die
falsche Grundlage. Geschäftsabläufe bestehen vor allem aus Warten, mit wenigen
und kleinen Daten.

## 21. Leitbeispiel

Als Leitbeispiel dient die **Rechnungsfreigabe** aus Abschnitt 10 (bestätigt
am 12.12.2026; ein besserer realer Fall ist nicht bekannt). Sie deckt beides ab:
- einen festen Ablauf mit Schwelle, Freigabe und Frist;
- zwei Stellen, an denen ein Agent urteilt: Klassifizierung und Anschreiben.

Ein guter Prüfstein vor Teil B: Lässt sich der Fall nur mit einem Agent und
Regeln (Policy, Freigaben) sauber lösen? Wenn ja, ist Teil B noch nicht nötig.

## 22. Roadmap

| Phase | Inhalt | Voraussetzung |
| --- | --- | --- |
| **2.0 Simulation im Core** (**erledigt**, PR #74, #76, #78; Core `v0.12.0`) | Seam `Simulator` im `GateConfig` mit Verweigerung ohne Simulation; `FuncSpec.Simulate`; Simulationsspeicher; Test „jede Funktion außer `Compute` hat eine Simulation oder eine begründete Ausnahme“; Simulationen für alle eingebauten Packs | – |
| **2.1 Szenario-Runner** (**erledigt**, PR #72, #73, #75, #79, #81, #82, #85; [Bericht](bericht-phase-2-0-2-1.md)) | Szenario-Format, Bericht, virtuelle Uhr, `workflow simulate`, `POST /v1/simulations`; Injection-Korpus auf das Format umgestellt | 2.0 |
| **2.2a Modell-Probe** (**erledigt**, PR #161, #163; `workflow/v0.11.0`; [Bericht](bericht-phase-2-8.md); [ADR-0036](../adr/0036-a-model-probe-runs-a-scenario-n-times-on-the-real-model-against-its-own-budget.md)) | N-fache Läufe mit echtem Modell und Auswertung. Die Wiederholung von Agents ist durch Schattenlauf und Probe abgedeckt und entfällt | 2.1, API-Zugang für das Modell |
| **2.2b Wiederholung beendeter Workflow-Instanzen** (**erledigt**, PR #134 bis #136, #139, #141, #143, #146; kommt mit 2.6 als `workflow/v0.9.0`; [ADR-0033](../adr/0033-a-replay-answers-a-new-version-from-an-ended-instances-record-and-reports-where-it-leaves-it.md); [Bericht](bericht-phase-2-2b.md)) | Wiederholung aus `pack_calls` mit Abweichungsbericht, Rolle `replay`, Export eines Falls als Szenario; kein Modell | 2.1, 2.5 |
| **2.3 Workflows als Code** (**erledigt**, PR #88 bis #97 und #98; Core `v0.13.0`) | Workflow-Definitionen und -Instanzen (#90), Simulation von Workflows (#92), `agent()` und Kinder (#94), Ausgabe-Schema (#95), `approve(rolle)` (#93), beobachtete Versionen und `kill --version` (#91), `all`/`race` und Fristen (#96), simulierte Kinder (#97), Skript-Prüfung `CheckWorkflow` (#88), Programmläufe im Core (#89), Leitbeispiel Rechnungsfreigabe und ADR-0028 (#98); `signal` ist nach 2.4 verschoben; [Bericht](bericht-phase-2-3.md) | 2.1 (jeder Workflow-PR bringt Szenarien mit) |
| **2.4 Auslöser und Versionen** (**erledigt**, PR #110 bis #122; `workflow/v0.6.0`, `workflow/v0.7.0`; [Bericht](bericht-phase-2-4.md)) | Signale, Cron, eingehende Webhooks; Versionierung laufender Instanzen mit Trockenlauf | 2.3 |
| **2.3a Diagramm** (**erledigt**, PR #100 bis #108; Core `v0.14.0`, `workflow/v0.5.0`; [Bericht](bericht-phase-2-3a.md)) | Diagramm aus dem AST als FlowJSON für Flowit (Abschnitt 20.5), Live-Strom und Momentaufnahme im Format des Status-Plugins, Mermaid-Export, `when`-Beschriftungen, Position im Skript für Aufrufe in Bericht und Feed, Abdeckung im Diagramm | 2.3, Core-Release |
| **2.6 Assistent als Autor** (**erledigt**, PR #137 bis #148; `workflow/v0.9.0` zusammen mit 2.2b; [ADR-0034](../adr/0034-an-assistant-proposes-and-the-engine-checks-a-person-publishes.md); [Bericht](bericht-phase-2-6.md)) | Packs `catalog`, `checkWorkflow`, `simulate`, `coverage`, `proposeWorkflow`; Kriterien vor Code; zweiter Agent für Szenarien; Abdeckungspflicht und Gegenproben; Vorlage mit Diff, Bericht und Abdeckung. Von 2.2 nur die Härtung, die für 2.6 nicht nötig ist | 2.3 |
| **2.5 Schattenlauf** (**erledigt**, PR #125 bis #133; Core `v0.16.0`, `v0.16.1`, `workflow/v0.8.0`; [Bericht](bericht-phase-2-5.md)) | Lesen echt, Rest simuliert; Datenschutz- und Rollenregeln dafür | 2.1, geklärte Read-Semantik der Packs |
| **2.7 Herkunft und MCP-Server** (**erledigt**, PR #150 bis #156; `workflow/v0.10.0`; [Bericht](bericht-phase-2-7.md); [ADR-0035](../adr/0035-the-engine-is-reachable-as-an-mcp-server-publishing-is-not-a-tool.md)) | Herkunft jeder Instanz (`origin`, `origin_ref`, `started_by`, Ereignis `started`); `workflow mcp` über stdio mit Stufen `read`, `author`, `scenarios`, `contents`, `ops`; Marke `case` an exportierten Fällen | 2.6 |
| **2.8 Modell-Probe und offene Punkte** (**erledigt**, PR #157 bis #164; `workflow/v0.11.0`; [Bericht](bericht-phase-2-8.md); [ADR-0036](../adr/0036-a-model-probe-runs-a-scenario-n-times-on-the-real-model-against-its-own-budget.md)) | Modell-Probe offline und auf dem Server mit eigenem Budget; `ai` nach dem Bauer freigegeben; MCP über HTTP; Signale mit Cursor; Abdeckung über mehrere Simulationen; Bench neu; sechs Punkte zurückgestellt | 2.6, 2.7 |
| **2.9 Bearbeiten im Diagramm** (**erledigt**, PR #165 bis #173; `workflow/v0.12.0`; [Bericht](bericht-phase-2-9.md); [ADR-0037](../adr/0037-a-diagram-edit-is-a-typed-source-change-that-enters-the-authoring-loop-as-a-case-of-its-own.md); Abweichungen beim Bau in den „Abweichungen“ zu 2.9) | Drei Änderungen am Diagramm (Schwelle, Frist, Freigabe hinzufügen) als Änderung am Code; eigener Fall `origin = diagram` mit übernommenen Szenarien; keine Selbstveröffentlichung; Engine, HTTP, CLI und MCP-Stufe `author`; Migration 0030, `workflow/v0.12.0` | 2.3a, 2.6, 2.7 |

Die Fortsetzung (Phase 3: der Workflow als Blueprint, Roadmap 3.0 bis 3.7) steht im [Fachkonzept Phase 3](fachkonzept-phase-3.md).

Schätzung grob: 2.0 und 2.1 zusammen ungefähr der Umfang von Phase 1.1;
2.3 ungefähr der Umfang von Phase 1.

## 23. Entscheidungen für ADRs

- **Simulation ist eine Seam im Gate mit Verweigerung ohne Simulation**, kein
  Observer und kein Flag (Abschnitte 3 und 4).
- **Ein Workflow ist deterministischer Code; die Welt erreicht er nur über
  Agents, Effects und Freigaben** (Regel 2).
- **Code ist die Quelle der Wahrheit; das Diagramm wird aus ihm erzeugt und ist
  die Sicht des Kunden** (Abschnitt 20).
- **Instanzen laufen mit ihrer Startversion zu Ende** (Abschnitt 13).
- **Ein Assistent darf Workflows entwerfen und simulieren, aber nie
  veröffentlichen; Abnahmekriterien kommen vor dem Code** (Abschnitte 16–18).

## 24. Offene Fragen

1. ~~Leitbeispiel~~ — entschieden, siehe unten.
2. **Prompt-Änderung:** Darf `agent()` ein Ausgabe-Schema erzwingen, das den
   Prompt des Unter-Agents ändert? Das wäre eine Prompt-Änderung und braucht
   dann einen Bench.
3. ~~Simulationen fremder Packs~~ — umgesetzt: MCP-Tools haben keine
   Standard-Simulation (`NoSimulation`); das Szenario beantwortet sie, aufgezeichnete
   Antworten kommen in 2.2b über den Export eines wiederholten Falls als
   Szenario.
4. ~~Kosten der Modell-Probe~~ — entschieden am 14.12.2026: eigenes
   Monatsbudget je Mandant, ohne Standardbetrag (NULL lehnt ab), im gemeinsamen
   Konto mit dem Schattenlauf. Die Höhe setzt der Betreiber (Phase 2.8).
5. ~~Schattenlauf in der Produktion~~ — entschieden am 14.12.2026: ja
   (Product Owner). Die Wiederholung aufgezeichneter Läufe (2.2b) bleibt
   daneben bestehen.

Entschieden am 12.12.2026:
- **Keine blockierende Probezeit**, sondern Beobachtung der ersten Instanzen
  einer neuen Version (Abschnitt 16, Schritt 7).
- **Der Assistent arbeitet von Anfang an über die API der Engine**, nicht
  lokal im CLI. Simulationen (`POST /v1/simulations`) sind deshalb Teil von
  Phase 2.1 und nicht nur ein CLI-Befehl.
- **Simulationen haben ein eigenes Kostenkonto** (`simulations.cost_micros`)
  und berühren Agent-Budgets nie.
- **Leitbeispiel ist die Rechnungsfreigabe** (Abschnitt 21).
