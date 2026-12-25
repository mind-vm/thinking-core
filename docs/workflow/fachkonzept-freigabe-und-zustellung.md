# Fachkonzept: Freigabe, Zustellung und Aufbewahrung

Stand: 25.12.2026 · Status: Entwurf, Punkte 1 bis 5 gebaut · Anlass: das Produkt flowbook · Grundlage:
[Fachkonzept Phase 2](fachkonzept-phase-2.md), [Fachkonzept Sprachen](fachkonzept-sprachen.md)

## 1. Ziel

flowbook baut Abläufe wie diesen: Kundenmail kommt rein, KI ordnet sie ein, eine Reklamation wird zum
Datenbankeintrag, ein Mensch gibt den Antwortentwurf frei, die Mail geht raus. Dafür fehlen der Engine fünf Fähigkeiten:

| Nr. | Fähigkeit | Reihenfolge |
| --- | --- | --- |
| 1 | Freigabe mit geändertem Inhalt | zuerst |
| 2 | Zustellung mit unklarem Ausgang | zuerst |
| 3 | Fristablauf mit Erinnerung und Weitergabe | danach |
| 4 | Warten bei ungültigem Zugang | danach |
| 5 | Aufbewahrung und Löschung | danach |

Alles sitzt an der Grenze `wf.*` oder darunter und gilt für JavaScript und Python. Neue Wörter im Skript: nur `review`.

## 2. Was die Engine heute tut

| Punkt | Heute | Wo |
| --- | --- | --- |
| Freigabe | `approve()` liefert `true` oder `false`. Den Grund und ob die Frist ablief, erfährt das Skript nicht. In der Datenbank sind `denied` und `expired` getrennt | `wfpack.go`, `control.go` |
| Zustellung | Ein Effect wird erst **nach** dem Commit zugestellt. Das Skript bekommt nur eine Quittung und läuft weiter, oft bis zum Ende. Wiederholt wird nach einem Absturz **und nach jedem gemeldeten Fehler**, bis zu 10-mal, immer mit demselben Schlüssel | `effects.go`, `outbox.go` |
| Frist | Ein Timer je Freigabe. Danach gilt sie als abgelehnt | `expire.go` |
| Pausieren | Von Hand und bei erschöpftem Budget. Während einer Pause lässt sich keine Freigabe entscheiden | `control.go` |
| Aufbewahrung | Fristen gibt es für Schattenläufe, Replays, Vorschläge, Auslöser und eingehende Webhooks. Für Instanzen gibt es keine | `expire.go` |

**Folge für Punkt 2:** Ein ungeklärter Schritt kann den Ablauf nicht anhalten, denn der ist meist schon weiter. „Ungeklärt"
ist deshalb ein Zustand der **Zustellung**, nicht der Instanz.

## 3. Freigabe mit geändertem Inhalt

### Im Skript

```python
r = review("support", {"to": mail["from"], "subject": s, "body": entwurf}, edit=["subject", "body"], ttl="2d")
if r["approved"]:
    send_mail(r["data"]["to"], r["data"]["subject"], r["data"]["body"])
```

| Feld von `r` | Bedeutung |
| --- | --- |
| `approved` | Ja oder Nein |
| `data` | der Inhalt, mit den Änderungen des Menschen; bei Nein der ursprüngliche |
| `edited` | Namen der geänderten Felder, leer ohne Änderung |
| `expired` | die Frist lief ab; dann ist `approved` falsch |
| `withdrawn` | die Freigabe wurde von außen zurückgezogen; dann ist `approved` falsch. |
| `reason` | was der Mensch dazu geschrieben hat, oder warum zurückgezogen wurde |

### Entscheidungen

| Nr. | Entscheidung | Warum |
| --- | --- | --- |
| **F1** | **Ein neues Wort `review`, `approve` bleibt unverändert** | `approve()` liefert einen Wahrheitswert. Bestehende Skripte und wartende Instanzen dürfen sich nicht ändern. |
| **F2** | **Das Skript nennt die änderbaren Felder** (`edit`). Alles andere weist die Engine zurück | Sonst könnte jemand beim Korrigieren eines Textes den Empfänger oder Betrag ändern, ohne dass der Autor damit rechnet. |
| **F3** | **Gespeichert wird nur, was geändert wurde.** Der Rest kommt aus dem Aufruf | Der Freigebende sieht den Inhalt ohne Geheimnisse. Käme alles von ihm zurück, stünde ein Platzhalter in der Mail. Ein geändertes Feld mit Platzhalter wird abgelehnt. |
| **F4** | **Protokoll:** Original, geänderte Felder, Person, Zeit an der Freigabe. Im Ereignis stehen nur die Feldnamen | Ereignisse gehen an Webhooks. Inhalte gehören dort nicht hin. |
| **F5** | **Zwei Ausgänge wie heute:** freigegeben und abgelehnt. Ablauf ist abgelehnt mit `expired`, Zurückziehen mit `withdrawn` | Bild und Prüfung kennen diese zwei. Ein eigener Zweig entsteht erst, wenn das Skript eines der Felder abfragt. |

### Fremder Text (Taint)

Heute gilt: Steht das Ziel einer Mail in fremdem Text und in keinem Text eines Menschen, fragt die Engine nach.

**Regel für Änderungen:** Vertrauenswürdig ist nur, was der Mensch **hinzugefügt** hat. Eine Adresse, die im geänderten Feld
steht und im Original dieses Feldes nicht, stammt von ihm. Stand sie schon vorher da, bleibt sie fremd. Sonst würde ein
korrigierter Tippfehler eine untergeschobene Adresse freischalten.

**Entscheidung O1** (von flowbook als zugestimmt gemeldet, 25.12.2026)**:** Im Leitbeispiel kommt der Empfänger aus der Kundenmail. Nach der Freigabe des Entwurfs fragt die Engine
beim Senden deshalb ein zweites Mal. Lösung: `review(..., confirm=["to"])`. Der Freigebende sieht diese Felder
hervorgehoben, und sein Ja gilt für genau diese Werte in dieser Instanz. Das lockert eine Schutzregel und
kommt deshalb als eigener PR nach Punkt 1. Verglichen wird der ganze Wert, Zeichen für Zeichen; ein Wert, der mit
Platzhalter gezeigt wurde, gilt nie als bestätigt, und für gestartete Agenten gilt die Zusage nicht. Ein Test beweist, dass eine andere oder später geänderte Adresse weiter
nachfragt.

### Schnittstelle

```go
type Decision struct {
	Approve bool
	Reason  string
	Edits   map[string]json.RawMessage // changed fields by name; only with Approve
	Actor   Actor
}
```

- `POST /v1/approvals/{id}` nimmt zusätzlich `edits`. Die Liste der Freigaben nennt `editable` und `edits`.
- Neue Spalten in `approvals`: `editable text[]`, `edits json`.
- Im Core: ein eigener Wartegrund `SuspendReview`, der nur mit einem Wert beantwortet werden kann. `review` wartet
  wie `signal` in seinem eigenen Aufruf und nicht am Gate. Das Gate kennt nur Ja und Nein: Eine Antwort mit Wert öffnet
  es nicht, und ein bloßes Ja gibt keinen `review` frei. Ein Nein ist bei `review` ein Ergebnis und kein Fehler, den die Bibliothek
  am Wortlaut erkennen muss.
- Zurückgewiesen (`400`, die Frage bleibt offen) werden auch: eine andere Art von Wert (Text wird Liste), Änderungen bei
  einem Nein und Änderungen bei `approve()`. Ein Feld mit gleichem Inhalt zählt nicht als geändert.

### Folgen

| Thema | Folge |
| --- | --- |
| Wiederanlauf | Das Ergebnis von `review` liegt wie jedes andere im Aufruf-Cache. Ein erneuter Lauf bekommt denselben Text |
| Replay | liest die Änderungen aus der Freigabe und gibt sie wieder |
| Migration wartender Instanzen | `edit` gehört zu den Argumenten. Ändert die neue Version die Liste, passt der Aufruf nicht mehr, und die Migration sagt das |
| Simulation | Antworten im Szenario bekommen `edits`. Unerlaubte Felder lässt auch die Simulation nicht zu |
| Gegenproben | Zwei je `review`: immer freigegeben, und die Änderung des Menschen geht verloren. Die zweite fällt nur auf, wenn ein Szenario etwas ändert |

## 4. Zustellung mit unklarem Ausgang

```go
type Effect struct {
	// ...
	// Unrepeatable says that performing it twice does harm and that the
	// receiver does not recognise Delivery.Key.
	Unrepeatable bool
}

// NotPerformed marks an error after which certainly nothing has happened, so
// that an Unrepeatable effect may be tried again.
func NotPerformed(err error) error
```

| Ausgang eines Versuchs | wiederholbar (wie heute) | `Unrepeatable` |
| --- | --- | --- |
| kein Fehler | zugestellt | zugestellt |
| `NotPerformed(err)` | erneut | erneut |
| `Permanent(err)` | gescheitert | gescheitert |
| anderer Fehler, Zeitüberschreitung | erneut | **ungeklärt** |
| Absturz während des Versuchs | erneut | **ungeklärt** |

| Nr. | Entscheidung | Warum |
| --- | --- | --- |
| **Z1** | **Im Zweifel ungeklärt.** Nur wer sicher weiß, dass nichts geschah, sagt `NotPerformed` | Bricht die Verbindung nach dem Senden ab, meldet SMTP einen Fehler, und die Mail ist trotzdem raus. |
| **Z2** | **Der Beginn eines Versuchs wird vor dem Versuch gespeichert** | Nur so ist nach einem Absturz erkennbar, dass etwas geschehen sein kann. |
| **Z3** | **Ein Mensch entscheidet:** wurde ausgeführt, erneut ausführen, nicht mehr ausführen | Das Dritte fehlt in der Anforderung. Ohne es bliebe die Zustellung offen, wenn der Kunde längst angerufen wurde. |
| **Z4** | **Entscheiden darf, wer die Funktion freigeben dürfte** (Regeln des Mandanten) | Eine zweite Rechteverwaltung wäre unnötig. |
| **Z5** | **Die Instanz läuft weiter** und zeigt die offene Zustellung an | siehe Abschnitt 2 |
| **Z6** | **Meldet sich ein totgeglaubter Versuch doch noch als zugestellt, gewinnt das** | So verhält es sich heute schon nach einem Abbruch. |

**Grenze:** Genau einmal garantiert auch das nicht. „Erneut ausführen" kann eine zweite Mail auslösen, dann aber mit Wissen
eines Menschen.

### Schnittstelle

- `Engine.Effects(tenant, status)` und `Engine.ResolveEffect(tenant, id, EffectDecision{Outcome, Reason, Actor})` mit
  `performed`, `retry` und `abandon`
- `GET /v1/effects?status=unclear`, `POST /v1/effects/{id}`
- Ereignisse `effect_unclear` und `effect_resolved`, beide auch als Webhook
- Neue Spalten in `outbox`: `unrepeatable`, `attempt_started_at`, `decided_by`, `decision_reason`, `decided_at`; neuer
  Zustand `unclear`

### Folgen

| Thema | Folge |
| --- | --- |
| Wiederanlauf | keine, das Skript sieht weiter nur die Quittung |
| Replay, Migration | keine, beide lesen Name und Argumente der Zustellung |
| Simulation | stellt nichts zu. Der Bericht nennt Effekte, die ungeklärt enden können |
| Abbruch einer Instanz | Eine ungeklärte Zustellung bleibt offen, denn sie kann geschehen sein |

## 5. Fristablauf, Parken und Zurückziehen

```python
review("support", data, edit=["body"], ttl="2d", remind="1d", then={"role": "teamleitung", "ttl": "1d"})
```

- **Erinnerung** (`remind`): nach dieser Zeit ein Ereignis `approval_reminder`. Wen es wie erreicht, entscheidet die App.
- **Weitergabe** (`then`): Nach der Frist geht **dieselbe** Freigabe an die nächste Rolle, mit neuer Frist. Danach gilt sie als
  abgelaufen. `then` darf eine Liste sein, höchstens fünf Stufen.
- **Vertretung:** Die bisherige Rolle darf weiter entscheiden. Ein spätes Ja der zuständigen Person ist besser als keines.
- **Weiterlaufen ohne Entscheidung:** kein eigener Schalter. Das Skript fragt `expired` ab und bestimmt, was dann gilt. So
  steht es sichtbar im Ablauf.
- Gilt auch für `approve()`. Dort bleibt der Ablauf ein Nein.

**Folgen:** Der Timer prüft beim Auslösen, ob seine Frist noch gilt; ein alter Timer tut nichts. Ein Replay gibt auch
die verstrichenen Stufen wieder. In der Simulation löst `expire` die nächste Stufe aus, eine Liste von Antworten geht
sie durch. Für eine wartende Instanz sind andere Fristen andere Argumente, wie heute bei `ttl`.

### Parken

Die Sachbearbeitung wartet auf eine Auskunft und kann noch nicht entscheiden. `PostponeApproval(id, until, reason)`
verschiebt Frist, Erinnerung und Weitergabe auf einen Zeitpunkt. Das darf, wer entscheiden darf. **Obergrenze:** Der
Workflow nennt sie (`postpone="14d"`, alles Parken zusammen), so steht sie sichtbar im Ablauf. Ohne Angabe ist es noch
einmal die Frist der laufenden Stufe. Ohne Grenze ließe sich jede Weitergabe umgehen. Jedes Parken steht mit
Person, Zeitpunkt und Grund im Protokoll. Das Skript merkt davon nichts. Die Erinnerung behält ihren Abstand zur Frist.
`postpone=0` verbietet das Parken.

### Zurückziehen

Jemand hat die Kundenmail direkt beantwortet. Die App schließt die offene Freigabe mit
`WithdrawApproval(id, reason, actor)`. Das Skript bekommt `approved` falsch und `withdrawn` wahr, bei `approve()` ein
`false`.

- Zurückziehen darf der Token des Mandanten, also die App, und wer entscheiden darf.
- **Grenze:** Ist die Freigabe schon erteilt, kommt ein Fehler zurück. Die Mail ist dann eingereiht oder schon draußen. Wer
  auch das abdecken will, braucht zusätzlich das Stornieren einer noch nicht begonnenen Zustellung. Dafür kommt
  `CancelEffect` im selben PR dazu, und zwar nur **vor dem ersten Versuch**. Zwischen zwei Versuchen läuft zwar keiner, aber
  der erste kann angekommen sein. „Storniert" wäre dann ein Versprechen, das niemand halten kann.
- Im Szenario: Antwort `withdraw`. Replay liest den Zustand aus der Freigabe.

## 6. Warten bei ungültigem Zugang

```go
// NeedsConnection says that a call or a delivery failed because the named
// connection has to be signed in again. Nothing has happened yet.
func NeedsConnection(connection string, err error) error

func (e *Engine) ConnectionReady(ctx context.Context, tenantID, connection string) (woken int, err error)
```

| Stelle | Was geschieht |
| --- | --- |
| Funktion im Skript oder Agenten | Die Instanz wartet, Grund `connection`. Nach `ConnectionReady` läuft derselbe Aufruf noch einmal |
| Zustellung | Zustand `blocked`, zählt nicht als Versuch. Nach `ConnectionReady` wird zugestellt |

- **Warten statt Pausieren:** Eine pausierte Instanz nimmt keine Freigaben an und braucht jemanden, der sie einzeln
  fortsetzt. Warten endet von selbst für alle Betroffenen.
- **Der Name der Verbindung ist Sache der App.** Die Engine speichert ihn nur und verwaltet keine Zugangsdaten.
- Ein Ereignis `connection_needed` meldet den ersten Fall. Die App sperrt die Verbindung und benachrichtigt.
- **Kein verlorenes „wieder bereit":** Meldet sich jemand an, während der gescheiterte Aufruf noch gespeichert wird, wartet
  die Instanz nicht, sondern versucht es sofort noch einmal. Sonst wartete sie auf eine Meldung, die schon kam.
- **Zu früh gemeldet** schadet nicht: Der Aufruf scheitert wieder, die Instanz wartet wieder, und das Ereignis kommt erneut.
- Eine zurückgehaltene Zustellung lässt sich noch stornieren, denn es ist nichts geschehen.
- **Bedingung:** Der Handler meldet das nur, solange nichts geschehen ist. Sonst liefe der Aufruf doppelt.

**Folgen:** In der Migration ist eine so wartende Instanz nicht beweisbar, sie muss erst weiterlaufen. Fristen von
`all`/`race` laufen weiter. Die Simulation ruft keine echten Handler auf und kennt den Fall nicht;
ein Schattenlauf endet mit einem Fehler, der die Verbindung nennt.

## 7. Aufbewahrung und Löschung

| Löschen | Behalten |
| --- | --- |
| Schritte, Zustand, Ergebnis, Fehlertext der Instanz | Beginn, Ende, Status, Version, Kosten, Laufzeiten |
| Ergebnisse von Aufrufen, Signale, Eingaben, Nachrichten | Name, Zeit und Ausgang jedes Aufrufs und Zweigs |
| Inhalt, Änderungen, Grund und Skript einer Freigabe | wer wann wie entschieden hat, Rolle, geänderte Feldnamen, Prüfsumme des Inhalts |
| Argumente und Fehlertexte einer Zustellung | Name, Schlüssel, Zustand, Zeit, wer entschieden hat |
| Inhalte der Ereignisse, Schlüssel der Instanz, offene Webhook-Texte | Art und Zeit der Ereignisse |

- **Frist je Workflow**, sonst die des Mandanten. Ohne Angabe wird nichts gelöscht, wie heute. Sie ist eine eigene
  Einstellung (`SetRetention`) und kein Feld der Definition: Versionen ändern sich nie, die Frist muss aber auch für
  Instanzen älterer Versionen gelten. Und ein neu veröffentlichter Workflow darf sie nicht versehentlich aufheben.
- **Erst zählen, dann löschen:** Eine neue Frist gilt auch für längst beendete Instanzen. Ein Probelauf sagt vorher, wie
  viele es trifft.
- **Neue Spalten** fallen auf: Ein Test verlangt für jede, dass sie geleert wird oder dass dort steht, warum sie bleibt. In
  Ereignissen bleibt nur, was auf einer Liste steht.
- **Gezählt ab dem Ende** der Instanz. Kinder werden mit ihrem Auftraggeber gelöscht. Eine offene oder ungeklärte
  Zustellung hält die Löschung auf, denn sie braucht ihre Argumente.
- **Je Person:** Die Engine kennt keine Personen. Sie bietet `EraseContent(tenant, instance)`, die App weiß, welche Instanzen
  zu wem gehören. Halten offene Zustellungen die Löschung auf, kommt ein Fehler mit deren Liste zurück. Die App lässt sie
  entscheiden und löscht dann. Dasselbe gilt für eine Instanz, die noch läuft: erst beenden, dann löschen.
- **Nicht erfasst:** Datensicherungen, Traces, Protokolle der App und was Empfänger schon haben.

**Folgen:** Replay, Schattenlauf und Ansicht der Schritte sagen für gelöschte Instanzen, dass die Inhalte gelöscht sind, statt
leer zu wirken. Migration betrifft nur laufende Instanzen, also keine gelöschten.

**Offene Frage O2:** Schattenläufe, Replays und Szenarien aus echten Fällen sind Kopien von Inhalten. Die ersten beiden löscht
die Engine nach 14 Tagen. Exportierte Szenarien liegen im Dateisystem des Nutzers, dort kann sie nichts löschen.

## 8. Vorgehen

| PR | Inhalt | Bewiesen durch |
| --- | --- | --- |
| 1 | `review` mit Änderung, Core und Engine | Änderung kommt nach einem Absturz unverändert an; unerlaubtes Feld wird abgelehnt; untergeschobene Adresse bleibt fremd; Replay und Simulation liefern dasselbe |
| 2 | ungeklärte Zustellungen | Absturz während des Sendens: kein zweiter Versuch, Eintrag `unclear`, jede der drei Entscheidungen wirkt genau einmal |
| 1b | `confirm` | nur genau dieser Wert, nur in dieser Instanz |
| 3–5 | je ein PR | nach 1 und 2 |

Der Wortschatz für Python (`review`) entsteht in `gpy/adapters/workflow`, Bild und Prüfung für Python ebenfalls dort. Für
JavaScript bekommt das Bild `review` als Freigabeknoten, ohne Bearbeiten im Bild.

**Bild und Gegenproben für `review`:** Das Bild muss `if r["approved"]` so erkennen wie heute `if ok`, sonst stehen dort zwei
Kästen statt einem. Die Gegenprobe „immer freigegeben" setzt ein ganzes Ergebnis ein. Eine zweite verwirft die Änderung des
Menschen, damit ein Szenario merkt, wenn der ungeänderte Text verschickt wird.

## 9. Offene Entscheidungen

| Nr. | Frage | Vorschlag |
| --- | --- | --- |
| O2 | Was geschieht mit exportierten Szenarien beim Löschen einer Person? | die App weist beim Export darauf hin |
| O3 | Gibt es eine höchste Aufbewahrungsfrist je Mandant? | erst bei Bedarf |
