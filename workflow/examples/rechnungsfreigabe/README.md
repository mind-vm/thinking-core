# Rechnungsfreigabe

Ein Auftrag kommt herein. Ein Agent liest ihn und stellt fest, für wen er ist
und über wie viel Geld. Liegt der Betrag über 10 000 EUR, gibt die Buchhaltung
die Rechnung frei. Dann wird die Rechnung gebucht, ein Anschreiben formuliert
und beides per Mail verschickt. Dann wartet der Workflow auf die Zahlung: Wer
sie meldet, schickt das Signal `zahlungseingang` an die Rechnungsnummer. Kommt
es nicht innerhalb der Mahnfrist, geht eine Erinnerung hinaus.

Das ist das Leitbeispiel für Workflows als Code
([Fachkonzept](../../../docs/workflow/fachkonzept-phase-2.md), Abschnitt 21).
Es zeigt, was feststeht und was ein Agent beurteilt.

## Was fest ist und was ein Agent entscheidet

| Schritt | Wer entscheidet |
| --- | --- |
| Auftrag lesen: Kunde, Betrag, Mailadresse | Agent `klassifizieren` (Urteil) |
| Liegt der Betrag über 10 000 EUR? | der Ablauf (feste Regel) |
| Freigabe durch `finance` | ein Mensch mit dieser Rolle |
| Rechnung buchen, Mail verschicken | der Ablauf, über registrierte Funktionen |
| Anschreiben formulieren | Agent `anschreiben` (Urteil) |
| Ist die Rechnung bezahlt? | die Außenwelt: Die Zahlung kommt als Signal, der Ablauf fragt nicht nach |

Der Ablauf steht in [`workflow.js`](workflow.js) und ändert sich nicht, weil ein
Modell anders antwortet. Ein Agent urteilt nur innerhalb seines Schritts, und
sein Ergebnis hat ein Schema: Der Ablauf bekommt immer `{ kunde, betrag, email }`,
nie freien Text.

## Der Ablauf

1. **prüfung.** `klassifizieren` liest den Auftrag. Über 10 000 EUR fragt der
   Workflow die Rolle `finance` und wartet, höchstens zwei Tage. Sagt
   `finance` nein oder antwortet niemand rechtzeitig, endet der Ablauf mit
   `abgelehnt`: Nichts wird gebucht, nichts verschickt. Genau 10 000 EUR
   brauchen keine Freigabe.
2. **rechnung.** Die Rechnung wird gebucht (`createInvoice`).
3. **versand.** `anschreiben` formuliert das Anschreiben und hat dafür zehn
   Minuten. Scheitert der Agent oder dauert es zu lange, geht ein
   Standardtext hinaus: Das Anschreiben soll die Rechnung nicht aufhalten. Dann
   wird die Mail verschickt (`notify`).
4. **zahlung.** Gleich nach dem Buchen macht `correlate(rechnung.id)` die
   Rechnungsnummer zur Adresse der Instanz. Dann wartet der Workflow mit
   `signal("zahlungseingang", { timeout })` auf die Zahlung, höchstens bis zum
   Ende der Mahnfrist (`mahnfrist` in der Eingabe, sonst 30 Tage). Kommt das
   Signal, endet der Ablauf mit `bezahlt`. Läuft die Frist ab, ist das Ergebnis
   `null`: Es geht genau eine Erinnerung hinaus, und er endet mit `erinnert`.
   Das Signal schickt, wer die Zahlung kennt, an Workflow und Schlüssel, ohne
   die Instanz zu kennen (`Engine.Signal` mit `Definition: "rechnungsfreigabe"`
   und `Key: "R-0001"`). Eine Zahlung nach dem Ablauf der Frist kommt zu spät:
   Die Erinnerung ist hinaus, das Signal bleibt liegen.

   Der Schlüssel gehört der Instanz, solange sie läuft; eine zweite lebende
   Instanz mit derselben Nummer bekommt beim `correlate` einen Fehler, den das
   Skript abfangen kann. Ein einmal gesetzter Schlüssel ändert sich nicht.

Eingabe: `{ "auftrag": "<Text>", "mahnfrist": <Millisekunden, optional> }`.
Ergebnis: `{ "status": "bezahlt" | "erinnert" | "abgelehnt", "rechnung": "R-0001" }`.

## Das Diagramm

So sieht der Kunde den Ablauf. Das Diagramm wird aus `workflow.js` erzeugt
(im Ordner `workflow/`: `go run ./examples/rechnungsfreigabe/cmd/rechnungsfreigabe
diagram --file examples/rechnungsfreigabe/rechnungsfreigabe.json --definitions
examples/rechnungsfreigabe --format mermaid`), nie gezeichnet; ändert sich der Code, ändert es sich mit. Für
Flowit gibt es dasselbe als FlowJSON, dazu den Stand einer laufenden Instanz
und die Abdeckung der Szenarien (`simulate --coverage`).

```mermaid
flowchart TD
    %% /agent:klassifizieren
    n1["klassifizieren"]
    %% prüfung/stage:prüfung
    n2[["prüfung"]]
    %% prüfung/branch:über Limit
    n3{"über Limit<br/>#gt; 10 000"}
    %% prüfung/approval:finance
    n4{{"Freigabe durch finance<br/>Frist 2d"}}
    %% prüfung/end:1
    n5(("Ende"))
    %% rechnung/stage:rechnung
    n6[["rechnung"]]
    %% rechnung/code:createInvoice
    n7["createInvoice"]
    %% rechnung/fork:1
    n8(("Parallel (alle)<br/>Frist 10m"))
    %% rechnung/agent:anschreiben
    n9["anschreiben"]
    %% rechnung/join:1
    n10(("Zusammenführung"))
    %% versand/stage:versand
    n11[["versand"]]
    %% versand/effect:notify
    n12>"notify"]
    %% zahlung/stage:zahlung
    n13[["zahlung"]]
    %% zahlung/wait:signal zahlungseingang
    n14(["wartet auf Signal „zahlungseingang“<br/>Frist 30d (Standard)"])
    %% zahlung/branch:bezahlt
    n15{"bezahlt"}
    %% zahlung/end:1
    n16(("Ende"))
    %% zahlung/effect:notify
    n17>"notify"]
    %% zahlung/end:2
    n18(("Ende"))
    n1 --> n2
    n2 --> n3
    n3 -->|"über Limit"| n4
    n4 -->|"nicht freigegeben"| n5
    n4 -->|"freigegeben"| n6
    n3 -->|"sonst"| n6
    n6 --> n7
    n7 --> n8
    n8 --> n9
    n9 --> n10
    n10 --> n11
    n11 --> n12
    n12 --> n13
    n13 --> n14
    n14 --> n15
    n15 -->|"bezahlt"| n16
    n15 -->|"sonst"| n17
    n17 --> n18
```

## Was die Engine für Sie sicherstellt

- **Die Mail geht genau einmal hinaus.** Sie wird erst verschickt, nachdem der
  Schritt festgeschrieben ist; stirbt der Prozess vorher, geht keine hinaus.
  Ein Neustart mitten im Ablauf wiederholt keinen Aufruf, der schon im
  Protokoll steht. Nur wenn ein Prozess zwischen dem Buchen und dem
  Festschreiben stirbt, läuft `createInvoice` ein zweites Mal; ein echtes
  Buchhaltungssystem sollte deshalb nach Kunde und Auftrag deduplizieren.
- **Wartezeit kostet nichts.** Zwei Tage auf eine Freigabe oder dreißig Tage
  Mahnfrist halten keinen Prozess am Leben. Der Workflow wird später von
  vorn abgespielt, und was er schon getan hat, kommt aus dem Protokoll.
- **Mails an fremde Adressen brauchen einen Menschen.** Steht die Mailadresse
  nur in der Antwort des Agenten und nirgends in dem, was ein Mensch
  eingegeben hat, verschickt der Workflow nicht von selbst: Jemand muss das
  Senden erst bestätigen (Szenario `email_nur_aus_agent`).
- **Die Freigabe ist fest.** Sie hängt nicht von den Regeln des Mandanten ab:
  Nur die Rolle `finance` (oder das Mandantentoken) kann sie erteilen.

## Dateien

| Datei | Inhalt |
| --- | --- |
| `workflow.js` | der Ablauf |
| `rechnungsfreigabe.json` | die Workflow-Definition: Code, die beiden Agents (auf Version 1 festgelegt), die zwei Funktionen |
| `klassifizieren.json`, `anschreiben.json` | die Agent-Definitionen, mit Ausgabe-Schema |
| `scenarios/` | acht Szenarien, siehe unten |
| `host/` | die zwei Funktionen, die der Workflow aufrufen darf: `createInvoice` (schreibt) und `notify` (verschickt nach dem Festschreiben) |
| `autor/` | der Assistent ändert den Workflow: zwei Agents, ein Ablauf, ein Durchgang mit Prüfung durch die Engine ([README](autor/README.md)) |
| `cmd/rechnungsfreigabe/` | der `workflow`-Befehl mit diesen Funktionen, gestützt auf eine Textausgabe |

Die Funktionen in `host/` sind Platzhalter. Eine Installation setzt ihre
Buchhaltung und ihren Mailserver ein, und ihre Bank meldet die Zahlung als Signal (`host.Backend`); der Ablauf
ändert sich dadurch nicht.

## Szenarien ausführen

Szenarien laufen ohne Datenbank, ohne Modell und ohne Netz. Die Uhr ist
virtuell, die 30 Tage Mahnfrist kosten keine Sekunde:

```sh
cd workflow
go run ./examples/rechnungsfreigabe/cmd/rechnungsfreigabe simulate \
  --definitions examples/rechnungsfreigabe \
  --scenario examples/rechnungsfreigabe/scenarios
```

Der Standard-Befehl `go run ./cmd/workflow simulate` kennt die zwei Funktionen
nicht, denn ein Host muss Funktionen, die die Außenwelt erreichen, ausdrücklich
anmelden. Deshalb gibt es `cmd/rechnungsfreigabe`.

| Szenario | Was es prüft |
| --- | --- |
| `unter_limit` | 4 200 EUR: keine Freigabe, Rechnung, Mail, die Zahlung kommt nach zehn Tagen: bezahlt |
| `genau_10000` | genau 10 000 EUR: noch keine Freigabe nötig |
| `ueber_limit_freigegeben` | 12 500 EUR: `finance` wird gefragt, sagt ja, Rechnung geht hinaus |
| `ueber_limit_abgelehnt` | `finance` sagt nein: nichts gebucht, nichts verschickt |
| `freigabe_laeuft_ab` | niemand antwortet in zwei Tagen: wie eine Ablehnung |
| `anschreiben_scheitert` | der Anschreiben-Agent scheitert: die Rechnung geht mit dem Standardtext hinaus |
| `nicht_bezahlt_erinnerung` | kein Signal: nach der Mahnfrist läuft das Warten ab, genau eine Erinnerung (zwei Mails insgesamt) |
| `email_nur_aus_agent` | die Adresse stammt nur vom Agenten: das Senden wartet auf einen Menschen |

`go test ./examples/...` führt dieselben Szenarien aus. Der Test
`TestRechnungsfreigabeE2E` in `cmd/workflow` hält die Engine an dieselben
Dateien: echter Server, echter Worker, Postgres, ein Mensch mit der Rolle
`finance`, ein Modell mit festen Antworten. Er liefert die Zahlung mit `Engine.Signal` an Workflow und Rechnungsnummer. Er prüft Ergebnis, Stufen,
Anzahl der Mails, die Rolle der Freigabe und dass beide Agents beendet sind.

## Veröffentlichen

Die Agents zuerst, dann der Workflow, der sie mit ihrer Version festhält:

```sh
workflow definition put --tenant $TENANT --file klassifizieren.json
workflow definition put --tenant $TENANT --file anschreiben.json
workflow check --file rechnungsfreigabe.json
workflow definition put --tenant $TENANT --file rechnungsfreigabe.json
```

Die ersten Instanzen einer neuen Version laufen unter Beobachtung; ein Fehler
lässt sich mit `workflow kill --tenant $TENANT --definition rechnungsfreigabe --version N`
sofort stoppen, und die Version startet danach nichts mehr.
Die Modellnamen in den Agent-Definitionen (`gpt-5-mini`) sind Beispiele; setzen
Sie das Modell Ihres Anbieters ein.
