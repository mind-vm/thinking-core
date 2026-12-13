// Rechnungsfreigabe: ein Auftrag wird klassifiziert, ab 10 000 EUR gibt die
// Buchhaltung frei, die Rechnung wird gebucht und per Mail verschickt, und
// bleibt sie unbezahlt, geht nach der Mahnfrist eine Erinnerung hinaus. Die
// Zahlung meldet die Bank (oder die Buchhaltung) als Signal "zahlungseingang"
// an die Rechnungsnummer; der Workflow fragt nicht nach.
//
// Eingabe: { auftrag: string, mahnfrist?: Millisekunden }

const LIMIT = 10000;

// Urteil: nur hier entscheidet ein Agent. Sein Ergebnis hat ein Schema, das
// Skript bekommt also immer { kunde, betrag, email } und nie freien Text.
const k = agent("klassifizieren", { auftrag: input.auftrag });
stage("prüfung");

// Die Schwelle ist Code, kein Urteil: genau 10 000 EUR braucht keine Freigabe.
if (when("über Limit", k.betrag > LIMIT)) {
  const ok = approve("finance", { kunde: k.kunde, betrag: k.betrag }, { ttl: ms("2d") });
  // Eine Ablehnung und eine abgelaufene Frist sehen für das Skript gleich
  // aus: nichts wird gebucht, nichts verschickt.
  if (when("nicht freigegeben", !ok)) return { status: "abgelehnt" };
}

stage("rechnung");
const rechnung = createInvoice(k);

// Ab hier ist die Rechnungsnummer die Adresse dieser Instanz: Wer eine Zahlung
// meldet, kennt die Nummer und nicht die Instanz. Gleich nach dem Buchen und
// nicht erst vor dem Warten, damit auch eine Zahlung ankommt, die vor dem
// Versand eingeht (sie wird gemerkt und beim Warten abgeholt).
correlate(rechnung.id);

// Das Anschreiben darf den Versand nicht aufhalten: Der Agent hat zehn
// Minuten. Scheitert er oder läuft die Zeit ab, geht ein Standardtext hinaus.
let text = "Guten Tag, anbei die Rechnung " + rechnung.id + ".";
try {
  const ergebnis = all([() => agent("anschreiben", { kunde: k.kunde, rechnung: rechnung.id })], { timeout: ms("10m") });
  text = ergebnis[0].text;
} catch (e) {
  // Der Standardtext bleibt stehen.
}

stage("versand");
notify(k.email, "Rechnung " + rechnung.id, text);

// Die Mahnfrist ist die Frist des Wartens, kein Schlaf mit anschließender
// Abfrage: Kommt die Zahlung, geht es sofort weiter; kommt sie nicht, liefert
// signal() nach Ablauf null, und die Erinnerung geht hinaus.
stage("zahlung");
const zahlung = signal("zahlungseingang", { timeout: input.mahnfrist ?? ms("30d") });
if (when("bezahlt", zahlung)) {
  return { status: "bezahlt", rechnung: rechnung.id };
}

notify(k.email, "Zahlungserinnerung " + rechnung.id, "Die Rechnung " + rechnung.id + " ist noch offen.");
return { status: "erinnert", rechnung: rechnung.id };
