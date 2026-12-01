package sandbox

import (
	"encoding/json"
	"strings"
	"testing"
)

// Replacing state used to carry silently, which also meant `state = rows`
// wiped everything kept so far. Every spelling of it now throws a TypeError
// a script can catch, the message names the fix, and the previous state is
// kept like after any throwing script.
func TestReplacingStateThrows(t *testing.T) {
	prev := json.RawMessage(`{"kept":1}`)
	for _, code := range []string{
		`state = {a: 1};`,
		`state = null;`,
		`globalThis.state = {a: 1};`,
		`this.state = {a: 1};`,
		`"use strict"; state = [];`,
	} {
		s := New()
		_, ret, err := s.ExecuteTurn(code, prev)
		if err == nil {
			t.Errorf("%s: no error, ret=%s", code, ret)
			continue
		}
		if !strings.Contains(err.Error(), "state cannot be replaced") || !strings.Contains(err.Error(), "state.rows = rows") {
			t.Errorf("%s: error does not name the fix: %v", code, err)
		}
		if ret != nil {
			t.Errorf("%s: ret = %s, want nil so the loop keeps the previous state", code, ret)
		}
	}
}

func TestReplacingStateIsCatchable(t *testing.T) {
	s := New()
	_, ret := turn(t, s, `try { state = {}; } catch (e) { state.caught = e instanceof TypeError; }`)
	if string(ret) != `{"caught":true}` {
		t.Errorf("ret = %s", ret)
	}
}

// Changing what is inside state is the supported way, in every form.
func TestStateContentsCanChange(t *testing.T) {
	s := New()
	_, ret, err := s.ExecuteTurn(`state.x = 2; delete state.y; Object.assign(state, {z: 3}); state.list.push(4);`,
		json.RawMessage(`{"x":1,"y":1,"list":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	if string(ret) != `{"x":2,"list":[4],"z":3}` {
		t.Errorf("ret = %s", ret)
	}
}

// A declaration of the script's own would hide the carried state, so the
// turn would keep nothing and say nothing. It is refused before it runs.
func TestShadowingStateIsRefused(t *testing.T) {
	for name, code := range map[string]string{
		"let":           `let state = {}; state.a = 1;`,
		"const":         `const state = {};`,
		"var":           `var state = {};`,
		"function":      `function state() {}`,
		"nested block":  `if (true) { let state = 1; }`,
		"nested func":   `function f() { var state = 1; return state; } f();`,
		"parameter":     `[1].map(function (state) { return state; });`,
		"arrow param":   `[1].map(state => state);`,
		"catch":         `try { x(); } catch (state) {}`,
		"destructuring": `const { state } = obj;`,
		"array pattern": `const [state] = [1];`,
		"for of":        `for (const state of [1]) {}`,
		"class":         `class state {}`,
		"rest param":    `(function (...state) {})();`,
	} {
		s := New()
		ran := false
		s.runtime.GlobalObject().Set("sideEffect", func() { ran = true })
		s.baseKeys = snapshotGlobalKeys(s.runtime)
		_, ret, err := s.ExecuteTurn("sideEffect();\n"+code, json.RawMessage(`{"kept":1}`))
		if err == nil {
			t.Errorf("%s: not refused", name)
			continue
		}
		if !strings.Contains(err.Error(), "declares its own `state`") || !strings.Contains(err.Error(), "state.rows = rows") {
			t.Errorf("%s: error = %v", name, err)
		}
		if ran || ret != nil {
			t.Errorf("%s: the script ran (%v) or returned state (%s)", name, ran, ret)
		}
	}
}

// Names that merely contain or mention state are not shadows.
func TestStateLookalikesAreNotRefused(t *testing.T) {
	for name, code := range map[string]string{
		"local named stateRows": `const stateRows = [1]; state.rows = stateRows;`,
		"property":              `const obj = {state: 1}; state.v = obj.state;`,
		"shorthand read":        `const o = {state}; o.state.a = 1;`,
		"dot assign":            `const o = {}; o.state = 2; state.v = o.state;`,
		"string":                `state.v = "let state = 1";`,
		"initializer reads":     `const copy = state.rows; state.n = 1;`,
		"destructure from":      `const { rows } = state; state.n = 1;`,
		"top-level return":      `state.n = 1; return;`,
	} {
		s := New()
		if _, _, err := s.ExecuteTurn(code, json.RawMessage(`{"rows":[1]}`)); err != nil {
			t.Errorf("%s: wrongly refused or failed: %v", name, err)
		}
	}
}

// A script that does not parse reports the ordinary syntax error, not the
// shadowing refusal.
func TestSyntaxErrorStillSurfaces(t *testing.T) {
	s := New()
	_, _, err := s.ExecuteTurn(`let state = ;`, nil)
	if err == nil || strings.Contains(err.Error(), "declares its own") {
		t.Fatalf("err = %v, want the syntax error", err)
	}
}

func TestUnsavableValuesAreNoticed(t *testing.T) {
	s := New()
	_, ret, err := s.ExecuteTurn(`
		class Point { constructor() { this.x = 1; } }
		class Empty {}
		state.byCustomer = new Map([["a", 1]]);
		state.deep = { tags: new Set([1]), list: [{ f: function () {} }] };
		state.point = new Point();
		state.empty = new Empty();
		state.when = new Date(0);
		state.ok = { a: [1, 2] };`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(ret), `"ok":{"a":[1,2]}`) {
		t.Errorf("the rest of state was not kept: %s", ret)
	}
	got := strings.Join(s.TakeNotices(), "\n")
	for _, want := range []string{
		"state.byCustomer is a Map; it was saved as {} — use a plain object or an array of [key, value] pairs",
		"state.deep.tags is a Set; it was saved as {} — use an array",
		"state.deep.list[0].f is a function",
		"state.empty is an instance of Empty",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	for _, not := range []string{"state.when", "state.ok", "state.point"} {
		if strings.Contains(got, not) {
			t.Errorf("%s wrongly reported:\n%s", not, got)
		}
	}
	if len(s.TakeNotices()) != 0 {
		t.Error("notices were not cleared by TakeNotices")
	}
}

// A pooled sandbox runs many turns: the accessor must still work, and one
// session's state must not appear in the next session's turn.
func TestStateAccessorSurvivesReuseWithoutLeaking(t *testing.T) {
	s := New()
	if _, _, err := s.ExecuteTurn(`state.secret = "A"; globalThis.leak = 1;`, nil); err != nil {
		t.Fatal(err)
	}
	// Another session starts from its own (empty) state.
	_, ret, err := s.ExecuteTurn(`state.seen = typeof state.secret + "/" + typeof leak;`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if string(ret) != `{"seen":"undefined/undefined"}` {
		t.Errorf("ret = %s", ret)
	}
	if _, _, err := s.ExecuteTurn(`state = {};`, nil); err == nil {
		t.Error("the accessor stopped throwing on the second turn")
	}
	// Outside a turn the global holds no session's data.
	if v, err := s.runtime.RunString(`Object.keys(state).length`); err != nil || v.ToInteger() != 0 {
		t.Errorf("state outside a turn = %v, %v", v, err)
	}
}

func TestInitialStateSeedsTheTurn(t *testing.T) {
	s := New()
	_, ret, err := s.ExecuteTurn(`state.n = state.seed + 1;`, json.RawMessage(`{"seed":41}`))
	if err != nil || string(ret) != `{"seed":41,"n":42}` {
		t.Fatalf("ret = %s, err = %v", ret, err)
	}
}
