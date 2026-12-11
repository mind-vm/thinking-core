package sandbox

import (
	"strings"
	"testing"
)

// Every way to reach the Function constructor must fail the same way: one
// forgotten route (a generator's prototype, say) would be the whole hole.
func TestHardenBlocksDynamicCode(t *testing.T) {
	forms := map[string]string{
		"eval":          `eval("1+1")`,
		"indirect eval": `(0, eval)("1+1")`,
		"Function":      `Function("return 1")`,
		"new Function":  `new Function("return 1")`,
		"constructor":   `(function(){}).constructor("return 1")`,
		"arrow":         `(() => {}).constructor("return 1")`,
		"generator":     `(function*(){}).constructor("return 1")`,
		"async":         `(async function(){}).constructor("return 1")`,
		"proto walk":    `Object.getPrototypeOf(function(){}).constructor("return 1")`,
	}
	for name, code := range forms {
		t.Run(name, func(t *testing.T) {
			s := New()
			_, _, err := s.ExecuteTurn(code, nil)
			if err == nil || !strings.Contains(err.Error(), "disabled") {
				t.Fatalf("err = %v, want a 'disabled' error", err)
			}
			// The model must be told what to do instead.
			if !strings.Contains(err.Error(), "write the") {
				t.Errorf("err = %v, want guidance", err)
			}
		})
	}
}

func TestHardenErrorsAreCatchable(t *testing.T) {
	s := New()
	logs, _, err := s.ExecuteTurn(`try { eval("1") } catch (e) { log("caught " + e.message) }`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs, "caught eval is disabled") {
		t.Errorf("logs = %q", logs)
	}
}

func TestHardenKeepsInstanceof(t *testing.T) {
	s := New()
	logs, _, err := s.ExecuteTurn(`log(String((function(){}) instanceof Function), typeof Function, typeof eval)`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs, "true function function") {
		t.Errorf("logs = %q", logs)
	}
}

// A script must not be able to put the real thing back by assignment.
func TestHardenCannotBeOverwritten(t *testing.T) {
	s := New()
	_, _, err := s.ExecuteTurn(`eval = 1; eval("1")`, nil)
	if err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("err = %v, want eval still disabled", err)
	}
	s = New()
	_, _, err = s.ExecuteTurn(`Function.prototype.constructor = 1; (function(){}).constructor("return 1")`, nil)
	if err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("err = %v, want constructor still disabled", err)
	}
}

// goja cannot compile async generators, so a script cannot write one and
// there is no constructor to reach; harden skips the form. Guard that: if a
// goja upgrade adds support, this test fails and harden must cover it.
func TestHardenAsyncGeneratorsStillUnsupported(t *testing.T) {
	s := New()
	_, _, err := s.ExecuteTurn(`(async function*(){}).constructor("return 1")`, nil)
	if err == nil || (!strings.Contains(err.Error(), "disabled") && !strings.Contains(err.Error(), "not supported")) {
		t.Fatalf("err = %v", err)
	}
}

// Ordinary code that never builds code from strings is untouched.
func TestHardenLeavesNormalCodeAlone(t *testing.T) {
	s := New()
	logs, _, err := s.ExecuteTurn(`
		const f = function*(){ yield 1 };
		const g = async () => 2;
		log([...f()].length, [1,2].map(x => x*2).join(","), JSON.stringify({a:1}));
	`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs, "1 2,4 {\"a\":1}") {
		t.Errorf("logs = %q", logs)
	}
}

// eval and Function are part of the base set: they must not look like stray
// globals, or resetGlobals would delete them and the stub would vanish.
func TestHardenAddsNoEnumerableGlobals(t *testing.T) {
	s := New()
	for _, k := range s.runtime.GlobalObject().Keys() {
		if k == "eval" || k == "Function" {
			t.Errorf("global key %q is enumerable", k)
		}
	}
	if _, _, err := s.ExecuteTurn(`globalThis.x = 1`, nil); err != nil {
		t.Fatal(err)
	}
	_, _, err := s.ExecuteTurn(`eval("1")`, nil)
	if err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("after a reset: err = %v", err)
	}
}

func TestHardenKeepsRequireAndModules(t *testing.T) {
	s := New(RequirePack(), SkillPack("mod", `return 5`, "test"))
	s.AddSkillCode("m", `module.exports = { v: 7 }`)
	logs, _, err := s.ExecuteTurn(`log(require("m").v, mod())`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs, "7 5") {
		t.Errorf("logs = %q", logs)
	}
}
