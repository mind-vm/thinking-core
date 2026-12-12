package diagram

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// opts is the world the examples run in: the two agents of the lead example,
// one effect and a few pack functions.
var opts = Options{
	Agents: map[string]AgentInfo{
		"klassifizieren": {Description: "Liest einen Auftragstext und liefert Kunde, Rechnungsbetrag und Mailadresse."},
		"anschreiben":    {Description: "Schreibt das Anschreiben zur Rechnung."},
	},
	Effects: map[string]bool{"notify": true},
	Packs:   map[string]bool{"createInvoice": true, "zahlungsstatus": true, "check": true, "f": true, "g": true},
}

func gen(t *testing.T, code string) *Graph {
	t.Helper()
	g, err := Generate(code, opts)
	if err != nil {
		t.Fatalf("Generate: %v\n%s", err, code)
	}
	if bad := invariants(g); len(bad) > 0 {
		t.Fatalf("graph invariants broken: %v\n%s", bad, code)
	}
	return g
}

func nodeIDs(g *Graph) []string {
	var ids []string
	for _, n := range g.Nodes {
		ids = append(ids, n.ID)
	}
	return ids
}

func edgeIDs(g *Graph) []string {
	var ids []string
	for _, e := range g.Edges {
		ids = append(ids, e.ID)
	}
	return ids
}

func wantNodes(t *testing.T, g *Graph, want ...string) {
	t.Helper()
	if got := strings.Join(nodeIDs(g), "\n"); got != strings.Join(want, "\n") {
		t.Fatalf("nodes:\n%s\nwant:\n%s", got, strings.Join(want, "\n"))
	}
}

func wantEdges(t *testing.T, g *Graph, want ...string) {
	t.Helper()
	have := map[string]bool{}
	for _, e := range edgeIDs(g) {
		have[e] = true
	}
	for _, w := range want {
		if !have[w] {
			t.Errorf("missing edge %s\nhave:\n%s", w, strings.Join(edgeIDs(g), "\n"))
		}
	}
}

func node(t *testing.T, g *Graph, id string) *Node {
	t.Helper()
	for _, n := range g.Nodes {
		if n.ID == id {
			return n
		}
	}
	t.Fatalf("no node %s in %v", id, nodeIDs(g))
	return nil
}

func edge(t *testing.T, g *Graph, id string) *Edge {
	t.Helper()
	for _, e := range g.Edges {
		if e.ID == id {
			return e
		}
	}
	t.Fatalf("no edge %s in %v", id, edgeIDs(g))
	return nil
}

func codeHash(code string) string {
	h := sha256.Sum256([]byte(code))
	return hex.EncodeToString(h[:])
}

func readFile(t testing.TB, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func lead(t testing.TB) string {
	return string(readFile(t, filepath.Join("..", "examples", "rechnungsfreigabe", "workflow.js")))
}

var schema *jsonschema.Schema

// flowitSchema compiles the copy of Flowit's schema once.
func flowitSchema(t testing.TB) *jsonschema.Schema {
	t.Helper()
	if schema != nil {
		return schema
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(readFile(t, "testdata/flowit.schema.json")))
	if err != nil {
		t.Fatal(err)
	}
	c := jsonschema.NewCompiler()
	if err := c.AddResource("flowit.schema.json", doc); err != nil {
		t.Fatal(err)
	}
	s, err := c.Compile("flowit.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	schema = s
	return s
}

// validate checks a document, as JSON bytes, against Flowit's schema.
func validate(t testing.TB, raw []byte) error {
	t.Helper()
	v, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	return flowitSchema(t).Validate(v)
}

func diagramJSON(t *testing.T, g *Graph) []byte {
	t.Helper()
	b, err := json.Marshal(g.Envelope(Meta{Workflow: "w", Version: 1, CodeHash: "h"}).Diagram)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// posOf is the position of the "(" of the call that starts at needle, in the
// way the runtime reports it (1-based line, column in bytes).
func posOf(t *testing.T, code, needle string) Pos {
	t.Helper()
	i := strings.Index(code, needle)
	if i < 0 {
		t.Fatalf("%q not in code", needle)
	}
	i += strings.Index(needle, "(")
	line := strings.Count(code[:i], "\n") + 1
	col := i - (strings.LastIndex(code[:i], "\n") + 1) + 1
	return Pos{line, col}
}
