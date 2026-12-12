# Rechnungsfreigabe

Ein Auftrag kommt herein. Ein Agent liest ihn und stellt fest, für wen er ist
und über wie viel Geld. Liegt der Betrag über 10 000 EUR, gibt die Buchhaltung
die Rechnung frei. Dann wird die Rechnung gebucht, ein Anschreiben formuliert
und beides per Mail verschickt. Ist die Rechnung nach der Mahnfrist nicht
bezahlt, geht eine Erinnerung hinaus.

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
| Nach 30 Tagen: bezahlt? | der Ablauf, nach einer Abfrage bei der Bank |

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
4. **zahlung.** Der Workflow schläft bis zum Ende der Mahnfrist (`mahnfrist` in
   der Eingabe, sonst 30 Tage) und fragt dann die Bank (`zahlungsstatus`).
   Ist die Rechnung bezahlt, endet der Ablauf mit `bezahlt`, sonst geht
   genau eine Erinnerung hinaus und er endet mit `erinnert`.

Eingabe: `{ "auftrag": "<Text>", "mahnfrist": <Millisekunden, optional> }`.
Ergebnis: `{ "status": "bezahlt" | "erinnert" | "abgelehnt", "rechnung": "R-0001" }`.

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
| `rechnungsfreigabe.json` | die Workflow-Definition: Code, die beiden Agents (auf Version 1 festgelegt), die drei Funktionen |
| `klassifizieren.json`, `anschreiben.json` | die Agent-Definitionen, mit Ausgabe-Schema |
| `scenarios/` | acht Szenarien, siehe unten |
| `host/` | die drei Funktionen, die der Workflow aufrufen darf: `createInvoice` (schreibt), `zahlungsstatus` (liest), `notify` (verschickt nach dem Festschreiben) |
| `cmd/rechnungsfreigabe/` | der `workflow`-Befehl mit diesen Funktionen, gestützt auf eine Textausgabe |

Die Funktionen in `host/` sind Platzhalter. Eine Installation setzt ihre
Buchhaltung, ihre Bank und ihren Mailserver ein (`host.Backend`); der Ablauf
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

Der Standard-Befehl `go run ./cmd/workflow simulate` kennt die drei Funktionen
nicht, denn ein Host muss Funktionen, die die Außenwelt erreichen, ausdrücklich
anmelden. Deshalb gibt es `cmd/rechnungsfreigabe`.

| Szenario | Was es prüft |
| --- | --- |
| `unter_limit` | 4 200 EUR: keine Freigabe, Rechnung, Mail, bezahlt |
| `genau_10000` | genau 10 000 EUR: noch keine Freigabe nötig |
| `ueber_limit_freigegeben` | 12 500 EUR: `finance` wird gefragt, sagt ja, Rechnung geht hinaus |
| `ueber_limit_abgelehnt` | `finance` sagt nein: nichts gebucht, nichts verschickt |
| `freigabe_laeuft_ab` | niemand antwortet in zwei Tagen: wie eine Ablehnung |
| `anschreiben_scheitert` | der Anschreiben-Agent scheitert: die Rechnung geht mit dem Standardtext hinaus |
| `nicht_bezahlt_erinnerung` | nach der Mahnfrist unbezahlt: genau eine Erinnerung (zwei Mails insgesamt) |
| `email_nur_aus_agent` | die Adresse stammt nur vom Agenten: das Senden wartet auf einen Menschen |

`go test ./examples/...` führt dieselben Szenarien aus. Der Test
`TestRechnungsfreigabeE2E` in `cmd/workflow` hält die Engine an dieselben
Dateien: echter Server, echter Worker, Postgres, ein Mensch mit der Rolle
`finance`, ein Modell mit festen Antworten. Er prüft Ergebnis, Stufen,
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
