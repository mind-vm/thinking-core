package diagram

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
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

// reviewKey marks an approval whose person may change the data: its value is an
// object, while approve() gives a yes or a no.
const reviewKey = "review"

// waitData puts on an approval's node what happens when nobody answers.
func waitData(data map[string]any, remind, postpone string, then []string) {
	if remind != "" {
		data["remind"] = clip(remind)
	}
	if postpone != "" {
		data["postpone"] = clip(postpone)
	}
	if len(then) > 0 {
		data["then"] = then
	}
}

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

// The same refusals in English, for a caller of Apply that asked for an edit
// the diagram marked as a near miss. Each says what to do next.

func enSharedConstant(name string, lines []int) string {
	return fmt.Sprintf("Constant %s is read on lines %s, so changing it here would change all of them. Ask the assistant to change the workflow code instead.", name, joinLines(lines))
}

func enReassignable(name string) string {
	return fmt.Sprintf("%s is declared with let or var and can change while the workflow runs, so it is not a fixed threshold. Ask the assistant to change the workflow code instead.", name)
}

func enLiteralForm(text string) string {
	return fmt.Sprintf("The number %s is hexadecimal, an exponent, negative or a BigInt; only plain decimal numbers can be edited. Ask the assistant to change the workflow code instead.", text)
}

func enBadValue(text string) string {
	return fmt.Sprintf("The number %s is too large to edit from the diagram. Ask the assistant to change the workflow code instead.", text)
}

const (
	enOptions        = "The options of this call hold spreads, computed or repeated keys, so it is not clear which deadline applies. Ask the assistant to change the workflow code instead."
	enTemplateString = "The duration is written as a template or with escape characters; only a plain ms(\"2d\") can be edited. Ask the assistant to change the workflow code instead."
	enNotAComparison = "The condition is not a single comparison with >, >=, < or <= against one number (it uses &&, ||, ! or equality, or both sides are fixed numbers). Ask the assistant to change the workflow code instead."
	enNumberDeadline = "The deadline is a raw number of milliseconds. Ask the assistant to write it as ms(\"...\") first."
	enNoDeadline     = "This step has no deadline; adding one changes what happens when time runs out. Ask the assistant to add it."
)

var enWhere = map[string]string{
	whereLoop:     "inside a loop",
	whereSwitch:   "inside a switch",
	whereUnbraced: "inside an if without braces",
	whereCatch:    "inside a catch or finally block",
	whereLabelled: "behind a label",
	whereThunk:    "inside a parallel branch (all/race)",
	whereOther:    "at a place the diagram cannot locate safely",
}

func enPlacement(where string) string {
	w := enWhere[where]
	if w == "" {
		w = "at a place the diagram cannot locate safely"
	}
	return fmt.Sprintf("An approval cannot be inserted next to this step: it sits %s. Pick a step in the main flow, or ask the assistant to change the workflow code.", w)
}

// ---- what an edit says about itself ----

const labelThreshold = "Schwelle"

// labelRejected is the question the new approval's if asks; it is a when()
// label, so it is what the customer reads on the rejecting way out.
func labelRejected(role string) string { return "nicht freigegeben durch " + role }

// approvalStepLabel is the step line of an inserted approval: who now
// approves, and next to what.
func approvalStepLabel(position, role, anchor string) string {
	rel := "nach"
	if position == positionBefore {
		rel = "vor"
	}
	return fmt.Sprintf("Freigabe durch %s %s %s", role, rel, anchor)
}

// anchorName is what a customer calls the step an approval was put next to.
func anchorName(n *Node) string {
	for _, k := range []string{"role", "agent", "function"} {
		if s, _ := n.Data[k].(string); s != "" {
			return s
		}
	}
	s, _ := n.Data["label"].(string)
	return s
}

// formatGerman writes a number the way a German reader groups it.
func formatGerman(v float64) string {
	return style{group: " ", dec: ","}.write(v)
}

// deadlineLabel names the time limit an edit changed. A limit written as
// `input.mahnfrist ?? ms("30d")` is the default of a value the caller may
// pass, and says so: changing it does not change a deadline a caller sets.
func deadlineLabel(n *Node, dl *deadlineSite) string {
	if dl.def != "" {
		name := dl.def
		if i := strings.LastIndexByte(name, '.'); i >= 0 {
			name = name[i+1:]
		}
		if name == "" || !simpleName.MatchString(name) {
			return "Frist (Standard)"
		}
		r, size := utf8.DecodeRuneInString(name)
		return string(unicode.ToUpper(r)) + name[size:] + " (Standard)"
	}
	switch dl.field {
	case "ttl":
		role, _ := n.Data["role"].(string)
		return "Frist der Freigabe durch " + role
	case "duration":
		return "Wartezeit"
	}
	if n.Type == kindFork {
		return "Frist der parallelen Schritte"
	}
	sig, _ := n.Data["signal"].(string)
	return "Frist für das Signal „" + sig + "“"
}

var simpleName = regexp.MustCompile(`^[\p{L}_$][\p{L}\p{N}_$]*$`)

func enAfterFolded(question string) string {
	return fmt.Sprintf("A new approval cannot go after this one: the question %q that follows it is not a plain refusal that ends the workflow, so an approval after it would run behind the steps it is meant to guard. Use position \"before\", or ask the assistant to change the workflow code.", question)
}
