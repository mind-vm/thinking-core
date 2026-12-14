package sandbox

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
)

// simulatorFunc adapts a function to Simulator and counts consultations, so a
// test can say "never asked" as a number.
type simulatorFunc struct {
	n  int
	fn func(c Call, st *SimState) (any, bool, error)
}

func (s *simulatorFunc) Answer(_ context.Context, c Call, st *SimState) (any, bool, error) {
	s.n++
	if s.fn == nil {
		return nil, false, nil
	}
	return s.fn(c, st)
}

var allClasses = []Class{Read, Compute, Write, External, Irreversible}

// simEvents collects the call events of a sandbox.
type simEvents struct {
	mu sync.Mutex
	ev []Event
}

func (e *simEvents) on(ev Event) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if ev.Kind == EventCall {
		e.ev = append(e.ev, ev)
	}
}

func (e *simEvents) payload(name string) map[string]any {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, ev := range e.ev {
		if ev.Payload["name"] == name {
			return ev.Payload
		}
	}
	return nil
}

// TestSimulationAnswerMatrix is the property that makes simulation safe: for
// every class and every combination of who could answer a call (the scenario,
// the pack's own Simulate, the real handler through Real), the real handler
// runs exactly when nothing simulated the call, Real says yes AND the class is
// one a simulation may ever run for real: Compute, or Read/External that the
// pack declared Shadow in a run that has a Shadow (and, for External, whose
// target Reach accepts). A declared shadow call asks for real before the
// pack's Simulate; the scenario still goes first. The table is
// generated, not hand-picked, so a class or source added later is covered by
// adding one constant; the real-handler counter is the assertion, not the
// result text, because a leak that also returns a plausible value is the one
// that matters.
func TestSimulationAnswerMatrix(t *testing.T) {
	type scMode int
	const (
		scNoOpinion scMode = iota
		scAnswers
		scErrors
		scNoSim // the scenario answers ErrNoSimulation
	)
	type pkMode int
	const (
		pkAnswers pkMode = iota
		pkNoSim
		pkErrors
		pkAbsent
		pkExempt // NoSimulation says why; same effect as absent at the gate
	)
	type realMode int
	const (
		realNil realMode = iota // nil Real: Compute only
		realAll
		realNone
		realReadOnly
	)
	type shMode int
	const (
		shNone     shMode = iota // neither
		shSimOnly                // the run has a Shadow, the spec declares none
		shSpecOnly               // the spec declares Shadow, the run has none
		shBoth
	)
	shNames := map[shMode]string{shNone: "shadow-none", shSimOnly: "shadow-sim", shSpecOnly: "shadow-spec", shBoth: "shadow-both"}
	scNames := map[scMode]string{scNoOpinion: "scenario-silent", scAnswers: "scenario-answers", scErrors: "scenario-errors", scNoSim: "scenario-nosim"}
	pkNames := map[pkMode]string{pkAnswers: "pack-answers", pkNoSim: "pack-nosim", pkErrors: "pack-errors", pkAbsent: "pack-absent", pkExempt: "pack-exempt"}
	realNames := map[realMode]string{realNil: "real-nil", realAll: "real-all", realNone: "real-none", realReadOnly: "real-read"}

	for _, class := range allClasses {
		for sc := scNoOpinion; sc <= scNoSim; sc++ {
			for pk := pkAnswers; pk <= pkExempt; pk++ {
				for rm := realNil; rm <= realReadOnly; rm++ {
					for sh := shNone; sh <= shBoth; sh++ {
						for _, late := range []bool{false, true} {
							name := fmt.Sprintf("%s/%s/%s/%s/%s/late=%v", class, scNames[sc], pkNames[pk], realNames[rm], shNames[sh], late)
							t.Run(name, func(t *testing.T) {
								var realRan int
								var simulateRan int
								spec := FuncSpec{Name: "f", Class: class,
									Handler: func(Call) (any, error) { realRan++; return "real", nil },
									Targets: func([]any) []string { return []string{"t"} }}
								if sh == shSpecOnly || sh == shBoth {
									spec.Shadow = "reads a fixture and leaves nothing behind"
								}
								switch pk {
								case pkAnswers:
									spec.Simulate = func(Call, *SimState) (any, error) { simulateRan++; return "pack", nil }
								case pkNoSim:
									spec.Simulate = func(Call, *SimState) (any, error) { simulateRan++; return nil, ErrNoSimulation }
								case pkErrors:
									spec.Simulate = func(Call, *SimState) (any, error) { simulateRan++; return nil, errors.New("pack failed") }
								case pkExempt:
									spec.NoSimulation = "a page is not something a pack can make up"
								}
								sim := &simulatorFunc{fn: func(Call, *SimState) (any, bool, error) {
									switch sc {
									case scAnswers:
										return "scenario", true, nil
									case scErrors:
										return nil, true, errors.New("scenario failed")
									case scNoSim:
										return nil, false, ErrNoSimulation
									}
									return nil, false, nil
								}}
								var real func(FuncSpec) bool
								switch rm {
								case realAll:
									real = func(FuncSpec) bool { return true }
								case realNone:
									real = func(FuncSpec) bool { return false }
								case realReadOnly:
									real = func(sp FuncSpec) bool { return sp.Class == Read }
								}
								st, err := NewSimState(nil)
								if err != nil {
									t.Fatal(err)
								}
								simCfg := &Simulation{Scenario: sim, State: st, Real: real}
								if sh == shSimOnly || sh == shBoth {
									simCfg.Shadow = &Shadow{Reach: func(string) bool { return true }}
								}
								cfg := GateConfig{Simulation: simCfg}

								s := New()
								ev := &simEvents{}
								s.SetOnEvent(ev.on)
								if late {
									s.SetGate(cfg)
									s.Func(spec)
								} else {
									s.Func(spec)
									s.SetGate(cfg)
								}
								logs, _, xerr := exec(s, `try { log("ok:" + f()) } catch (e) { log("err:" + e.message) }`)
								if xerr != nil {
									t.Fatalf("script: %v", xerr)
								}

								// The independent expectation.
								realAllowed := false
								shadowOK := (class == Read || class == External) && sh == shBoth
								switch rm {
								case realNil:
									// A Compute function that declares Simulate or NoSimulation
									// says its real run reaches out (ai spends money and sends
									// data), so the default no longer frees it.
									realAllowed = (class == Compute && pk == pkAbsent) || shadowOK
								case realAll:
									realAllowed = class == Compute || shadowOK
								case realReadOnly:
									realAllowed = class == Read && shadowOK
								}
								// A declared shadow call asks for real before the pack's Simulate.
								realFirst := realAllowed && class != Compute
								var wantLog, wantSource string
								var wantReal int
								switch {
								case sc == scAnswers:
									wantLog, wantSource = "ok:scenario", "scenario"
								case sc == scErrors:
									wantLog, wantSource = "err:f: scenario failed", "scenario"
								case realFirst:
									wantLog, wantSource, wantReal = "ok:real", "real", 1
								case pk == pkAnswers:
									wantLog, wantSource = "ok:pack", "pack"
								case pk == pkErrors:
									wantLog, wantSource = "err:f: pack failed", "pack"
								case realAllowed:
									wantLog, wantSource, wantReal = "ok:real", "real", 1
								default:
									wantLog, wantSource = "err:f is not available in this run, so it was not called. Do the task without it, or say plainly what you could not do.", "missing"
								}
								if realRan != wantReal {
									t.Fatalf("the real handler ran %d times, want %d (logs %q)", realRan, wantReal, logs)
								}
								if realRan > 0 && class != Read && class != Compute && class != External {
									t.Fatalf("class %s ran for real in a simulation", class)
								}
								if logs != wantLog {
									t.Errorf("logs = %q, want %q", logs, wantLog)
								}
								p := ev.payload("f")
								if p == nil || p["simulated"] != wantSource {
									t.Errorf("event simulated = %v, want %q", p["simulated"], wantSource)
								}
								if sc == scAnswers && simulateRan != 0 {
									t.Error("the pack's Simulate ran although the scenario answered")
								}
								if realFirst && simulateRan != 0 {
									t.Error("the pack's Simulate ran before the declared real read")
								}
							})
						}
					}
				}
			}
		}
	}
}

func simSandbox(t *testing.T, sim *Simulation, specs ...FuncSpec) *Sandbox {
	t.Helper()
	if sim.State == nil {
		sim.State, _ = NewSimState(nil)
	}
	s := New()
	for _, sp := range specs {
		s.Func(sp)
	}
	s.SetGate(GateConfig{Simulation: sim, Approvals: nil})
	return s
}

// What runs before the handler stage must stay in front of the simulator:
// otherwise a call the policy denies would still be answered, and a scenario
// could "approve" something no person was asked about.
func TestSimulatorIsNeverAskedBeforeValidateAndPolicy(t *testing.T) {
	var real int
	handler := func(Call) (any, error) { real++; return nil, nil }
	cases := []struct {
		name   string
		spec   FuncSpec
		policy Policy
		want   string
	}{
		{"validate error", FuncSpec{Name: "f", Class: Write, Handler: handler,
			Validate: func(Call) error { return errors.New("f: bad arguments") }}, nil, "f: bad arguments"},
		{"policy deny", FuncSpec{Name: "f", Class: Write, Handler: handler}, PolicyFunc(func(context.Context, Call) Decision { return Deny("no") }), "f: no"},
		{"approve without approvals", FuncSpec{Name: "f", Class: Write, Handler: handler}, PolicyFunc(func(context.Context, Call) Decision { return Approve("ask first") }), "f: ask first"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sim := &simulatorFunc{fn: func(Call, *SimState) (any, bool, error) { return "answered", true, nil }}
			s := simSandbox(t, &Simulation{Scenario: sim}, tc.spec)
			s.policy = tc.policy
			logs, _, err := exec(s, `try { f(); log("answered") } catch (e) { log(e.message) }`)
			if err != nil {
				t.Fatal(err)
			}
			if logs != tc.want {
				t.Errorf("logs = %q, want %q", logs, tc.want)
			}
			if sim.n != 0 {
				t.Errorf("the simulator was consulted %d times", sim.n)
			}
			if real != 0 {
				t.Error("a real handler ran")
			}
		})
	}
}

func TestSimulatorWaitsForTheApprovalAndIsAskedOnceAfterIt(t *testing.T) {
	sim := &simulatorFunc{fn: func(Call, *SimState) (any, bool, error) { return "done", true, nil }}
	st, _ := NewSimState(nil)
	s := New()
	s.Func(FuncSpec{Name: "f", Class: Write, Handler: func(Call) (any, error) { t.Error("real handler ran"); return nil, nil }})
	s.SetGate(GateConfig{Approvals: SuspendingApprovals(), Simulation: &Simulation{Scenario: sim, State: st}})
	s.policy = PolicyFunc(func(context.Context, Call) Decision { return Approve("check") })

	if _, _, err := exec(s, `f()`); !errors.As(err, new(*Suspension)) {
		t.Fatalf("want a suspension, got %v", err)
	}
	if sim.n != 0 {
		t.Fatalf("the simulator was asked %d times while the approval was pending", sim.n)
	}
	s.SetResolutions(map[int]Resolution{0: {Kind: "granted"}})
	logs, _, err := exec(s, `log(f())`)
	if err != nil || logs != "done" {
		t.Fatalf("logs %q err %v", logs, err)
	}
	if sim.n != 1 {
		t.Errorf("the simulator was asked %d times after the approval, want 1", sim.n)
	}

	// A denial is the person's answer: nothing is simulated.
	sim.n = 0
	s2 := New()
	s2.Func(FuncSpec{Name: "f", Class: Write, Handler: func(Call) (any, error) { return nil, nil }})
	s2.SetGate(GateConfig{Approvals: SuspendingApprovals(), Simulation: &Simulation{Scenario: sim, State: st}})
	s2.policy = PolicyFunc(func(context.Context, Call) Decision { return Approve("check") })
	s2.SetResolutions(map[int]Resolution{0: {Kind: "denied"}})
	logs, _, err = exec(s2, `try { f() } catch (e) { log("declined") }`)
	if err != nil || logs != "declined" || sim.n != 0 {
		t.Errorf("logs %q err %v asked %d", logs, err, sim.n)
	}
}

// The replay cache must stay in front of the simulator: a script re-run after
// an approval would otherwise advance a scenario's sequence a second time and
// make a Simulate mutate the SimState twice.
func TestSimulatedWriteIsReplayedFromTheCacheNotSimulatedTwice(t *testing.T) {
	st, _ := NewSimState(nil)
	var scenarioCalls int
	sim := &simulatorFunc{fn: func(c Call, st *SimState) (any, bool, error) {
		if c.Name != "w" {
			return nil, false, nil
		}
		scenarioCalls++
		return map[string]any{"id": fmt.Sprintf("R-%d", st.Next("invoice"))}, true, nil
	}}
	cache := NewMemoryCallCache()
	mk := func() *Sandbox {
		s := New()
		s.SetSession(Session{ID: "sess", Seq: 1})
		s.SetReplayCache(cache)
		s.Func(FuncSpec{Name: "w", Class: Write, Handler: func(Call) (any, error) { t.Error("real handler ran"); return nil, nil }})
		s.Func(FuncSpec{Name: "x", Class: Write, Simulate: func(Call, *SimState) (any, error) { return "x", nil },
			Handler: func(Call) (any, error) { t.Error("real handler ran"); return nil, nil }})
		s.SetGate(GateConfig{Approvals: SuspendingApprovals(), Simulation: &Simulation{Scenario: sim, State: st}})
		s.policy = PolicyFunc(func(_ context.Context, c Call) Decision {
			if c.Name == "x" {
				return Approve("check")
			}
			return Allow()
		})
		return s
	}
	script := `const r = w(); x(); log(r.id)`
	s := mk()
	if _, _, err := exec(s, script); !errors.As(err, new(*Suspension)) {
		t.Fatalf("want a suspension, got %v", err)
	}
	s = mk()
	s.SetResolutions(map[int]Resolution{1: {Kind: "granted"}})
	logs, _, err := exec(s, script)
	if err != nil || logs != "R-1" {
		t.Fatalf("logs %q err %v", logs, err)
	}
	if scenarioCalls != 1 {
		t.Errorf("the scenario answered %d times over two runs, want 1", scenarioCalls)
	}
	if n := len(st.Keys("")); n != 0 {
		t.Errorf("unexpected keys %v", st.Keys(""))
	}
	if got := st.Next("invoice"); got != 2 {
		t.Errorf("the counter advanced to %d, want exactly one earlier Next", got-1)
	}
}

// A scenario's error reaches the script as an error it can catch, like a
// handler's: the point of a scenario is to see how the agent copes.
func TestScenarioErrorIsCatchableInTheScript(t *testing.T) {
	sim := &simulatorFunc{fn: func(Call, *SimState) (any, bool, error) { return nil, true, errors.New("Kunde gesperrt") }}
	s := simSandbox(t, &Simulation{Scenario: sim}, FuncSpec{Name: "createInvoice", Class: Write, Handler: func(Call) (any, error) { return nil, nil }})
	logs, _, err := exec(s, `try { createInvoice() } catch (e) { log("caught " + e.message) }`)
	if err != nil || logs != "caught createInvoice: Kunde gesperrt" {
		t.Errorf("logs %q err %v", logs, err)
	}
}

// recordingObserver notes what obs.After was told.
type recordingObserver struct {
	after []string
}

func (r *recordingObserver) Before(context.Context, Call) (any, bool, error) { return nil, false, nil }
func (r *recordingObserver) After(_ context.Context, c Call, result any, err error) error {
	if err != nil {
		r.after = append(r.after, c.Name+" err: "+err.Error())
	} else {
		r.after = append(r.after, fmt.Sprintf("%s ok: %v", c.Name, result))
	}
	return nil
}

func TestGapIsAModelFacingCatchableRefusalRecordedAsAnError(t *testing.T) {
	obs := &recordingObserver{}
	cache := NewMemoryCallCache()
	var runs int
	mk := func() *Sandbox {
		s := New()
		s.SetSession(Session{ID: "sess", Seq: 1})
		s.SetReplayCache(cache)
		s.Func(FuncSpec{Name: "exec", Class: Irreversible, NoSimulation: "output depends on the machine",
			Handler: func(Call) (any, error) { runs++; return nil, nil }})
		st, _ := NewSimState(nil)
		s.SetGate(GateConfig{Observer: obs, Simulation: &Simulation{State: st}})
		return s
	}
	const want = "exec is not available in this run, so it was not called. Do the task without it, or say plainly what you could not do."
	script := `try { exec("ls") } catch (e) { log(e.message) }`
	logs, _, err := exec(mk(), script)
	if err != nil || logs != want {
		t.Fatalf("logs %q err %v", logs, err)
	}
	if strings.Contains(strings.ToLower(logs), "simulat") {
		t.Error("the gap text tells the model it is being simulated")
	}
	if len(obs.after) != 1 || !strings.HasPrefix(obs.after[0], "exec err: ") {
		t.Errorf("obs.After saw %v", obs.after)
	}
	// The re-run fails the same way, from the cache.
	logs, _, err = exec(mk(), script)
	if err != nil || logs != want {
		t.Errorf("re-run logs %q err %v", logs, err)
	}
	if runs != 0 {
		t.Error("a real handler ran")
	}
}

// obs.After must see simulated results too, or the replay cache would never
// learn them and a re-run would simulate again.
func TestObserverSeesTheSimulatedResult(t *testing.T) {
	obs := &recordingObserver{}
	s := New()
	s.Func(FuncSpec{Name: "f", Class: Read, Handler: func(Call) (any, error) { return "real", nil },
		Simulate: func(Call, *SimState) (any, error) { return "pack", nil }})
	st, _ := NewSimState(nil)
	s.SetGate(GateConfig{Observer: obs, Simulation: &Simulation{State: st}})
	if _, _, err := exec(s, `f()`); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(obs.after, []string{"f ok: pack"}) {
		t.Errorf("After saw %v", obs.after)
	}
}

// A simulated Write cannot be turned back into a real one by a later SetGate,
// by a function registered after the cut-off, or by a Real that says yes.
func TestSetGateCutsOffRealHandlersAndStaysCut(t *testing.T) {
	var ran int
	h := func(Call) (any, error) { ran++; return "real", nil }
	st, _ := NewSimState(nil)
	s := New()
	s.Func(FuncSpec{Name: "w", Class: Write, Handler: h})
	s.Func(FuncSpec{Name: "c", Class: Compute, Handler: h})
	s.SetGate(GateConfig{Simulation: &Simulation{State: st}})

	stubbed := func(name string) bool {
		_, err := s.specByName[name].Handler(Call{})
		return err != nil && strings.Contains(err.Error(), "not available in this run")
	}
	if !stubbed("w") {
		t.Error("the Write handler is still real after SetGate")
	}
	if stubbed("c") {
		t.Error("Real == nil must keep Compute real")
	}
	ran = 0

	s.Func(FuncSpec{Name: "late", Class: External, Handler: h})
	if !stubbed("late") {
		t.Error("a function bound after SetGate kept its real handler")
	}
	// Specs() hands out copies; they must not carry the real handler either.
	for _, sp := range s.Specs() {
		if sp.Class == Write || sp.Class == External {
			if _, err := sp.Handler(Call{}); err == nil {
				t.Errorf("Specs()[%s].Handler is real", sp.Name)
			}
		}
	}
	if ran != 0 {
		t.Errorf("a real handler ran %d times while probing", ran)
	}

	// A Real that says yes to everything still cannot free a Write.
	s2 := New()
	s2.Func(FuncSpec{Name: "w", Class: Write, Handler: h})
	s2.SetGate(GateConfig{Simulation: &Simulation{State: st, Real: func(FuncSpec) bool { return true }}})
	if _, err := s2.specByName["w"].Handler(Call{}); err == nil {
		t.Error("Real: always-true freed a Write handler")
	}
	if ran != 0 {
		t.Errorf("a real handler ran %d times", ran)
	}
}

func TestSimulatingSandboxCannotBeSwitchedBack(t *testing.T) {
	st, _ := NewSimState(nil)
	s := New()
	s.SetGate(GateConfig{Simulation: &Simulation{State: st}})
	mustPanic(t, "SetGate without a Simulation", func() { s.SetGate(GateConfig{}) })
	mustPanic(t, "SetGate with a nil-State Simulation", func() { New().SetGate(GateConfig{Simulation: &Simulation{}}) })
	// Setting it again, with a Simulation, is the builder's normal path.
	s.SetGate(GateConfig{Simulation: &Simulation{State: st}})
}

func mustPanic(t *testing.T, what string, f func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Errorf("%s did not panic", what)
		}
	}()
	f()
}

func TestSimulatedResultsAreHeldToTheSizeCap(t *testing.T) {
	sim := &simulatorFunc{fn: func(Call, *SimState) (any, bool, error) { return strings.Repeat("x", 4096), true, nil }}
	st, _ := NewSimState(nil)
	s := New()
	s.Func(FuncSpec{Name: "f", Class: Read, Handler: func(Call) (any, error) { return nil, nil }})
	s.SetGate(GateConfig{MaxResultBytes: 1024, Simulation: &Simulation{Scenario: sim, State: st}})
	logs, _, err := exec(s, `try { f() } catch (e) { log(e.message) }`)
	if err != nil || !strings.Contains(logs, "over the 1 KB one call may return") {
		t.Errorf("logs %q err %v", logs, err)
	}
}

// Production events keep their exact key set; "simulated" exists only when a
// Simulation is set, so a consumer written against today's events never sees a
// new key unless it ran a simulation.
func TestCallEventKeySetOnlyGrowsWithASimulation(t *testing.T) {
	keys := func(sim *Simulation) []string {
		s := New()
		s.Func(FuncSpec{Name: "f", Class: Compute, Handler: func(Call) (any, error) { return 1, nil }})
		ev := &simEvents{}
		s.SetOnEvent(ev.on)
		if sim != nil {
			s.SetGate(GateConfig{Simulation: sim})
		}
		exec(s, `f()`)
		var ks []string
		for k := range ev.payload("f") {
			ks = append(ks, k)
		}
		sort.Strings(ks)
		return ks
	}
	// line, col and sites came with call sites (Phase 2.3a): additive, and only
	// for a call made from a script.
	base := []string{"bytes", "cached", "class", "col", "error", "index", "line", "ms", "name", "seq", "sites", "targets", "verdict"}
	if got := keys(nil); !reflect.DeepEqual(got, base) {
		t.Errorf("real keys = %v, want %v", got, base)
	}
	st, _ := NewSimState(nil)
	want := append(append([]string{}, base...), "simulated")
	sort.Strings(want)
	if got := keys(&Simulation{State: st}); !reflect.DeepEqual(got, want) {
		t.Errorf("simulated keys = %v, want %v", got, want)
	}
}

// A call the gate refuses before the answer stage has no source to report.
func TestRefusedCallsReportNoSource(t *testing.T) {
	st, _ := NewSimState(nil)
	s := New()
	s.Func(FuncSpec{Name: "f", Class: Write, Handler: func(Call) (any, error) { return nil, nil }})
	s.SetGate(GateConfig{Simulation: &Simulation{State: st}})
	s.policy = PolicyFunc(func(context.Context, Call) Decision { return Deny("no") })
	ev := &simEvents{}
	s.SetOnEvent(ev.on)
	exec(s, `try { f() } catch (e) {}`)
	if p := ev.payload("f"); p == nil || p["simulated"] != "" || p["verdict"] != "deny" {
		t.Errorf("payload %v", p)
	}
}

func TestCallSimulatedGivesTheStateOnlyInASimulation(t *testing.T) {
	var seen []*SimState
	spec := FuncSpec{Name: "f", Class: Compute, Handler: func(Call) (any, error) { return 1, nil },
		Validate: func(c Call) error { seen = append(seen, c.Simulated()); return nil }}
	s := New()
	s.Func(spec)
	exec(s, `f()`)
	st, _ := NewSimState(nil)
	s.SetGate(GateConfig{Simulation: &Simulation{State: st}})
	exec(s, `f()`)
	if len(seen) != 2 || seen[0] != nil || seen[1] != st {
		t.Errorf("Simulated() = %v", seen)
	}
	if (Call{}).Simulated() != nil {
		t.Error("a Call built outside a sandbox must not be simulated")
	}
}

// createInvoice then getInvoice: two Simulate functions sharing the world.
func TestSimulateFunctionsShareTheState(t *testing.T) {
	create := FuncSpec{Name: "createInvoice", Class: Write, Handler: func(Call) (any, error) { return nil, errors.New("real") },
		Simulate: func(c Call, st *SimState) (any, error) {
			id := fmt.Sprintf("R-%d", st.Next("invoice"))
			if err := st.Put("invoice/"+id, map[string]any{"amount": c.Int(0, 0)}); err != nil {
				return nil, err
			}
			return map[string]any{"id": id}, nil
		}}
	get := FuncSpec{Name: "getInvoice", Class: Read, Handler: func(Call) (any, error) { return nil, errors.New("real") },
		Simulate: func(c Call, st *SimState) (any, error) {
			v, ok := st.Get("invoice/" + c.String(0))
			if !ok {
				return nil, errors.New("getInvoice: no such invoice")
			}
			return v, nil
		}}
	s := simSandbox(t, &Simulation{}, create, get)
	logs, _, err := exec(s, `const r = createInvoice(125); log(JSON.stringify(getInvoice(r.id)))`)
	if err != nil || logs != `{"amount":125}` {
		t.Errorf("logs %q err %v", logs, err)
	}
}

func TestSimulatePanicBecomesAScriptErrorNotAHostCrash(t *testing.T) {
	spec := FuncSpec{Name: "f", Class: Write, Handler: func(Call) (any, error) { return nil, nil },
		Simulate: func(Call, *SimState) (any, error) { panic("pack bug") }}
	s := simSandbox(t, &Simulation{}, spec)
	logs, _, err := exec(s, `try { f() } catch (e) { log(e.message) }`)
	if err != nil || !strings.Contains(logs, "internal error") {
		t.Errorf("logs %q err %v", logs, err)
	}
}

func TestSimStateNormalisesAndCopies(t *testing.T) {
	st, err := NewSimState(map[string]any{"a": 1, "b/x": map[string]any{"n": 2}})
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := st.Get("a"); v != float64(1) {
		t.Errorf("a = %#v, want float64(1): ints are normalised as the call cache does", v)
	}
	if err := st.Put("c", []int{1, 2}); err != nil {
		t.Fatal(err)
	}
	if v, _ := st.Get("c"); !reflect.DeepEqual(v, []any{float64(1), float64(2)}) {
		t.Errorf("c = %#v", v)
	}
	// A returned value is a copy: mutating it must not change the world.
	v, _ := st.Get("b/x")
	v.(map[string]any)["n"] = 99
	if again, _ := st.Get("b/x"); again.(map[string]any)["n"] != float64(2) {
		t.Error("Get returned a reference into the state")
	}
	if err := st.Put("bad", func() {}); err == nil {
		t.Error("Put accepted a value with no JSON form")
	}
	if _, ok := st.Get("bad"); ok {
		t.Error("a failed Put left a key behind")
	}
	if _, err := NewSimState(map[string]any{"bad": make(chan int)}); err == nil {
		t.Error("NewSimState accepted a value with no JSON form")
	}
	if got := st.Keys("b/"); !reflect.DeepEqual(got, []string{"b/x"}) {
		t.Errorf("Keys(b/) = %v", got)
	}
	st.Put("a2", 1)
	if got := st.Keys(""); !reflect.DeepEqual(got, []string{"a", "a2", "b/x", "c"}) {
		t.Errorf("Keys sorted = %v", got)
	}
	st.Delete("a2")
	if _, ok := st.Get("a2"); ok {
		t.Error("Delete left the key")
	}
	if st.Next("r") != 1 || st.Next("r") != 2 || st.Next("other") != 1 {
		t.Error("Next is not a per-counter 1, 2, 3 sequence")
	}
	snap := st.Snapshot()
	snap["a"] = []byte("999")
	if v, _ := st.Get("a"); v != float64(1) {
		t.Error("Snapshot shares memory with the state")
	}
	if len(snap) != 3 {
		t.Errorf("Snapshot has %d keys", len(snap))
	}
}

func TestSimStateIsRaceFree(t *testing.T) {
	st, _ := NewSimState(nil)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				st.Put(fmt.Sprintf("k%d", i), j)
				st.Get("k0")
				st.Next("c")
				st.Keys("k")
				st.Snapshot()
				st.Delete(fmt.Sprintf("k%d", (i+1)%8))
			}
		}(i)
	}
	wg.Wait()
	if got := st.Next("c"); got != 801 {
		t.Errorf("Next = %d, want 801 (no lost updates)", got)
	}
}

func TestSimulationGaps(t *testing.T) {
	sim := func(Call, *SimState) (any, error) { return nil, nil }
	specs := []FuncSpec{
		{Name: "compute", Class: Compute},
		{Name: "readOK", Class: Read, Simulate: sim},
		{Name: "writeExempt", Class: Write, NoSimulation: "the world's own data"},
		{Name: "neither", Class: External},
		{Name: "both", Class: Irreversible, Simulate: sim, NoSimulation: "contradiction"},
		{Name: "computeBoth", Class: Compute, Simulate: sim, NoSimulation: "ignored: Compute needs none"},
	}
	got := SimulationGaps(specs)
	if len(got) != 2 || !strings.HasPrefix(got[0], "neither") || !strings.HasPrefix(got[1], "both") {
		t.Errorf("gaps = %q", got)
	}
	if SimulationGaps(nil) != nil || SimulationGaps(specs[:3]) != nil {
		t.Error("no gap should give nil")
	}
}

// Real's default (nil) frees only a Compute function that makes no statement
// about simulation. One that declares Simulate or NoSimulation (ai: a paid
// model call that sends data out) runs for real only when Real names it.
func TestDeclaredComputeIsNotRealByDefault(t *testing.T) {
	for _, decl := range []string{"none", "NoSimulation", "Simulate"} {
		for _, real := range []string{"nil", "allows"} {
			var ran int
			spec := FuncSpec{Name: "ai", Class: Compute, Handler: func(Call) (any, error) { ran++; return "real", nil }}
			switch decl {
			case "NoSimulation":
				spec.NoSimulation = "a model call spends money and sends data out"
			case "Simulate":
				spec.Simulate = func(Call, *SimState) (any, error) { return nil, ErrNoSimulation }
			}
			sim := &Simulation{}
			if real == "allows" {
				sim.Real = func(sp FuncSpec) bool { return sp.Name == "ai" }
			}
			s := simSandbox(t, sim, spec)
			logs, _, err := exec(s, `try { log(ai()) } catch (e) { log("gap") }`)
			wantReal := decl == "none" || real == "allows"
			if err != nil || (logs == "real") != wantReal || (ran == 1) != wantReal {
				t.Errorf("decl=%s real=%s: logs %q ran %d err %v", decl, real, logs, ran, err)
			}
		}
	}
}

// The replay cache never stores a Sensitive Read, External or Compute call, so
// a re-run asks the scenario again; a Sensitive Write leaves only a marker and
// replays null. A Simulate of a Sensitive function must therefore be idempotent.
func TestSensitiveSimulatedCallsReplayAsTheCacheDoes(t *testing.T) {
	counts := map[string]int{}
	sim := &simulatorFunc{fn: func(c Call, _ *SimState) (any, bool, error) {
		counts[c.Name]++
		return fmt.Sprintf("%s-%d", c.Name, counts[c.Name]), true, nil
	}}
	st, _ := NewSimState(nil)
	cache := NewMemoryCallCache()
	mk := func() *Sandbox {
		s := New()
		s.SetSession(Session{ID: "sess", Seq: 1})
		s.SetReplayCache(cache)
		h := func(Call) (any, error) { t.Error("real handler ran"); return nil, nil }
		s.Func(FuncSpec{Name: "sr", Class: Read, Sensitive: true, Handler: h})
		s.Func(FuncSpec{Name: "sw", Class: Write, Sensitive: true, Handler: h})
		s.Func(FuncSpec{Name: "x", Class: Write, Simulate: func(Call, *SimState) (any, error) { return "x", nil }, Handler: h})
		s.SetGate(GateConfig{Approvals: SuspendingApprovals(), Simulation: &Simulation{Scenario: sim, State: st}})
		s.policy = PolicyFunc(func(_ context.Context, c Call) Decision {
			if c.Name == "x" {
				return Approve("check")
			}
			return Allow()
		})
		return s
	}
	script := `const a = sr(); const b = sw(); x(); log(a + "|" + b)`
	if _, _, err := exec(mk(), script); !errors.As(err, new(*Suspension)) {
		t.Fatalf("want a suspension, got %v", err)
	}
	s := mk()
	s.SetResolutions(map[int]Resolution{2: {Kind: "granted"}})
	logs, _, err := exec(s, script)
	if err != nil {
		t.Fatal(err)
	}
	if counts["sr"] != 2 || counts["sw"] != 1 {
		t.Errorf("scenario consulted sr=%d sw=%d, want 2 and 1", counts["sr"], counts["sw"])
	}
	if logs != "sr-2|undefined" {
		t.Errorf("logs %q, want the re-simulated Read and a Write replayed as nothing", logs)
	}
}
