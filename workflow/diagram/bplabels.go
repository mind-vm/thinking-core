package diagram

import (
	"fmt"
	"net/url"
	"strings"
)

// Every word the Blueprint shows that the code does not supply, in German,
// next to labels.go for the same reason: a change of wording touches this file
// and no logic. Names that come from the code (stages, agents, roles, keys,
// when() labels) are never touched.

const (
	bpInput         = "Eingabe"
	bpInputWhole    = "Eingabe (ganz)"
	bpNotEditable   = "Nicht änderbar: "
	bpVariable      = "Variable"
	bpValue         = "Wert"
	bpResult        = "Ergebnis"
	bpResults       = "Ergebnisse"
	bpPayload       = "Nutzlast"
	bpCondition     = "Bedingung"
	bpRole          = "Rolle"
	bpDeadline      = "Frist"
	bpDuration      = "Dauer"
	bpDefault       = "Standard"
	bpDeadlineByDef = "Frist (Standard)"
	bpApproved      = "freigegeben"
	bpReviewed      = "Antwort"
	bpNot           = "NICHT"
	bpAnd           = "UND"
	bpOr            = "ODER"
	bpDefaultNode   = "Standard (??)"
	bpDurationNode  = "Dauer"
	bpOnError       = "bei Fehler"
	bpFrame         = "Abschnitt"
)

// execLabel is the text beside an exec output pin.
func execLabel(kind, branchKind, handle, armLabel string) string {
	switch {
	case handle == "out":
		return ""
	case handle == "error":
		return bpOnError
	case handle == "approved":
		return "Freigegeben"
	case handle == "rejected":
		return "Abgelehnt"
	case handle == "else":
		switch branchKind {
		case "if":
			return "Falsch"
		case "loop":
			return "Fertig"
		}
		return "Sonst"
	case strings.HasPrefix(handle, "when:"):
		if branchKind == "if" {
			return "Wahr"
		}
		if armLabel != "" {
			return armLabel
		}
		return strings.TrimPrefix(handle, "when:")
	}
	return handle
}

var kindSubtitle = map[string]string{
	kindAgent: "Agent", kindApproval: "Freigabe", kindBranch: "Verzweigung", kindFork: "Parallel",
	kindJoin: "Zusammenführung", kindWait: "Warten", kindEffect: "Aktion", kindCode: "Verarbeitung",
	kindEnd: "Ende",
}

var branchSubtitle = map[string]string{"switch": "Auswahl", "loop": "Schleife", "try": "Fehlerbehandlung"}

// kindColor are Flowit's header colours (a Tabler name), by the convention in
// its schema: flow control orange, I/O cyan and green, data indigo and teal.
var kindColor = map[string]string{
	kindAgent: "purple", kindApproval: "orange", kindBranch: "orange", kindFork: "orange",
	kindJoin: "orange", kindWait: "yellow", kindEffect: "green", kindCode: "cyan",
	kindEnd: "red", kindStage: "secondary",
}

const (
	dataInput = "input"
	dataConst = "const"
	dataVar   = "variable"
)

var dataColor = map[string]string{
	dataInput: "blue", dataConst: "teal", dataVar: "secondary",
	exprCompare: "indigo", exprNot: "indigo", exprAnd: "indigo", exprOr: "indigo",
	exprDefault: "indigo", exprDuration: "indigo", exprExpr: "secondary",
}

// inPinLabel is the text beside a data input pin of a drawn node; pin is the
// id as the analysis names it ("a:cond", "a:data.betrag", "a:0").
func inPinLabel(kind, branchKind, pin string) string {
	key := strings.TrimPrefix(pin, "a:")
	switch key {
	case "cond":
		if branchKind == "switch" {
			return bpValue
		}
		return bpCondition
	case "role":
		return bpRole
	case "ttl", "timeout":
		return bpDeadline
	case "duration":
		return bpDuration
	case "":
		if kind == kindEnd {
			return bpResult
		}
		return bpInput
	}
	if strings.HasPrefix(key, "data.") {
		return unescapeKey(strings.TrimPrefix(key, "data."))
	}
	if strings.HasPrefix(key, "#") {
		return fmt.Sprintf("%s %d", bpValue, atoiOr(key[1:], 0)+1)
	}
	if n, ok := argIndex(key); ok && (kind == kindEffect || kind == kindCode) {
		return fmt.Sprintf("Argument %d", n+1)
	}
	return unescapeKey(key)
}

func argIndex(s string) (int, bool) {
	n := 0
	if s == "" {
		return 0, false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, false
		}
		n = n*10 + int(r-'0')
	}
	return n, true
}

func atoiOr(s string, def int) int {
	if n, ok := argIndex(s); ok {
		return n
	}
	return def
}

// unescapeKey undoes escapeKey for display.
func unescapeKey(k string) string {
	if u, err := url.PathUnescape(k); err == nil {
		return u
	}
	return k
}

// inPinType is the pin type of a data input of a drawn node.
func inPinType(branchKind, pin string) string {
	switch strings.TrimPrefix(pin, "a:") {
	case "cond":
		if branchKind == "switch" {
			return "any"
		}
		return "boolean"
	case "ttl", "timeout", "duration":
		return "duration"
	case "role":
		return "string"
	}
	return "any"
}

// where is the place a pin's source text is read from, for a tooltip.
func where(s Src, text string) string {
	return fmt.Sprintf("Zeile %d, Spalte %d: %s", s.Line, s.Col, text)
}

func warnNotInSchema(line int, text, agent string) string {
	return fmt.Sprintf("Zeile %d: %s ist nicht im Ausgabe-Schema von %s.", line, text, agent)
}

func warnNoSchema(line int, text, agent string) string {
	return fmt.Sprintf("Zeile %d: %s: Der Agent %s hat kein Ausgabe-Schema, das Feld ist ungeprüft.", line, text, agent)
}

func variableHint(lines []int) string {
	var parts []string
	for _, l := range lines {
		parts = append(parts, fmt.Sprint(l))
	}
	where := "wird in Zeile " + strings.Join(parts, " und ") + " gesetzt"
	if len(lines) > 2 {
		where = "wird in den Zeilen " + strings.Join(parts, ", ") + " gesetzt"
	}
	return where + "; Herkunft im Diagramm nicht eindeutig"
}

func constHint(value string) string { return "Konstante im Code: " + value }
