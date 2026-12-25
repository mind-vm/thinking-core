package diagram

import (
	"encoding/json"
	"slices"
	"testing"
)

// at gives every part of the script under test a line of its own.
func at(line int) Span { return Span{Pos{line, 1}, Pos{line, 20}} }

func does(line int, kind, name string) Stmt {
	c := Call{Kind: kind, Name: name, Written: name, At: Pos{line, 5}, Span: at(line)}
	return Stmt{Span: at(line), Top: &c, Calls: []Call{c}}
}

func asks(line int, label string) Test {
	return Test{Span: at(line), Label: label, When: &Pos{line, 4}}
}

func draw(t *testing.T, s Script) *Graph {
	t.Helper()
	g, err := Draw(s, Options{Agents: map[string]AgentInfo{"a": {Description: "asks"}}})
	if err != nil {
		t.Fatal(err)
	}
	if bad := invariants(g); len(bad) > 0 {
		t.Error(bad)
	}
	return g
}

func wantLines(t *testing.T, g *Graph, want ...string) {
	t.Helper()
	var got []string
	for _, e := range g.Edges {
		s := e.ID
		if e.Back() {
			s += " back"
		}
		got = append(got, s)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		b, _ := json.MarshalIndent([][]string{got, want}, "", " ")
		t.Errorf("edges, got and want: %s", b)
	}
}

// What JavaScript does not have and builder therefore never draws: a loop with
// an else, a try with an else and several handlers, a loop without an end.
func TestDraw(t *testing.T) {
	plain := does(3, CallPlain, "f")
	brk := Stmt{Kind: StmtBreak, Span: at(5)}
	g := draw(t, Script{End: Pos{20, 1}, Opaque: []Span{at(30)}, Body: []Stmt{
		does(1, CallStage, "s"),
		{Kind: StmtLoop, Span: Span{Pos{2, 1}, Pos{6, 1}}, Head: at(2), Loop: "for-of", Test: Test{Span: at(2), Label: "x in xs", Once: true},
			Body: []Stmt{plain, does(4, CallAgent, "a"), {Kind: StmtIf, Span: at(5), Head: at(5), Test: asks(5, "enough"), Body: []Stmt{brk}}},
			Else: []Stmt{does(6, CallSignal, "all")}},
		does(7, CallEffect, "mail"),
	}})
	wantLines(t, g,
		"s/stage:s#out->s/branch:x in xs",
		"s/branch:x in xs#when:x in xs->s/code:1",
		"s/code:1#out->s/agent:a",
		"s/agent:a#out->s/branch:enough",
		"s/branch:enough#else->s/branch:x in xs back",
		"s/branch:enough#when:enough->s/effect:mail",
		"s/branch:x in xs#else->s/wait:signal all",
		"s/wait:signal all#out->s/effect:mail",
		"s/effect:mail#out->s/end:1",
	)
	if id, ok := g.Locate([]Pos{{30, 3}, {3, 9}}); !ok || id != "s/code:1" {
		t.Errorf("a call in a helper is at %q", id)
	}
	if w, ok := g.WhenAt(Pos{5, 4}); !ok || w.True != "when:enough" || w.False != "else" {
		t.Errorf("when: %+v", w)
	}

	g = draw(t, Script{Body: []Stmt{
		{Kind: StmtTry, Span: Span{Pos{1, 1}, Pos{8, 1}}, Head: at(1), Body: []Stmt{does(2, CallAgent, "a")}, Else: []Stmt{does(3, CallPack, "store")},
			Handlers: []Handler{{"TimeoutError", []Stmt{does(5, CallPack, "log")}}, {"", []Stmt{{Kind: StmtReturn, Span: at(6), Text: "None"}}}},
			Finally:  []Stmt{does(8, CallPack, "close")}},
		{Kind: StmtLoop, Span: Span{Pos{9, 1}, Pos{12, 1}}, Head: at(9), Loop: "while", Test: Test{Span: at(9), Label: "unbegrenzt", Always: true}, Body: []Stmt{does(10, CallAgent, "a")}},
		does(13, CallAgent, "a"), // never reached
	}})
	wantLines(t, g,
		"/branch:bei Fehler#else->/agent:a",
		"/agent:a#out->/code:store",
		"/branch:bei Fehler#when:bei Fehler: TimeoutError->/code:log",
		"/agent:a#error->/code:log",
		"/code:store#out->/code:close",
		"/code:log#out->/code:close",
		"/branch:bei Fehler#when:bei Fehler->/code:close",
		"/agent:a#error->/code:close",
		"/code:close#out->/branch:unbegrenzt",
		"/code:close#out->/end:1",
		"/branch:unbegrenzt#when:unbegrenzt->/agent:a#2",
		"/agent:a#2#out->/branch:unbegrenzt back",
	)
}

func TestDrawFoldsAnApproval(t *testing.T) {
	slow := does(1, CallAgent, "a")
	slow.Top.Deadline = "10m"
	if n := draw(t, Script{End: Pos{9, 1}, Body: []Stmt{slow}}).Nodes[0]; n.Data["timeout"] != "10m" {
		t.Errorf("agent with a timeout: %v", n.Data)
	}
	ask := does(1, CallApprove, "finance")
	ask.Sets = "ok"
	no := asks(2, "no")
	no.Var, no.Not = "ok", true
	g := draw(t, Script{End: Pos{9, 1}, Body: []Stmt{ask, {Kind: StmtIf, Span: at(2), Head: at(2), Test: no, Body: []Stmt{{Kind: StmtReturn, Span: at(3)}}}, does(4, CallPack, "book")}})
	wantLines(t, g, "/approval:finance#rejected->/end:1", "/approval:finance#approved->/code:book", "/code:book#out->/end:2")
}

// The label is the author's, the condition and the arguments are the code's.
func TestDrawSaysWhatTheCodeDoes(t *testing.T) {
	big := asks(1, "over 100")
	big.Condition = "amount > LIMIT (1000)"
	send := does(2, CallEffect, "mail")
	send.Top.Args = []string{"to: input.from"}
	// An approval in the condition itself is one box, not a hidden step.
	ask := Call{Kind: CallApprove, Name: "finance", Written: "approve", At: Pos{4, 9}, Span: at(4)}
	no := asks(4, "declined")
	no.Asks, no.Not, no.Calls = &ask, true, []Call{ask}
	g := draw(t, Script{End: Pos{9, 1}, Body: []Stmt{
		{Kind: StmtIf, Span: at(1), Head: at(1), Test: big, Body: []Stmt{send}},
		{Kind: StmtIf, Span: at(4), Head: at(4), Test: no, Body: []Stmt{{Kind: StmtReturn, Span: at(5)}}},
	}})
	wantLines(t, g,
		"/branch:over 100#when:over 100->/effect:mail",
		"/branch:over 100#else->/approval:finance",
		"/effect:mail#out->/approval:finance",
		"/approval:finance#rejected->/end:1",
		"/approval:finance#approved->/end:2")
	if len(g.Warnings) > 0 {
		t.Error(g.Warnings)
	}
	for _, n := range g.Nodes {
		if n.ID == "/branch:over 100" && n.Data["condition"] != "amount > LIMIT (1000)" {
			t.Errorf("condition %v", n.Data)
		}
		if n.ID == "/effect:mail" && !slices.Equal(n.Data["args"].([]string), send.Top.Args) {
			t.Errorf("arguments %v", n.Data)
		}
	}
	if w, ok := g.WhenAt(Pos{4, 4}); !ok || w.True != "rejected" || w.False != "approved" {
		t.Errorf("when: %+v", w)
	}
}
