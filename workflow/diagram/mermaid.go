package diagram

import (
	"fmt"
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
		fmt.Fprintf(&sb, "    %%%% %s\n    %s%s\n", oneLine(n.ID), id, shape(n.Type, mermaidText(label)))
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
// quoted label may hold brackets and parentheses; only the quote itself needs
// an entity, and "#" would start one, so it is written as one too.
func mermaidText(s string) string {
	return strings.NewReplacer("#", "#35;", `"`, "#quot;").Replace(oneLine(s))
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
