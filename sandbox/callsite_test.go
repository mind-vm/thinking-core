package sandbox

import (
	"reflect"
	"testing"
)

// siteSandbox binds f (a gated Compute function) and records every call it
// sees, so a test reads Call.Sites the way a Policy would.
func siteSandbox(t *testing.T) (*Sandbox, *[]Call, *[]Event) {
	t.Helper()
	var calls []Call
	var events []Event
	s := New()
	s.SetOnEvent(func(e Event) { events = append(events, e) })
	s.Func(FuncSpec{Name: "f", Class: Compute, Handler: func(c Call) (any, error) {
		calls = append(calls, c)
		return 1, nil
	}})
	return s, &calls, &events
}

// The position goja reports for a call is the "(" of the call, 1-based, and
// the wrapper's "(function(){" line is not counted.
func TestCallSitesPointAtTheOpenParenthesis(t *testing.T) {
	s, calls, _ := siteSandbox(t)
	run(t, s, "var a = 1;\n  var x = f( 1 );\nf(2); f(3)")
	want := [][]Pos{{{2, 12}}, {{3, 2}}, {{3, 8}}}
	if len(*calls) != 3 {
		t.Fatalf("calls = %d", len(*calls))
	}
	for i, c := range *calls {
		if !reflect.DeepEqual(c.Sites, want[i]) {
			t.Errorf("call %d sites = %v, want %v", i, c.Sites, want[i])
		}
	}
}

// A call made through a helper reports the call inside the helper first and
// the helper's own call site after it.
func TestCallSitesHelperInnermostFirst(t *testing.T) {
	s, calls, _ := siteSandbox(t)
	run(t, s, "function g(){ return f(); }\nvar r = g();")
	got := (*calls)[0].Sites
	want := []Pos{{1, 23}, {2, 10}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("sites = %v, want %v", got, want)
	}
}

// A program the host named is not the script: its frames drop out, the
// script's frame that called into it stays. The library's call sits on its
// line 2, a valid line of the script, so only the name can exclude it.
func TestCallSitesNamedProgramExcluded(t *testing.T) {
	s, calls, _ := siteSandbox(t)
	if _, err := s.runtime.RunScript("lib", "\nfunction h(){ return f(); }"); err != nil {
		t.Fatal(err)
	}
	run(t, s, "\nh()")
	got := (*calls)[0].Sites
	if want := []Pos{{2, 2}}; !reflect.DeepEqual(got, want) {
		t.Errorf("sites = %v, want %v", got, want)
	}
}

// Array.prototype.map is a native frame between two script frames; it is not
// a site.
func TestCallSitesNativeFramesExcluded(t *testing.T) {
	s, calls, _ := siteSandbox(t)
	run(t, s, "[1].map(function(){ return f(2) })")
	got := (*calls)[0].Sites
	want := []Pos{{1, 29}, {1, 8}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("sites = %v, want %v", got, want)
	}
}

func TestCallSitesCappedAtSixteen(t *testing.T) {
	s, calls, _ := siteSandbox(t)
	run(t, s, "function r(n){ return n == 0 ? f() : r(n - 1) }\nr(40)")
	if got := len((*calls)[0].Sites); got != 16 {
		t.Errorf("sites = %d, want 16", got)
	}
}

// Execute auto-returns the last expression, which rewrites that line; the
// sites still name the code as the caller wrote it.
func TestCallSitesExecuteUndoesAutoReturn(t *testing.T) {
	s, calls, _ := siteSandbox(t)
	if _, err := s.Execute("var a = 1;\n    f(2)"); err != nil {
		t.Fatal(err)
	}
	if got, want := (*calls)[0].Sites, []Pos{{2, 6}}; !reflect.DeepEqual(got, want) {
		t.Errorf("sites = %v, want %v", got, want)
	}
}

// Columns count UTF-8 bytes, not characters: goja reports 18 here, where an
// editor shows 16. Pinned because the diagram generator must count the same way.
func TestCallSitesColumnAfterNonASCII(t *testing.T) {
	s, calls, _ := siteSandbox(t)
	run(t, s, "var s = 'äö'; f()")
	if got, want := (*calls)[0].Sites, []Pos{{1, 18}}; !reflect.DeepEqual(got, want) {
		t.Errorf("sites = %v, want %v", got, want)
	}
}

func TestCallEventCarriesSites(t *testing.T) {
	s, _, events := siteSandbox(t)
	run(t, s, "var a = 1;\nf()")
	var p map[string]any
	for _, e := range *events {
		if e.Kind == EventCall {
			p = e.Payload
		}
	}
	if p["line"] != 2 || p["col"] != 2 {
		t.Errorf("line/col = %v/%v", p["line"], p["col"])
	}
	if got, _ := p["sites"].([][2]int); !reflect.DeepEqual(got, [][2]int{{2, 2}}) {
		t.Errorf("sites = %v", p["sites"])
	}
}

// A call that did not come from a script has no position, and the payload
// then carries no line key rather than a zero.
func TestCallEventOmitsSitesWithoutScript(t *testing.T) {
	s, _, events := siteSandbox(t)
	if _, err := s.runtime.RunScript("host", "f()"); err != nil {
		t.Fatal(err)
	}
	for _, e := range *events {
		if e.Kind != EventCall {
			continue
		}
		for _, k := range []string{"line", "col", "sites"} {
			if _, ok := e.Payload[k]; ok {
				t.Errorf("payload has %q without a script frame", k)
			}
		}
		return
	}
	t.Fatal("no call event")
}

// A replayed call (CallCache hit) is the same call at the same place.
func TestCallSitesSameOnCachedReplay(t *testing.T) {
	var events []Event
	cache := NewMemoryCallCache()
	var sites [][]any
	for i := 0; i < 2; i++ {
		s := New()
		s.SetOnEvent(func(e Event) { events = append(events, e) })
		s.SetReplayCache(cache)
		s.SetSession(Session{ID: "s", Seq: 1})
		s.Func(FuncSpec{Name: "f", Class: Read, Handler: func(Call) (any, error) { return 1, nil }})
		run(t, s, "var a;\nf()")
		for _, e := range events {
			if e.Kind == EventCall {
				sites = append(sites, []any{e.Payload["cached"], e.Payload["sites"]})
			}
		}
		events = nil
	}
	if len(sites) != 2 || sites[0][0] != false || sites[1][0] != true {
		t.Fatalf("want a live then a cached call: %v", sites)
	}
	if !reflect.DeepEqual(sites[0][1], sites[1][1]) {
		t.Errorf("sites differ on replay: %v vs %v", sites[0][1], sites[1][1])
	}
}

func BenchmarkGatedCall(b *testing.B) {
	s := New()
	s.Func(FuncSpec{Name: "f", Class: Compute, Handler: func(Call) (any, error) { return 1, nil }})
	for _, depth := range []int{1, 8} {
		code := "function r(n){ return n == 0 ? f() : r(n - 1) }\nfor (let i = 0; i < 1000; i++) r(" + string(rune('0'+depth-1)) + ")"
		b.Run(map[int]string{1: "depth1", 8: "depth8"}[depth], func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				if _, _, err := s.ExecuteTurn(code, nil); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkGatedCallDeepStack(b *testing.B) {
	s := New()
	s.Func(FuncSpec{Name: "f", Class: Compute, Handler: func(Call) (any, error) { return 1, nil }})
	code := "function r(n){ return n == 0 ? f() : r(n - 1) }\nfor (let i = 0; i < 100; i++) r(400)"
	for i := 0; i < b.N; i++ {
		if _, _, err := s.ExecuteTurn(code, nil); err != nil {
			b.Fatal(err)
		}
	}
}

// goja ends a line at \n, \r\n, a lone \r, U+2028 and U+2029 — inside string
// literals too — so the line count must follow, or a call on a later line
// is judged to lie outside the code and loses its position.
func TestCallSitesLineTerminatorsLikeGoja(t *testing.T) {
	for name, tc := range map[string]struct {
		code string
		want Pos
	}{
		"lone CR":             {"var a=1;\rf()", Pos{2, 2}},
		"CRLF is one":         {"var a=1;\r\nf()", Pos{2, 2}},
		"U+2028 in a string":  {"var a='x y';\nf()", Pos{3, 2}},
		"U+2029 in a string":  {"var a='x y';\nf()", Pos{3, 2}},
		"mixed, call on last": {"1;\r\n2;\r3;\n4; 5;\nf()", Pos{6, 2}},
	} {
		t.Run(name, func(t *testing.T) {
			s, calls, _ := siteSandbox(t)
			run(t, s, tc.code)
			if len(*calls) != 1 || !reflect.DeepEqual((*calls)[0].Sites, []Pos{tc.want}) {
				t.Errorf("calls = %d, sites = %v, want %v", len(*calls), (*calls)[0].Sites, tc.want)
			}
		})
	}
}
