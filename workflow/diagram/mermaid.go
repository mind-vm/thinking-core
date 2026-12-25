package diagram

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
)

// Mermaid renders the graph as a top-down flowchart, for a README or a ticket
// where Flowit is not at hand. Node IDs become n1, n2, ... because Mermaid
// reads "/" and ":" in an ID as syntax; the real ID is kept as a comment so
// a reader can find the node in the JSON. The output depends only on the
// graph, so it is stable enough to commit.
func (g *Graph) Mermaid() string {
	var sb strings.Builder
	sb.WriteString("flowchart TD\n")
	short := map[string]string{}
	types := map[string]string{}
	for i, n := range g.Nodes {
		id := fmt.Sprintf("n%d", i+1)
		short[n.ID] = id
		types[n.ID] = n.Type
		label, _ := n.Data["label"].(string)
		text := mermaidText(label)
		if v := mermaidValue(n, g.sites[n.ID] != nil && g.sites[n.ID].numberLeft); v != "" {
			text += "<br/>" + v
		}
		if then, _ := n.Data["then"].([]string); len(then) > 0 {
			text += "<br/>danach " + mermaidText(strings.Join(then, ", "))
		}
		fmt.Fprintf(&sb, "    %%%% %s\n    %s%s\n", oneLine(n.ID), id, shape(n.Type, text))
	}
	for _, e := range g.Edges {
		l := mermaidEdgeLabel(types[e.Source], e.SourceHandle, e.Label)
		if l != "" {
			fmt.Fprintf(&sb, "    %s -->|\"%s\"| %s\n", short[e.Source], mermaidText(l), short[e.Target])
		} else {
			fmt.Fprintf(&sb, "    %s --> %s\n", short[e.Source], short[e.Target])
		}
	}
	return sb.String()
}

// mermaidValue is the second line of a node: the value its data.edits offers
// to change. The label is a stable id the edit proof compares, so it cannot
// carry the number; without this line a customer who edits the diagram sees
// the same picture before and after. It reads the same field the edit reads
// back, and says nothing for a blocked edit, whose value the customer cannot
// change from the picture and may not be the one that runs.
func mermaidValue(n *Node, numberLeft bool) string {
	m, _ := n.Data[editsKey].(map[string]any)
	if t, ok := m[editSetThreshold].(map[string]any); ok && t["blocked"] == nil {
		v, ok := t["value"].(float64)
		op, _ := t["op"].(string)
		if ok {
			if numberLeft {
				op = flipOperator(op)
			}
			return mermaidText(op) + " " + groupDigits(strconv.FormatFloat(v, 'f', -1, 64))
		}
	}
	if d, ok := m[editSetDeadline].(map[string]any); ok && d["blocked"] == nil {
		if v, ok := d["value"].(string); ok && v != "" {
			out := "Frist " + mermaidText(v)
			if def, _ := d["default_for"].(string); def != "" {
				out += " (Standard)"
			}
			return out
		}
	}
	return ""
}

// flipOperator turns the comparison around for a number written on the left:
// `10000 < x` means x is above 10 000. Display only; data.edits keeps the
// operator as written.
func flipOperator(op string) string {
	switch op {
	case "<":
		return ">"
	case ">":
		return "<"
	case "<=":
		return ">="
	case ">=":
		return "<="
	}
	return op
}

// groupDigits writes 10000 as "10 000" with a no-break space, so a renderer
// cannot wrap inside the number; the fraction, if any, is left alone.
func groupDigits(s string) string {
	sign := ""
	if strings.HasPrefix(s, "-") {
		sign, s = "-", s[1:]
	}
	whole, frac, _ := strings.Cut(s, ".")
	var sb strings.Builder
	for i, r := range whole {
		if i > 0 && (len(whole)-i)%3 == 0 {
			sb.WriteRune('\u00a0')
		}
		sb.WriteRune(r)
	}
	if frac != "" {
		return sign + sb.String() + "." + frac
	}
	return sign + sb.String()
}

// oneLine replaces every character that ends a line in Mermaid (or in a
// JavaScript string a script author can write) with a space. A label comes
// from the script, and a newline in it would otherwise start a new Mermaid
// statement of the author's choosing, in the comment line as much as in a
// label.
func oneLine(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' || r == '\u0085' {
			return ' '
		}
		return r
	}, s)
}

// mermaidText makes any script text safe inside a quoted Mermaid label. A
// quoted label may hold brackets and parentheses; the quote needs an entity,
// "#" would start one, and "<" and ">" would otherwise let a label or a role
// name put markup into the rendered node.
func mermaidText(s string) string {
	return strings.NewReplacer("#", "#35;", `"`, "#quot;", "<", "#lt;", ">", "#gt;").Replace(oneLine(s))
}

func shape(kind, text string) string {
	q := `"` + text + `"`
	switch kind {
	case kindStage:
		return "[[" + q + "]]"
	case kindApproval:
		return "{{" + q + "}}"
	case kindBranch:
		return "{" + q + "}"
	case kindFork, kindJoin, kindEnd:
		return "((" + q + "))"
	case kindWait:
		return "([" + q + "])"
	case kindEffect:
		return ">" + q + "]"
	}
	return "[" + q + "]"
}
