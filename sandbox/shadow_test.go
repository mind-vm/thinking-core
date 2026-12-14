package sandbox

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

const shadowReason = "reads one fixture and leaves nothing behind"

func shadowSim(reach func(string) bool) *Simulation {
	sim := &Simulation{}
	sim.Shadow = &Shadow{Reach: reach}
	return sim
}

// A Read that declares Shadow runs for real before its own Simulate, because a
// shadow run exists to see the production answer; the Simulate stays as the
// fallback for a run without a Shadow.
func TestDeclaredShadowReadRunsRealBeforeSimulate(t *testing.T) {
	var real, simulated int
	spec := FuncSpec{Name: "r", Class: Read, Shadow: shadowReason,
		Handler:  func(Call) (any, error) { real++; return "real", nil },
		Simulate: func(Call, *SimState) (any, error) { simulated++; return "pack", nil }}
	s := simSandbox(t, shadowSim(nil), spec)
	logs, _, err := exec(s, `log(r())`)
	if err != nil || logs != "real" || real != 1 || simulated != 0 {
		t.Fatalf("logs %q real %d simulated %d err %v", logs, real, simulated, err)
	}

	// Without a Shadow the same spec is simulated.
	real, simulated = 0, 0
	s = simSandbox(t, &Simulation{}, spec)
	logs, _, err = exec(s, `log(r())`)
	if err != nil || logs != "pack" || real != 0 || simulated != 1 {
		t.Fatalf("no shadow: logs %q real %d simulated %d err %v", logs, real, simulated, err)
	}
}

// A Read that does not declare Shadow stays off the host even in a shadow run:
// Simulate answers it, and with none it is a gap. The handler counter is the
// assertion.
func TestUndeclaredReadInShadowIsSimulatedOrAGap(t *testing.T) {
	var real int
	h := func(Call) (any, error) { real++; return "real", nil }
	s := simSandbox(t, shadowSim(nil),
		FuncSpec{Name: "withSim", Class: Read, Handler: h, Simulate: func(Call, *SimState) (any, error) { return "pack", nil }},
		FuncSpec{Name: "gap", Class: Read, Handler: h, NoSimulation: "reads a database nobody can make up"})
	logs, _, err := exec(s, `log(withSim()); try { gap() } catch (e) { log(e.message) }`)
	if err != nil {
		t.Fatal(err)
	}
	if real != 0 || !strings.Contains(logs, "pack") || !strings.Contains(logs, "not available in this run") {
		t.Fatalf("logs %q, real handler ran %d times", logs, real)
	}
}

// Real used to free any Read by itself; it can only narrow now. A host that
// leaned on the old behaviour gets a gap, not a production read it never
// declared.
func TestRealAloneDoesNotFreeARead(t *testing.T) {
	var real int
	spec := FuncSpec{Name: "r", Class: Read, NoSimulation: "reads a database nobody can make up",
		Handler: func(Call) (any, error) { real++; return "real", nil }}
	for name, sim := range map[string]*Simulation{
		"no shadow":       {Real: func(FuncSpec) bool { return true }},
		"shadow, no decl": {Real: func(FuncSpec) bool { return true }, Shadow: &Shadow{}},
	} {
		s := simSandbox(t, sim, spec)
		logs, _, err := exec(s, `try { log(r()) } catch (e) { log("gap") }`)
		if err != nil || logs != "gap" || real != 0 {
			t.Errorf("%s: logs %q real %d err %v", name, logs, real, err)
		}
	}
	// Real narrows a declared Read.
	spec.Shadow = shadowReason
	sim := shadowSim(nil)
	sim.Real = func(FuncSpec) bool { return false }
	s := simSandbox(t, sim, spec)
	if logs, _, _ := exec(s, `try { log(r()) } catch (e) { log("gap") }`); logs != "gap" || real != 0 {
		t.Errorf("Real=false did not narrow: %q real %d", logs, real)
	}
}

// External is real only per call: every target must be reachable and there
// must be one. A call with no target says nothing about where it goes, so it
// is not vouched for.
func TestShadowExternalIsRealOnlyWhenEveryTargetIsReachable(t *testing.T) {
	var real int
	targets := func(args []any) []string {
		var out []string
		for _, a := range args {
			out = append(out, a.(string))
		}
		return out
	}
	spec := FuncSpec{Name: "x", Class: External, Shadow: shadowReason, Targets: targets,
		NoSimulation: "the reply is the world's data",
		Handler:      func(Call) (any, error) { real++; return "real", nil }}
	reach := func(t string) bool { return strings.HasPrefix(t, "ok") }

	cases := []struct {
		name string
		sim  *Simulation
		js   string
		real int
	}{
		{"all reachable", shadowSim(reach), `log(x("ok1", "ok2"))`, 1},
		{"one unreachable", shadowSim(reach), `try { x("ok1", "bad") } catch (e) { log("gap") }`, 0},
		{"no targets", shadowSim(reach), `try { x() } catch (e) { log("gap") }`, 0},
		{"nil Reach", shadowSim(nil), `try { x("ok1") } catch (e) { log("gap") }`, 0},
	}
	for _, tc := range cases {
		real = 0
		s := simSandbox(t, tc.sim, spec)
		logs, _, err := exec(s, tc.js)
		if err != nil || real != tc.real {
			t.Errorf("%s: real %d, want %d (logs %q, err %v)", tc.name, real, tc.real, logs, err)
		}
		if tc.real == 0 && logs != "gap" {
			t.Errorf("%s: logs %q, want a gap", tc.name, logs)
		}
	}
}

// An unreachable External still tries the pack's Simulate before the gap.
func TestShadowExternalOutOfReachFallsBackToSimulate(t *testing.T) {
	var real int
	spec := FuncSpec{Name: "x", Class: External, Shadow: shadowReason,
		Targets:  func([]any) []string { return []string{"elsewhere"} },
		Handler:  func(Call) (any, error) { real++; return "real", nil },
		Simulate: func(Call, *SimState) (any, error) { return "pack", nil }}
	s := simSandbox(t, shadowSim(func(string) bool { return false }), spec)
	logs, _, err := exec(s, `log(x())`)
	if err != nil || logs != "pack" || real != 0 {
		t.Fatalf("logs %q real %d err %v", logs, real, err)
	}
}

// The scenario still outranks the real read: a test that pins an answer must
// get it even where the world could have answered.
func TestShadowScenarioOutranksRealRead(t *testing.T) {
	var real int
	spec := FuncSpec{Name: "r", Class: Read, Shadow: shadowReason, NoSimulation: "reads a fixture nobody can make up",
		Handler: func(Call) (any, error) { real++; return "real", nil }}
	sim := shadowSim(nil)
	sim.Scenario = &simulatorFunc{fn: func(Call, *SimState) (any, bool, error) { return "scripted", true, nil }}
	s := simSandbox(t, sim, spec)
	if logs, _, _ := exec(s, `log(r())`); logs != "scripted" || real != 0 {
		t.Fatalf("logs %q real %d", logs, real)
	}
}

// Setting Shadow by hand on a Write or Irreversible spec must not free it:
// isolate still takes the handler away.
func TestShadowNeverFreesWriteOrIrreversible(t *testing.T) {
	var real int
	for _, class := range []Class{Write, Irreversible} {
		s := New()
		s.Func(FuncSpec{Name: "w", Class: class, Shadow: shadowReason,
			NoSimulation: "changes the world and cannot be made up",
			Targets:      func([]any) []string { return []string{"t"} },
			Handler:      func(Call) (any, error) { real++; return "real", nil }})
		st, _ := NewSimState(nil)
		s.SetGate(GateConfig{Simulation: &Simulation{State: st, Real: func(FuncSpec) bool { return true },
			Shadow: &Shadow{Reach: func(string) bool { return true }}}})
		if _, err := s.specByName["w"].Handler(Call{}); err == nil {
			t.Errorf("%s kept its real handler", class)
		}
	}
	if real != 0 {
		t.Errorf("a real handler ran %d times", real)
	}
}

func TestShadowGaps(t *testing.T) {
	specs := []FuncSpec{
		{Name: "ok", Class: Read, Shadow: shadowReason},
		{Name: "none", Class: Read},
		{Name: "short", Class: Read, Shadow: "safe"},
		{Name: "w", Class: Write, Shadow: shadowReason},
		{Name: "i", Class: Irreversible, Shadow: shadowReason},
		{Name: "c", Class: Compute, Shadow: shadowReason},
		{Name: "x", Class: External, Shadow: shadowReason},
	}
	got := strings.Join(ShadowGaps(specs), "\n")
	for _, name := range []string{"short", "w:", "i:", "c:"} {
		if !strings.Contains(got, name) {
			t.Errorf("gaps %q do not flag %s", got, name)
		}
	}
	for _, name := range []string{"ok:", "none:", "x:"} {
		if strings.Contains(got, name) {
			t.Errorf("gaps %q flag %s", got, name)
		}
	}
	if ShadowGaps(specs[:2]) != nil {
		t.Error("no gap should give nil")
	}
}

func TestDeclareShadow(t *testing.T) {
	p := Pack{Name: "p", Funcs: []FuncSpec{
		{Name: "a", Class: Read}, {Name: "b", Class: External}, {Name: "w", Class: Write}}}
	q := DeclareShadow(p, shadowReason, "a", "b")
	if q.Funcs[0].Shadow == "" || q.Funcs[1].Shadow == "" || q.Funcs[2].Shadow != "" {
		t.Fatalf("shadow stances: %+v", q.Funcs)
	}
	if p.Funcs[0].Shadow != "" {
		t.Error("DeclareShadow changed the original pack's specs")
	}
	for name, f := range map[string]func(){
		"unknown": func() { DeclareShadow(p, shadowReason, "nope") },
		"write":   func() { DeclareShadow(p, shadowReason, "w") },
		"empty":   func() { DeclareShadow(p, "", "a") },
		"short":   func() { DeclareShadow(p, "it is fine", "a") },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: want a panic", name)
				}
			}()
			f()
		}()
	}
}

// A real GET in a shadow run must not be led off the host the run named: the
// allowlist checked the first URL, and a redirect is a second one nobody
// checked.
func TestShadowFetchRefusesCrossHostRedirect(t *testing.T) {
	var hitsB atomic.Int32
	b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsB.Add(1)
		_, _ = w.Write([]byte("b"))
	}))
	defer b.Close()
	var a *httptest.Server
	a = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/same":
			_, _ = w.Write([]byte("same-host ok"))
		case "/hop":
			http.Redirect(w, r, a.URL+"/same", http.StatusFound)
		default:
			http.Redirect(w, r, b.URL+"/x", http.StatusFound)
		}
	}))
	defer a.Close()

	s := New(FetchPack(t.Context()))
	s.SetPolicy(AllowAll)
	st, _ := NewSimState(nil)
	aHost := strings.TrimPrefix(a.URL, "http://")
	s.SetGate(GateConfig{Simulation: &Simulation{State: st,
		Shadow: &Shadow{Reach: func(u string) bool { return strings.Contains(u, aHost) }}}})

	logs, _, err := exec(s, `try { log(fetch("`+a.URL+`/away").body) } catch (e) { log(e.message) }`)
	if err != nil {
		t.Fatal(err)
	}
	if hitsB.Load() != 0 || !strings.Contains(logs, "127.0.0.1") || strings.Contains(logs, "\nb") || logs == "b" {
		t.Fatalf("logs %q, B hit %d times", logs, hitsB.Load())
	}
	if !strings.Contains(logs, "redirect") {
		t.Errorf("error %q does not say what happened", logs)
	}
	// Same-host redirects keep working.
	logs, _, err = exec(s, `log(fetch("`+a.URL+`/hop").body)`)
	if err != nil || logs != "same-host ok" {
		t.Fatalf("same-host redirect: logs %q err %v", logs, err)
	}
}

// A Reach narrower than a host (a path prefix) must hold for the redirect
// target too, or a 302 on the same host walks around it.
func TestShadowFetchRedirectMustPassReachAgain(t *testing.T) {
	var hitsAdmin atomic.Int32
	var a *httptest.Server
	a = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/admin") {
			hitsAdmin.Add(1)
			_, _ = w.Write([]byte("admin"))
			return
		}
		http.Redirect(w, r, a.URL+"/admin/x", http.StatusFound)
	}))
	defer a.Close()

	s := New(FetchPack(t.Context()))
	s.SetPolicy(AllowAll)
	st, _ := NewSimState(nil)
	s.SetGate(GateConfig{Simulation: &Simulation{State: st,
		Shadow: &Shadow{Reach: func(u string) bool { return strings.HasPrefix(u, a.URL+"/readonly/") }}}})

	logs, _, err := exec(s, `try { log(fetch("`+a.URL+`/readonly/r").body) } catch (e) { log(e.message) }`)
	if err != nil {
		t.Fatal(err)
	}
	if hitsAdmin.Load() != 0 || !strings.Contains(logs, "may not reach") {
		t.Fatalf("logs %q, admin hit %d times", logs, hitsAdmin.Load())
	}
}

// A method-override header would make a shadow run's real GET a write on a
// server that honours it, so a simulation refuses it before anything is sent.
func TestShadowFetchRefusesMethodOverride(t *testing.T) {
	var hits atomic.Int32
	a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte("ok"))
	}))
	defer a.Close()
	s := New(FetchPack(t.Context()))
	s.SetPolicy(AllowAll)
	st, _ := NewSimState(nil)
	s.SetGate(GateConfig{Simulation: &Simulation{State: st,
		Shadow: &Shadow{Reach: func(string) bool { return true }}}})
	logs, _, err := exec(s, `try { fetch("`+a.URL+`/r", {headers: {"X-HTTP-Method-Override": "DELETE"}}); log("sent") } catch (e) { log(e.message) }`)
	if err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 0 || !strings.Contains(logs, "refused") {
		t.Fatalf("logs %q, server hit %d times", logs, hits.Load())
	}
	logs, _, err = exec(s, `log(fetch("`+a.URL+`/r", {headers: {"Accept": "text/plain"}}).body)`)
	if err != nil || logs != "ok" {
		t.Fatalf("plain header: logs %q err %v", logs, err)
	}
}
