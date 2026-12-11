package sandbox

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// turn runs one script through ExecuteTurn with an empty state.
func turn(t *testing.T, s *Sandbox, code string) (logs string, ret json.RawMessage) {
	t.Helper()
	logs, ret, err := s.ExecuteTurn(code, nil)
	if err != nil {
		t.Fatalf("ExecuteTurn: %v\ncode:\n%s", err, code)
	}
	if strings.Contains(code, "state.v =") {
		ret = unwrapV(ret)
	}
	return logs, ret
}

// unwrapV returns what a legacy-style test script left in state.v: those
// scripts return a value, which can no longer be assigned to state itself,
// so they park it in one field. nil when the script returned nothing.
func unwrapV(ret json.RawMessage) json.RawMessage {
	var m map[string]json.RawMessage
	if json.Unmarshal(ret, &m) != nil {
		return ret
	}
	return m["v"]
}

// --- the return-threading contract ----------------------------------

// The whole design rests on this: what a script leaves in state comes
// back as JSON, and is state again next turn without passing through a
// prompt.
func TestExecuteTurnThreadsState(t *testing.T) {
	s := New()

	_, ret := turn(t, s, `state.n = 6 * 7; state.items = ["a", "b"];`)
	if got := string(ret); got != `{"items":["a","b"],"n":42}` && got != `{"n":42,"items":["a","b"]}` {
		t.Fatalf("returned %s", got)
	}

	_, ret2, err := s.ExecuteTurn(`state.doubled = state.n * 2; state.first = state.items[0];`, ret)
	if err != nil {
		t.Fatalf("second turn: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(ret2, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got["doubled"] != float64(84) || got["first"] != "a" || got["n"] != float64(42) {
		t.Errorf("state did not arrive intact: %v", got)
	}
}

// An absent or unusable args blob has to become an empty object, not
// undefined — every script written for this loop dereferences args.
func TestArgsFallsBackToAnEmptyObject(t *testing.T) {
	for name, blob := range map[string]json.RawMessage{
		"nil":     nil,
		"empty":   json.RawMessage(``),
		"null":    json.RawMessage(`null`),
		"invalid": json.RawMessage(`{not json`),
	} {
		t.Run(name, func(t *testing.T) {
			s := New()
			_, ret, err := s.ExecuteTurn(`state.v = (function(args){ return { type: typeof args, keys: Object.keys(args).length }; })(state);`, blob)
			if err != nil {
				t.Fatalf("ExecuteTurn: %v", err)
			}
			if !strings.Contains(string(ret), `"type":"object"`) || !strings.Contains(string(ret), `"keys":0`) {
				t.Errorf("args = %s, want an empty object", ret)
			}
		})
	}
}

// A script that keeps nothing is not an error: it executes for its side
// effects, and what it leaves in state threads on unchanged.
func TestScriptWithoutRunExecutesForSideEffects(t *testing.T) {
	s := New()
	logs, ret := turn(t, s, `log("side effect");`)
	if !strings.Contains(logs, "side effect") {
		t.Errorf("logs = %q", logs)
	}
	if string(ret) != "{}" {
		t.Errorf("ret = %q, want the untouched (empty) state", ret)
	}
}

// state is how a script keeps data: assign to it, and the next turn finds
// it there.
func TestStateThreadsBetweenPlainScripts(t *testing.T) {
	s := New()
	_, ret := turn(t, s, `state.rows = [1, 2, 3]; const total = 6;`)
	logs, ret2, err := s.ExecuteTurn(`state.total = state.rows.reduce((a, b) => a + b, 0); log(state.rows.length, state.total);`, ret)
	if err != nil {
		t.Fatalf("ExecuteTurn: %v", err)
	}
	if !strings.Contains(logs, "3 6") {
		t.Errorf("logs = %q, want rows from the previous turn", logs)
	}
	if string(ret2) != `{"rows":[1,2,3],"total":6}` {
		t.Errorf("ret = %s", ret2)
	}
	// Redeclaring a top-level const next turn is fine: each script runs in its own scope.
	if _, _, err := s.ExecuteTurn(`const total = 1; state.n = total;`, ret2); err != nil {
		t.Errorf("redeclared const: %v", err)
	}
}

// A script that throws threads nothing: the loop keeps the previous
// state, so a half-done step never leaks into the next turn.
func TestStateUnchangedWhenScriptThrows(t *testing.T) {
	s := New()
	_, ret, err := s.ExecuteTurn(`state.partial = true; throw new Error("boom");`, []byte(`{"kept":1}`))
	if err == nil {
		t.Fatal("want the script error")
	}
	if ret != nil {
		t.Errorf("ret = %s, want nil so the loop keeps prevState", ret)
	}
}

// Changing what is in state carries from one turn to the next.
func TestStateFieldsCarry(t *testing.T) {
	s := New()
	_, ret := turn(t, s, `state.n = 6 * 7; state.gone = 1;`)
	_, ret2, err := s.ExecuteTurn(`state.doubled = state.n * 2; delete state.gone; Object.assign(state, { more: true });`, ret)
	if err != nil {
		t.Fatalf("second turn: %v", err)
	}
	if string(ret2) != `{"n":42,"doubled":84,"more":true}` {
		t.Errorf("ret = %s", ret2)
	}
}

// --- answer ---------------------------------------------------------

func TestAnswerEndsTheRun(t *testing.T) {
	s := New()
	turn(t, s, `state.v = (function(args){ answer("the result"); })(state);`)

	value, ok := s.TakeAnswer()
	if !ok {
		t.Fatal("TakeAnswer reported no answer")
	}
	if value != "the result" {
		t.Errorf("answer = %q", value)
	}
}

// Documented behaviour: calling it more than once keeps the last value.
func TestAnswerKeepsTheLastValue(t *testing.T) {
	s := New()
	turn(t, s, `state.v = (function(args){ answer("first"); answer("second"); })(state);`)

	value, ok := s.TakeAnswer()
	if !ok || value != "second" {
		t.Errorf("answer = %q (ok=%v), want %q", value, ok, "second")
	}
}

func TestNoAnswerReportsNone(t *testing.T) {
	s := New()
	turn(t, s, `state.v = (function(args){ return 1; })(state);`)
	if _, ok := s.TakeAnswer(); ok {
		t.Error("a run that never called answer() should report none")
	}
}

// A turn that answers must not leave that answer visible to the next
// one, or a later turn inherits a conclusion it never reached.
func TestAnswerDoesNotSurviveIntoTheNextTurn(t *testing.T) {
	s := New()
	turn(t, s, `state.v = (function(args){ answer("from the first turn"); })(state);`)
	if _, ok := s.TakeAnswer(); !ok {
		t.Fatal("first turn should have answered")
	}
	turn(t, s, `state.v = (function(args){ return 1; })(state);`)
	if value, ok := s.TakeAnswer(); ok {
		t.Errorf("second turn reported an answer of %q", value)
	}
}

// --- isolation between turns ----------------------------------------

// Each turn starts from the same globals the packs registered. Without
// this a script's stray assignment becomes state the next turn reads as
// if it had computed it.
func TestGlobalsDoNotLeakBetweenTurns(t *testing.T) {
	s := New()
	turn(t, s, `globalThis.leaked = "from the first turn"; var alsoLeaked = 1;`)

	_, ret := turn(t, s, `state.v = (function(args){ return { leaked: typeof globalThis.leaked }; })(state);`)
	if !strings.Contains(string(ret), `"leaked":"undefined"`) {
		t.Errorf("a global survived the turn boundary: %s", ret)
	}
}

func TestLogsAreClearedBetweenTurns(t *testing.T) {
	s := New()
	turn(t, s, `log("first");`)
	logs, _ := turn(t, s, `log("second");`)

	if strings.Contains(logs, "first") {
		t.Errorf("logs from a previous turn carried over: %q", logs)
	}
	if !strings.Contains(logs, "second") {
		t.Errorf("logs = %q", logs)
	}
}

// --- failure modes --------------------------------------------------

func TestScriptErrorIsReturnedWithItsLogs(t *testing.T) {
	s := New()
	logs, ret, err := s.ExecuteTurn(`state.v = (function(args){ log("got this far"); throw new Error("boom"); })(state);`, nil)
	if err == nil {
		t.Fatal("want an error")
	}
	if !strings.Contains(err.Error(), "boom") {
		t.Errorf("error = %v", err)
	}
	// The logs leading up to the failure are how the model works out
	// what happened, so they survive the error.
	if !strings.Contains(logs, "got this far") {
		t.Errorf("logs = %q", logs)
	}
	if ret != nil {
		t.Errorf("ret = %s, want nothing", ret)
	}
}

// A pack that panics must not take the process with it. The run fails,
// the sandbox stays usable.
func TestPackPanicIsRecovered(t *testing.T) {
	exploding := Pack{
		Name: "exploding",
		Funcs: []FuncSpec{{Name: "explode", Class: Compute, Handler: func(Call) (any, error) {
			panic("a pack panicked")
		}}},
	}
	s := New(exploding)

	_, _, err := s.ExecuteTurn(`state.v = (function(args){ return explode(); })(state);`, nil)
	if err == nil {
		t.Fatal("want an error")
	}
	// The gate turns it into a JS error, so the script (and the model) is told
	// whose bug it is instead of the whole run failing opaquely.
	if !strings.Contains(err.Error(), "internal error") || !strings.Contains(err.Error(), "a pack panicked") {
		t.Errorf("error = %v", err)
	}

	// Still usable afterwards.
	if _, ret := turn(t, s, `state.v = (function(args){ return 1; })(state);`); string(ret) != "1" {
		t.Errorf("the sandbox did not survive the panic: %s", ret)
	}
}

// goja has no pre-emption of its own; the timeout works by interrupting
// the runtime, and without it a runaway loop is unbounded.
func TestExecutionTimeoutInterruptsARunawayLoop(t *testing.T) {
	s := New()
	s.SetExecTimeout(100 * time.Millisecond)

	start := time.Now()
	_, _, err := s.ExecuteTurn(`state.v = (function(args){ while (true) {} })(state);`, nil)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("an infinite loop should not complete")
	}
	if elapsed > 10*time.Second {
		t.Errorf("the timeout took %s to take effect", elapsed)
	}
}

// The interrupt has to be cleared afterwards, or every later turn dies
// instantly on a signal meant for one that already ended.
func TestSandboxIsUsableAfterATimeout(t *testing.T) {
	s := New()
	s.SetExecTimeout(100 * time.Millisecond)
	if _, _, err := s.ExecuteTurn(`state.v = (function(args){ while (true) {} })(state);`, nil); err == nil {
		t.Fatal("want a timeout")
	}

	s.SetExecTimeout(5 * time.Second)
	if _, ret := turn(t, s, `state.v = (function(args){ return "recovered"; })(state);`); string(ret) != `"recovered"` {
		t.Errorf("ret = %s", ret)
	}
}

// --- events ---------------------------------------------------------

func TestTurnEmitsScriptAndResultEvents(t *testing.T) {
	var kinds []EventKind
	s := New()
	s.SetOnEvent(func(e Event) { kinds = append(kinds, e.Kind) })

	turn(t, s, `state.v = (function(args){ return 1; })(state);`)

	if len(kinds) < 2 || kinds[0] != EventScript || kinds[len(kinds)-1] != EventScriptResult {
		t.Errorf("kinds = %v, want script … script_result", kinds)
	}
}

func TestFailedTurnEmitsAnErrorEvent(t *testing.T) {
	var kinds []EventKind
	s := New()
	s.SetOnEvent(func(e Event) { kinds = append(kinds, e.Kind) })

	if _, _, err := s.ExecuteTurn(`state.v = (function(args){ throw new Error("boom"); })(state);`, nil); err == nil {
		t.Fatal("want an error")
	}
	var sawError bool
	for _, k := range kinds {
		if k == EventError {
			sawError = true
		}
	}
	if !sawError {
		t.Errorf("kinds = %v, want an error event", kinds)
	}
}

// --- auto-return heuristics -----------------------------------------

// isStatement decides whether Execute may prepend "return" to a line.
// It is deliberately conservative: a wrong "yes" produces invalid JS
// and loses the whole run, while a wrong "no" only loses the value.
func TestIsStatement(t *testing.T) {
	statements := []string{
		"var x = 1", "let x = 1", "const x = 1",
		"if (x) {", "if(x) {", "for (;;) {", "for(;;) {",
		"while (x) {", "while(x) {", "do {", "switch (x) {",
		"try {", "function f() {", "class C {",
		"throw new Error()", "break", "continue", "return x", "return;",
		"}", ")", "]", "});", "]);",
		"a(); b()", // two statements on one line
	}
	for _, line := range statements {
		if !isStatement(line) {
			t.Errorf("isStatement(%q) = false, want true — prepending return here would produce invalid JS", line)
		}
	}

	expressions := []string{
		"x", "x + 1", "foo()", "foo(1, 2)", `{ a: 1 }`,
		"x.y.z", "[1, 2, 3]", "await1", // a name merely starting with a keyword
		"variable", "constant", "iffy",
	}
	for _, line := range expressions {
		if isStatement(line) {
			t.Errorf("isStatement(%q) = true, want false", line)
		}
	}
}

func TestAutoReturn(t *testing.T) {
	cases := map[string]struct{ in, want string }{
		"bare expression":       {"foo()", "return foo()"},
		"last line of several":  {"var a = 1\na + 1", "var a = 1\nreturn a + 1"},
		"trailing blank lines":  {"foo()\n\n", "return foo()\n\n"},
		"trailing comment":      {"foo()\n// done", "return foo()\n// done"},
		"already returns":       {"return foo()", "return foo()"},
		"ends in a declaration": {"const a = 1", "const a = 1"},
		"ends in a closing brace": {
			"function f() {\n  return 1\n}", "function f() {\n  return 1\n}",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := autoReturn(tc.in); got != tc.want {
				t.Errorf("autoReturn(%q)\n got %q\nwant %q", tc.in, got, tc.want)
			}
		})
	}
}

// Execute is the other entry point, and its whole value is that a bare
// expression comes back rather than vanishing.
func TestExecuteReturnsTheLastExpression(t *testing.T) {
	s := New()
	got, err := s.Execute("var a = 20\na + 22")
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(got, "42") {
		t.Errorf("Execute = %q, want it to carry 42", got)
	}
}

// The reply's data blocks reach the script as a real array of strings.
func TestBlocksAreInjected(t *testing.T) {
	s := New()
	s.SetBlocks([]string{"a `raw` line", "second"})
	_, ret := turn(t, s, `Object.assign(state, { n: blocks.length, first: blocks[0], isArray: Array.isArray(blocks) });`)
	for _, want := range []string{`"n":2`, `"isArray":true`, "`raw`"} {
		if !strings.Contains(string(ret), want) {
			t.Errorf("ret = %s, missing %s", ret, want)
		}
	}
	s.SetBlocks(nil)
	_, ret = turn(t, s, `state.n = blocks.length;`)
	if string(ret) != `{"n":0}` {
		t.Errorf("no blocks: ret = %s, want {\"n\":0}", ret)
	}
}

// A logged object whose strings span lines reads as text, not as one line
// of escapes; a one-line object keeps compact JSON, and a Go-returned map
// (what exec gives back) is rendered the same way.
func TestLoggedMultilineObjectsAreReadable(t *testing.T) {
	s := New(Pack{Name: "run", Funcs: []FuncSpec{{Name: "fakeExec", Class: Compute, Handler: func(Call) (any, error) {
		return map[string]any{"code": 0, "stdout": "=== RUN   TestA\n--- PASS: TestA\n", "stderr": ""}, nil
	}}}})
	logs, _ := turn(t, s, `console.log("result:", fakeExec()); console.log({a: 1, b: "x"}); console.error({msg: "say \"hi\"\nthen go"});`)
	for _, want := range []string{
		"result: {\n  \"code\": 0\n",
		"\"stdout\": |\n    === RUN   TestA\n    --- PASS: TestA\n",
		`{"a":1,"b":"x"}`,
		"[error] {\n  \"msg\": |\n    say \"hi\"\n    then go\n}",
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("logs lack %q:\n%s", want, logs)
		}
	}
}
