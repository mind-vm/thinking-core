package diagram

import (
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/workflow/scriptcheck"
)

var propLimits = EditLimits{Roles: []string{"finance", "controlling"}, MaxTTL: 365 * 24 * time.Hour, MaxWait: 365 * 24 * time.Hour}

// offeredEdits is one plausible edit for every op a node offers without a
// refusal. The values are made up: what is held is that an offer is a promise.
func offeredEdits(g *Graph) []Edit {
	var out []Edit
	for _, n := range g.Nodes {
		offers, _ := n.Data[editsKey].(map[string]any)
		ops := make([]string, 0, len(offers))
		for op := range offers {
			ops = append(ops, op)
		}
		sort.Strings(ops)
		for _, op := range ops {
			o, _ := offers[op].(map[string]any)
			if o["blocked"] != nil {
				continue
			}
			switch op {
			case editSetThreshold:
				v, _ := o["value"].(float64)
				nv := v + 1
				if nv > maxThreshold {
					nv = v - 1
				}
				raw, _ := json.Marshal(nv)
				e := Edit{Op: op, Node: n.ID, Value: raw}
				if o["label_required"] == true {
					e.Label = "angepasste Grenze"
				}
				out = append(out, e)
			case editSetDeadline:
				v, _ := o["value"].(string)
				nv := "7h"
				if v == nv {
					nv = "8h"
				}
				raw, _ := json.Marshal(nv)
				out = append(out, Edit{Op: op, Node: n.ID, Value: raw})
			case editAddApproval:
				positions, _ := o["positions"].([]string)
				for _, pos := range positions {
					out = append(out, Edit{Op: op, Node: n.ID, Position: pos, Role: "controlling", TTL: "2d",
						OnReject: json.RawMessage(`{"status":"abgelehnt"}`)})
				}
			}
		}
	}
	return out
}

// checkApplied holds one successful Apply to an independent reading of the
// result: the new code is a workflow the check accepts, the diagram it draws
// has the nodes the edit declares and reads the edited value back.
func checkApplied(t testing.TB, code string, base *Graph, e Edit, a Applied) {
	t.Helper()
	g, err := Generate(a.Code, opts)
	if err != nil {
		t.Fatalf("%s %s: the result is refused: %v", e.Op, e.Node, err)
	}
	want := len(base.Nodes)
	if e.Op == OpAddApproval {
		want += 2
	}
	if len(g.Nodes) != want {
		t.Fatalf("%s %s: %d nodes, want %d", e.Op, e.Node, len(g.Nodes), want)
	}
	if a.Code == code {
		t.Fatalf("%s %s: nothing changed", e.Op, e.Node)
	}
	if len(a.Steps) != 1 || a.Steps[0].Node != e.Node || a.Steps[0].Op != e.Op {
		t.Fatalf("steps: %+v", a.Steps)
	}
	renamed := func(id string) string {
		if n := a.Renamed[id]; n != "" {
			return n
		}
		return id
	}
	if e.Op != OpAddApproval {
		var n *Node
		for _, x := range g.Nodes {
			if x.ID == renamed(e.Node) {
				n = x
			}
		}
		if n == nil {
			t.Fatalf("%s: the edited node is not in the new diagram", e.Node)
		}
		o := offerOf(n, e.Op)
		var wantV any
		if e.Op == OpSetThreshold {
			var f float64
			_ = json.Unmarshal(e.Value, &f)
			wantV = f
		} else {
			var s string
			_ = json.Unmarshal(e.Value, &s)
			wantV = s
		}
		if o["value"] != wantV {
			t.Fatalf("%s %s: reads back %v, want %v", e.Op, e.Node, o["value"], wantV)
		}
	}
}

// Whatever a node offers without a refusal, Apply carries out: the diagram
// never shows a pencil that then fails.
func TestOfferedIsApplicable(t *testing.T) {
	byOp := map[string]int{}
	scripts := corpus(t)
	for name, code := range extraScripts(t) {
		scripts[name] = code
	}
	for name, code := range scripts {
		g, err := Generate(code, opts)
		if err != nil {
			continue
		}
		for _, e := range offeredEdits(g) {
			byOp[e.Op]++
			a, err := Apply(code, opts, []Edit{e}, propLimits)
			if err != nil {
				t.Errorf("%s: %s %s %s offered, then refused: %v\n%s", name, e.Op, e.Node, e.Position, err, code)
				continue
			}
			checkApplied(t, code, g, e, a)
		}
	}
	for _, op := range []string{OpSetThreshold, OpSetDeadline, OpAddApproval} {
		if byOp[op] < 8 {
			t.Fatalf("only %d offered %s in the corpus; the property is not being tested (%v)", byOp[op], op, byOp)
		}
	}
}

func FuzzApply(f *testing.F) {
	for _, code := range nonASCIISeeds {
		f.Add(code)
	}
	for _, code := range seedScripts(f) {
		f.Add(code)
	}
	for _, code := range signalScripts {
		f.Add(code)
	}
	agents := map[string]bool{"klassifizieren": true, "anschreiben": true}
	f.Fuzz(func(t *testing.T, code string) {
		if scriptcheck.CheckWorkflow(code, agents) != nil {
			return
		}
		g, err := Generate(code, opts)
		if err != nil {
			return
		}
		for _, e := range offeredEdits(g) {
			a, err := Apply(code, opts, []Edit{e}, propLimits)
			if err != nil {
				var ee *EditError
				if errors.As(err, &ee) || errors.Is(err, ErrInternal) {
					t.Fatalf("%s %s offered, then refused: %v", e.Op, e.Node, err)
				}
				t.Fatalf("unexpected error %v", err)
			}
			checkApplied(t, code, g, e, a)
		}
	})
}

// extraScripts are shapes the corpus holds too few of: the places an approval
// goes, written on one line, with no semicolons, in a try with a finally, in
// files with other line endings and indentation.
func extraScripts(t testing.TB) map[string]string {
	l := lead(t)
	return map[string]string{
		"lead crlf":       strings.ReplaceAll(l, "\n", "\r\n"),
		"lead tabs":       strings.ReplaceAll(l, "\n  ", "\n\t"),
		"lead cr":         strings.ReplaceAll(l, "\n", "\r"),
		"threshold forms": kAgent + "const L = 7.5;\nif (when(\"a\", k.x > L)) return 1;\nif (when(\"b\", 100 >= k.y)) return 2;\nif (when(\"c\", k.z < 3)) return 3;\n",
		"one line":        "stage(\"a\"); const k = agent(\"klassifizieren\", {}); if (when(\"x\", k.n > 5)) { notify(1) } notify(2)",
		"no semicolons":   "stage(\"a\")\nconst k = agent(\"klassifizieren\", {})\nnotify(k)\nconst o = { a: 1 }\nsleep(ms(\"5m\"))\nnotify(2)\n",
		"try finally":     "stage(\"a\");\ntry {\n  const k = agent(\"klassifizieren\", {});\n  notify(k);\n} finally {\n  notify(2);\n}\n",
		"try catch":       "stage(\"a\");\ntry {\n  const k = agent(\"klassifizieren\", {});\n  notify(k);\n} catch (e) {\n  notify(2);\n}\n",
		"else branch":     kAgent + "if (when(\"a\", k.x > 5)) {\n  notify(1);\n} else {\n  const ok = approve(\"finance\", { n: k.x }, { ttl: ms(\"1d\") });\n  if (when(\"nein\", !ok)) return null;\n}\n",
		"approve tail":    kAgent + "const ok = approve(\"finance\", k, { ttl: ms(\"1d\") });\nif (when(\"ja\", ok)) { notify(1); } else { return { n: 1 }; }\nnotify(2);\n",
		"last no eol":     kAgent + "notify(k)",
		"digits in label": "if (when(\"000000000A0\", A0000000() > 10)) {}\n",
	}
}
