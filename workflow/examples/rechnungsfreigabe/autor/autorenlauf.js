// Autorenlauf: der Assistent ändert einen Workflow, und eine Person entscheidet.
// Der Ablauf selbst ist fest; Urteile fällen nur die zwei Agents (Kriterien und
// Entwurf, Szenarien) und die Engine (der Befund). Veröffentlichen kann dieser
// Workflow nicht: Bestätigung und Veröffentlichung sind Schritte einer Person
// mit der Rolle publisher, außerhalb des Ablaufs.
//
// Eingabe: { definition: string, intent: string, criteria: string[] }

// Wie oft der Entwurf nachgebessert werden darf, bevor die Person den
// Befund selbst lesen muss. Die Grenze ist Code, kein Urteil des Agents.
const RUNDEN = 2;

stage("kriterien");
// Der Agent eröffnet den Fall: Absicht und Kriterien, noch kein Code. Die
// folgenden Agents finden den Fall über diesen Workflow, ohne seine Nummer.
const eroeffnet = agent("autor", { aufgabe: "kriterien", definition: input.definition, intent: input.intent, criteria: input.criteria });

// Die Person liest die Kriterien in der Vorlage und bestätigt ihren Hash; das
// Signal kommt von der Engine, nicht vom Agent. Bleibt es aus, hat niemand
// zugestimmt, und es gibt keinen Entwurf.
stage("bestätigung");
const bestaetigt = signal("authoring.criteria", { timeout: ms("7d") });
if (when("nicht bestätigt", !bestaetigt)) return { status: "abgebrochen", fall: eroeffnet.fall };

// Ein anderer Agent schreibt die Szenarien, ohne den Code zu sehen: Wer den
// Code schreibt, darf ihn nicht an seinen eigenen Szenarien messen.
stage("szenarien");
agent("szenarien", { aufgabe: "erste" });

stage("entwurf");
let runde = 0;
let befund = null;
while (when("noch nicht bereit", runde < RUNDEN && !(befund && befund.status === "ready"))) {
  agent("autor", { aufgabe: "vorschlag", runde: runde });
  // Die Engine prüft den Vorschlag selbst; hier kommt nur ihr Urteil an. Ohne
  // Antwort in einer Stunde endet das Warten mit null, und die Person liest,
  // was da ist.
  befund = signal("authoring.checked", { timeout: ms("1h") });
  if (when("keine Antwort", !befund)) break;
  if (when("blockiert, Runde übrig", befund.status === "blocked" && runde + 1 < RUNDEN)) {
    agent("szenarien", { aufgabe: "befund beheben", befunde: befund.blockers });
  }
  runde = runde + 1;
}

// Ab hier liest die Person: die Vorlage zum Vorschlag, mit Diff, Szenarien als
// Geschichten und dem Befund der Engine.
stage("vorlage");
if (when("ohne Befund", !befund)) return { status: "ohne Befund", fall: eroeffnet.fall, runden: runde };
return { status: befund.status, fall: eroeffnet.fall, vorschlag: befund.proposal, runden: runde };
