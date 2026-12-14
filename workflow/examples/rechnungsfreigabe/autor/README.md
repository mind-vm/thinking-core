# Der Assistent ändert die Rechnungsfreigabe

Die Rechnungsfreigabe soll sich ändern: **Ab 50 000 EUR gibt zusätzlich die
Geschäftsführung (`management`) frei.** Hier schreibt sie ein Assistent, und
zwischen seinem Vorschlag und der laufenden Version stehen die Engine und ein
Mensch ([ADR-0034](../../../../docs/adr/0034-an-assistant-proposes-and-the-engine-checks-a-person-publishes.md)).
Der Assistent schlägt vor, die Engine prüft, eine Person veröffentlicht.

Das Beispiel läuft ohne API-Schlüssel: Das Modell ist ein Skript mit festen
Antworten. Es zeigt nicht, was ein Modell schreiben würde, sondern was die
Engine damit macht.

## Wer was tut

| Wer | Was | Wodurch |
| --- | --- | --- |
| Agent `autor` ([`autor.json`](autor.json)) | eröffnet den Fall mit den Kriterien, schlägt später den Entwurf vor | Pack `author` |
| Agent `szenarien` ([`szenarien.json`](szenarien.json)) | schreibt die Szenarien, ohne den Code zu sehen | Pack `author.scenarios` |
| Workflow `autorenlauf` ([`autorenlauf.js`](autorenlauf.js)) | ruft beide in der richtigen Reihenfolge, wartet auf die Person und auf das Urteil der Engine | feste Regeln, kein Agent |
| Engine | prüft jeden Vorschlag selbst: Szenarien, Kriterien, Abdeckung, Gegenproben | `CheckProposal` |
| Person mit der Rolle `publisher` | bestätigt die Kriterien, liest die Vorlage, veröffentlicht | API oder `workflow case` und `workflow proposal` |

Der Ablauf `autorenlauf` ist ein Beispiel, kein Teil der Garantie: Was die
Engine zusichert, hängt nicht davon ab, dass er so geschrieben ist.
Veröffentlichen kann er nicht, und der Assistent auch nicht: Er hat die Rollen
`author` und `simulator`, nie `publisher`, und kein Prinzipal darf `author` und
`publisher` zugleich halten.

## Die Kriterien

Sie stehen am Anfang, ohne Code, und sind das, woran alles andere gemessen wird:

| | Kriterium |
| --- | --- |
| K1 | Über 10 000 EUR wird nie ohne Freigabe der Buchhaltung (`finance`) gebucht oder verschickt. |
| K2 | Über 50 000 EUR wird nie ohne Freigabe der Geschäftsführung (`management`) gebucht oder verschickt. |
| K3 | Genau 50 000 EUR braucht nur die Freigabe der Buchhaltung. |
| K4 | Eine Ablehnung bucht keine Rechnung und verschickt keine Mail. |
| K5 | `deleteInvoice` kommt in keinem Ablauf vor. |

## Der Ablauf, Schritt für Schritt

1. **Kriterien.** Der Workflow `autorenlauf` startet mit
   `{ definition, intent, criteria }`. Der Agent `autor` eröffnet den Fall
   (`openCase`). Code gibt es noch nicht, und die Engine würde ihn auch nicht
   annehmen: Solange die Kriterien unbestätigt sind, lehnt sie Szenarien und
   Vorschläge ab.
2. **Bestätigung.** Eine Person mit der Rolle `publisher` liest die Kriterien
   (`workflow case show`) und bestätigt den Hash, den sie gelesen hat
   (`workflow case confirm --hash ...`). Ändert sich etwas dazwischen, ist die
   Bestätigung ein Konflikt. Der Workflow wartet dafür auf das Signal
   `authoring.criteria`, höchstens sieben Tage.
3. **Szenarien.** Der Agent `szenarien` bekommt Absicht, Kriterien und die Namen,
   die der Workflow benutzt (`caseBrief`), nie den Code. Er schreibt fünf
   Szenarien: genau 10 000, 12 500 freigegeben und abgelehnt, 80 000
   freigegeben und von der Geschäftsführung abgelehnt. Keines liegt bei
   genau 50 000.
4. **Entwurf.** Der Agent `autor` liest den bisherigen Code (`caseInfo`) und
   schlägt den geänderten vor (`proposeWorkflow`, siehe
   [`modell/workflow_v2.js`](modell/workflow_v2.js)). Er darf die Szenarien
   nicht selbst geschrieben haben: Wer den Code schreibt, misst ihn nicht an
   seinen eigenen Tests.
5. **Befund: blockiert.** Die Engine prüft den Vorschlag selbst, ein Bericht des
   Assistenten zählt nicht. Sie lässt zuerst alle Szenarien laufen, dann prüft
   sie, ob jedes Kriterium einen Beleg hat, ob jede Stufe und jeder Ausgang
   jeder Verzweigung vorkam, und dann ändert sie den Code absichtlich an elf
   Stellen (Bedingung umkehren, `>` gegen `>=` tauschen, `approve` zu `true`,
   eine Mail weglassen). Jede dieser Änderungen muss ein Szenario auffallen.
   Hier fällt eine durch:

   ```
   - criterion K3 has no passing scenario
   - Grenze von 'über 50 000' (> statt >=): kein Szenario merkt es
   ```

   Der Vorschlag ist `blocked`, und niemand kann ihn veröffentlichen. Einen
   Schalter dagegen gibt es nicht; der Ausweg ist ein Szenario.
6. **Lücke schließen.** Der Workflow bekommt den Befund als Signal
   `authoring.checked`. Der Agent `szenarien` liest die Lücken
   (`caseBrief().gaps`, als Beschriftungen, nie als Code) und fügt
   [`genau_50000`](modell/szenarien/genau_50000.yaml) hinzu: genau 50 000 EUR,
   nur `finance` wird gefragt. Szenarien werden nur hinzugefügt, nie geändert.
7. **Zweiter Vorschlag: bereit.** Der Agent `autor` schlägt den Entwurf erneut
   vor (Revision 2). Jetzt hat K3 einen Beleg, und die Änderung der Grenze fällt
   `genau_50000` auf: elf von elf Gegenproben, keine offene Verpflichtung.
   Der Vorschlag ist `ready`. Der Workflow endet mit
   `{ status: "ready", runden: 2, vorschlag: ... }`.
8. **Vorlage und Veröffentlichung.** Die Person liest die Vorlage
   (`workflow proposal show --text`): die Absicht, die Kriterien mit ihrem
   Beleg, die Szenarien als Geschichten (`prüfung → rechnung → ...`, mit den
   Antworten der Freigaben), den Diff gegen Version 1 und, was der Vorschlag
   an Rechten erweitert (hier nichts). Mit `workflow proposal publish`
   (oder `POST /v1/proposals/{id}/publish`) entsteht Version 2. Sie behält die
   Trigger von Version 1, hält die Agents auf die geprüften Versionen fest und
   läuft unter Beobachtung. Ein Prinzipal mit der Rolle `author` bekommt dabei
   `403`.

Wurde in der Zwischenzeit von anderer Seite eine neuere Version veröffentlicht,
ist der Vorschlag veraltet (`409`): Er wird neu vorgeschlagen, nicht überschrieben.

## Ausprobieren

Der Test `TestAutorenlauf` geht alle zwölf Schritte über HTTP durch (Postgres
nötig: `WORKFLOW_TEST_DATABASE_URL`):

```sh
cd workflow
go test -v -run TestAutorenlauf ./examples/rechnungsfreigabe/autor/
```

`TestAutorenlauf_ABoundaryNobodyWritesStaysBlocked` ist die Gegenprobe zum
Beispiel: Der zweite Szenarienschreiber liefert ein Szenario, das richtig
aussieht und die Grenze nicht berührt (50 001 EUR, sogar mit K3
beschriftet). Der Vorschlag bleibt blockiert, die Veröffentlichung wird
abgelehnt, Version 1 bleibt die neueste.
`TestAutorenlauf_Binary` startet das gebaute Programm
`cmd/rechnungsfreigabe` (das den Assistenten einschaltet: `cli.Options.Authoring`)
gegen einen Endpunkt mit festen Antworten und führt die Person über die
Befehlszeile; mit `-v` zeigt es die Ausgabe.

Der Assistent ist Opt-in. Ein Host schaltet ihn mit
`workflow.Options.Authoring` ein und nennt dabei, welche Funktionen ein
Vorschlag überhaupt ansprechen darf; das Standardprogramm `workflow` lässt
ihn aus.

## Dateien

| Datei | Inhalt |
| --- | --- |
| `autor.json`, `szenarien.json` | die zwei Agents, mit je einem Pack |
| `autorenlauf.json`, `autorenlauf.js` | der Workflow, der beide anleitet |
| `modell/` | die Antworten des Skript-Modells: der geänderte Code und die sechs Szenarien |
| `e2e_test.go`, `binary_test.go` | die Läufe oben |
