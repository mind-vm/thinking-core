package diagram

import (
	"fmt"
	"strings"
)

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

// What a customer reads when the diagram does not offer an edit that looks
// like it should be there. Each says what to do next: a refusal costs one
// turn, a wrong guess costs a wrong controlled value.

func reasonSharedConstant(name string, lines []int) string {
	return fmt.Sprintf("Die Konstante %s steht in den Zeilen %s. Eine Änderung im Diagramm würde alle diese Stellen ändern; den Assistenten bitten.", name, joinLines(lines))
}

func reasonReassignable(name string) string {
	return fmt.Sprintf("%s ist mit let oder var deklariert und kann sich im Lauf ändern; im Diagramm nicht änderbar. Den Assistenten bitten.", name)
}

func reasonLiteralForm(text string) string {
	return fmt.Sprintf("Die Zahl %s ist hexadezimal, ein Exponent, negativ oder ein BigInt; das Diagramm ändert nur gewöhnliche Dezimalzahlen. Den Assistenten bitten.", text)
}

func reasonBadValue(text string) string {
	return fmt.Sprintf("Die Zahl %s ist zu groß für eine Änderung im Diagramm. Den Assistenten bitten.", text)
}

const (
	reasonOptions        = "Die Optionen dieses Aufrufs enthalten ...-Ausdrücke, berechnete oder doppelt geschriebene Schlüssel, sodass nicht klar ist, welche Frist gilt; im Diagramm nicht änderbar. Den Assistenten bitten."
	reasonTemplateString = "Die Dauer ist als Vorlagentext oder mit Escape-Zeichen geschrieben; das Diagramm ändert nur eine gewöhnlich geschriebene Dauer wie ms(\"2d\"). Den Assistenten bitten."
	reasonNotAComparison = "Die Bedingung ist kein einzelner Vergleich mit >, >=, < oder <= (sondern &&, ||, ! oder Gleichheit, oder beide Seiten sind feste Zahlen); im Diagramm nicht änderbar. Den Assistenten bitten."
	reasonNumberDeadline = "Die Frist ist eine rohe Zahl in Millisekunden; im Diagramm nicht änderbar. Den Assistenten bitten, sie als ms(\"…\") zu schreiben."
	reasonNoDeadline     = "Es gibt hier keine Frist. Eine hinzuzufügen ändert, was bei Ablauf geschieht; den Assistenten bitten."
)

func reasonPlacement(where string) string {
	return fmt.Sprintf("Hier lässt sich keine Freigabe einfügen: der Schritt steht %s. Den Assistenten bitten.", where)
}

// Where a step sits when an approval cannot be inserted next to it.
const (
	whereLoop     = "in einer Schleife"
	whereSwitch   = "in einem switch"
	whereUnbraced = "in einem if ohne geschweifte Klammern"
	whereCatch    = "in einem catch- oder finally-Block"
	whereLabelled = "hinter einer Marke"
	whereThunk    = "in einem parallelen Zweig (all/race)"
	whereOther    = "an einer Stelle, die das Diagramm nicht sicher findet"
)

func joinLines(lines []int) string {
	var sb strings.Builder
	for i, l := range lines {
		if i > 0 {
			sb.WriteString(", ")
		}
		fmt.Fprint(&sb, l)
	}
	return sb.String()
}
