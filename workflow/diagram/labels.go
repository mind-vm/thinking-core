package diagram

import "fmt"

// Every word a customer reads that the code does not supply lives here, in
// German, so a change of wording (or, later, of language) touches one file and
// no generator logic. Names that do come from the code (stages, agents, roles,
// when() labels) are never touched.

const (
	labelProcessing = "Verarbeitung"
	labelEnd        = "Ende"
	labelThrow      = "Abbruch"
	labelContinue   = "Neustart"
	labelWait       = "Warten"
	labelJoin       = "Zusammenführung"
	labelCatch      = "bei Fehler"
	labelForkAll    = "Parallel (alle)"
	labelForkRace   = "Parallel (der Schnellste)"
)

func signalLabel(name string) string { return "wartet auf Signal „" + name + "“" }

func approvalLabel(role string) string { return "Freigabe durch " + role }

// warnNested says why a step is drawn as processing: a call that waits or
// reaches out sits inside another expression, where the diagram cannot give it
// its own box without guessing what happens around it.
func warnNested(line int, names string) string {
	return fmt.Sprintf("Zeile %d: %s steht innerhalb eines Ausdrucks und wird als Verarbeitung gezeigt. Eigener Schritt: den Aufruf in eine eigene Anweisung schreiben.", line, names)
}

// mermaidEdgeLabel names the lines a customer could otherwise not tell apart
// in Mermaid, which has no handles: the two ways out of an approval and the
// default arm of a branch.
func mermaidEdgeLabel(sourceType, handle, label string) string {
	if label != "" {
		return label
	}
	switch {
	case sourceType == kindApproval && handle == "approved":
		return "freigegeben"
	case sourceType == kindApproval && handle == "rejected":
		return "abgelehnt"
	case handle == "else":
		return "sonst"
	}
	return ""
}

// warnShadow says why a call that looks like a pack function is drawn as
// processing: the script defines the name itself, so the call is the script's
// own helper and not the gated function.
func warnShadow(line int, name string) string {
	return fmt.Sprintf("Zeile %d: %q ist im Skript selbst definiert und verdeckt die gleichnamige Funktion; Aufrufe werden als Verarbeitung gezeigt.", line, name)
}
