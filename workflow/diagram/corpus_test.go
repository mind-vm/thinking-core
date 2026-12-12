package diagram

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"strings"
	"testing"
)

// corpus gathers every script the code check is tested to accept: the "ok"
// column of its rule table and its lead example (read out of its test file,
// so a rule added there is covered here without a copy), plus the shipped
// example.
func corpus(t testing.TB) map[string]string {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "../scriptcheck/workflow_test.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{"examples/rechnungsfreigabe": lead(t)}
	unq := func(e ast.Expr) (string, bool) {
		bl, ok := e.(*ast.BasicLit)
		if !ok || bl.Kind != token.STRING {
			return "", false
		}
		s, err := strconv.Unquote(bl.Value)
		return s, err == nil
	}
	ast.Inspect(f, func(n ast.Node) bool {
		vs, ok := n.(*ast.ValueSpec)
		if !ok || len(vs.Names) != 1 || len(vs.Values) != 1 {
			return true
		}
		switch vs.Names[0].Name {
		case "rechnungsfreigabe":
			if s, ok := unq(vs.Values[0]); ok {
				out["scriptcheck/rechnungsfreigabe"] = s
			}
		case "wfRules":
			for _, el := range vs.Values[0].(*ast.CompositeLit).Elts {
				row := el.(*ast.CompositeLit).Elts
				rule, _ := unq(row[0])
				if s, ok := unq(row[1]); ok {
					out["rule/"+rule] = s
				}
			}
		}
		return true
	})
	if len(out) < 40 {
		t.Fatalf("corpus has only %d scripts; the extraction from scriptcheck's tests broke", len(out))
	}
	return out
}

var sourceHandles = map[string]func(h string) bool{
	kindStage:    func(h string) bool { return h == "out" },
	kindAgent:    func(h string) bool { return h == "out" || h == "error" },
	kindCode:     func(h string) bool { return h == "out" || h == "error" },
	kindEffect:   func(h string) bool { return h == "out" || h == "error" },
	kindWait:     func(h string) bool { return h == "out" || h == "error" },
	kindFork:     func(h string) bool { return h == "out" },
	kindJoin:     func(h string) bool { return h == "out" || h == "error" },
	kindApproval: func(h string) bool { return h == "approved" || h == "rejected" || h == "error" },
	kindBranch:   func(h string) bool { return h == "else" || strings.HasPrefix(h, "when:") },
	kindEnd:      func(string) bool { return false },
}

// Every script the check accepts must yield a diagram that Flowit accepts
// and whose parts agree with each other.
func TestCorpusProperties(t *testing.T) {
	for name, code := range corpus(t) {
		t.Run(name, func(t *testing.T) {
			g, err := Generate(code, opts)
			if err != nil {
				t.Fatalf("a script the check accepts is refused: %v\n%s", err, code)
			}
			if err := validate(t, diagramJSON(t, g)); err != nil {
				t.Fatalf("not valid FlowJSON: %v", err)
			}
			byID := map[string]*Node{}
			for _, n := range g.Nodes {
				if byID[n.ID] != nil {
					t.Fatalf("duplicate node ID %s", n.ID)
				}
				byID[n.ID] = n
				if _, ok := sourceHandles[n.Type]; !ok {
					t.Errorf("unknown kind %s", n.Type)
				}
				src, ok := n.Data["src"].(Src)
				if !ok || src.Line < 1 || src.Col < 1 || src.EndLine < src.Line {
					t.Errorf("%s: bad src %+v", n.ID, n.Data["src"])
				}
			}
			seen := map[string]bool{}
			for _, e := range g.Edges {
				if seen[e.ID] {
					t.Errorf("duplicate edge %s", e.ID)
				}
				seen[e.ID] = true
				s, tg := byID[e.Source], byID[e.Target]
				if s == nil || tg == nil {
					t.Fatalf("edge %s leaves the graph", e.ID)
				}
				if !sourceHandles[s.Type](e.SourceHandle) || e.TargetHandle != "in" {
					t.Errorf("edge %s uses a handle %s does not have", e.ID, s.Type)
				}
				if e.Label != "" && !strings.HasPrefix(e.SourceHandle, "when:") && e.SourceHandle != "error" && s.Type != kindApproval {
					t.Errorf("edge %s has a label but no condition", e.ID)
				}
			}
			for id, arms := range g.Branches {
				if byID[id] == nil || len(arms) == 0 {
					t.Errorf("Branches[%s] is stale", id)
				}
			}
			if g.Mermaid() == "" || !strings.HasPrefix(g.Mermaid(), "flowchart TD\n") {
				t.Error("mermaid")
			}
			// Determinism: the same code, the same bytes.
			g2, _ := Generate(code, opts)
			if string(diagramJSON(t, g)) != string(diagramJSON(t, g2)) || g.Mermaid() != g2.Mermaid() {
				t.Error("two runs differ")
			}
		})
	}
}
