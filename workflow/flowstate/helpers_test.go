package flowstate

import (
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/workflow/diagram"
)

var update = flag.Bool("update", false, "rewrite the golden files")

var testOpts = diagram.Options{
	Agents:  map[string]diagram.AgentInfo{"klassifizieren": {}, "anschreiben": {}},
	Effects: map[string]bool{"notify": true},
}

func readExample(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../examples/rechnungsfreigabe/workflow.js")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func generate(t *testing.T, code string) *diagram.Graph {
	t.Helper()
	g, err := diagram.Generate(code, testOpts)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	return g
}

// run builds the events of one run over code: callAt finds the "(" of a call by
// the text around it, so a test names a step the way the author wrote it.
type run struct {
	t      *testing.T
	code   string
	id     string
	seq    int64
	next   int
	events []Event
}

func newRun(t *testing.T, code, id string) *run {
	return &run{t: t, code: code, id: id, seq: 1}
}

// site is the position of the "(" of the call that needle contains, in author
// coordinates: the line and the column in bytes, as the runtime counts them.
func site(t *testing.T, code, needle string) [2]int {
	t.Helper()
	i := strings.Index(code, needle)
	if i < 0 {
		t.Fatalf("no %q in the code", needle)
	}
	i += strings.Index(needle, "(")
	line, col := 1, 1
	for j := 0; j < i; j++ {
		if code[j] == '\n' {
			line, col = line+1, 1
		} else {
			col++
		}
	}
	return [2]int{line, col}
}

func (r *run) step() {
	r.events = append(r.events, Event{Type: "user_message", RunID: r.id, Time: time.Unix(int64(len(r.events)), 0)})
}

func (r *run) call(needle, name, verdict string) *run {
	return r.callErr(needle, name, verdict, "")
}

func (r *run) callErr(needle, name, verdict, errText string) *run {
	if len(r.events) == 0 {
		r.step()
	}
	r.events = append(r.events, Event{Type: "call", RunID: r.id, Seq: r.seq, Index: r.next, Keyed: true,
		Name: name, Verdict: verdict, Error: errText, Sites: [][2]int{site(r.t, r.code, needle)}})
	r.next++
	return r
}

// lastKey is the key of the call just added.
func (r *run) add(ev Event) *run {
	last := r.events[len(r.events)-1]
	if ev.Keyed {
		ev.Seq, ev.Index = last.Seq, last.Index
	}
	r.events = append(r.events, ev)
	return r
}

func (r *run) agent(needle string) *run {
	return r.call(needle, "wf.spawn", "allow").call(needle, "wf.wait", "allow")
}

func (r *run) stage(needle string) *run { return r.call(needle, "wf.stage", "allow") }

func golden(t *testing.T, name string, st State) {
	t.Helper()
	got, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	p := filepath.Join("testdata", name+".golden.json")
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("%v (run with -update)", err)
	}
	if string(want) != string(got) {
		t.Fatalf("state differs from %s:\n%s\nwant:\n%s", p, got, want)
	}
}

func status(t *testing.T, st State, id, want string) NodeStatus {
	t.Helper()
	n, ok := st.Nodes[id]
	if !ok {
		t.Fatalf("node %q not in the state", id)
	}
	if n.Status != want {
		t.Errorf("node %s = %q (%s), want %s", id, n.Status, n.Message, want)
	}
	return n
}

func edge(t *testing.T, st State, id, want string) {
	t.Helper()
	if got := st.Edges[id]; got != want {
		t.Errorf("edge %s = %q, want %q", id, got, want)
	}
}
