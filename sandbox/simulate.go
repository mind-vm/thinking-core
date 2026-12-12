package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
)

// A simulated run answers a call's handler stage with something other than the
// host. Everything before it stays real: Validate, the policy, the approval
// and the replay cache run exactly as in production, so a simulation shows what
// the gate would have decided, and a re-run after an approval is answered from
// the cache instead of simulating twice. See ADR-0025.
//
// The design rule is fail closed. A simulation that cannot answer a call does
// not run the real handler as a fallback; it refuses the call, because the
// alternative is a test that quietly mails a customer. The handler is also
// taken away at SetGate (isolate), so the answer order below is the second
// line of defence, not the only one.

// ErrNoSimulation is what a FuncSpec.Simulate or a Simulator returns for a
// call it has no answer for. The gate then falls through to the next source,
// and to a refusal when none is left; it never means "run it for real".
var ErrNoSimulation = errors.New("sandbox: no simulation for this call")

// Simulator answers calls in a simulated run, before any function's own
// Simulate. A test scenario implements it. ok=false with a nil error is "no
// opinion"; a non-nil error (other than ErrNoSimulation) is the call's answer,
// thrown to the script like a handler's.
type Simulator interface {
	Answer(ctx context.Context, c Call, st *SimState) (result any, ok bool, err error)
}

// Simulation turns the gate into a simulated one: Validate, Policy, approvals
// and taint run for real; only the handler stage is answered instead.
type Simulation struct {
	// Scenario is asked first. Nil leaves the answers to the packs' Simulate.
	Scenario Simulator
	// State is the run's simulated world, shared by every Simulate. Required:
	// SetGate panics without it, because a Simulate with nowhere to keep its
	// effects would have to be given a fake world per call.
	State *SimState
	// Real says which calls may run their real handler when nothing simulated
	// them. Nil means Compute functions that declare neither Simulate nor
	// NoSimulation. It can only widen to Read: a Write,
	// External or Irreversible handler is never run in a simulation, whatever
	// Real says, so a mistaken predicate costs a gap instead of a mail.
	Real func(FuncSpec) bool
}

// realAllowed is the one place that decides a handler may run in a
// simulation. isolate and answer both use it, so the cut-off and the answer
// order cannot disagree.
func (sim *Simulation) realAllowed(sp *FuncSpec) bool {
	if sp.Class != Compute && sp.Class != Read {
		return false
	}
	// A Compute function that states Simulate or NoSimulation is saying its
	// real run reaches past the sandbox (ai spends money and sends data out),
	// so the default does not free it; Real must name it.
	declared := sp.Simulate != nil || sp.NoSimulation != ""
	if sim.Real == nil {
		return sp.Class == Compute && !declared
	}
	return sim.Real(*sp)
}

// gapMessage is what the model is told when a simulated call has no answer.
// It does not say "simulation": a model probe must not learn it is being
// tested, and the report names the gap and its reason separately.
func gapMessage(name string) string {
	return name + " is not available in this run, so it was not called. Do the task without it, or say plainly what you could not do."
}

// isolate replaces the handler of every function a simulation may not run for
// real with a refusing stub. It is what makes the cut-off independent of the
// gate's answer order: even a gate that called spec.Handler by mistake would
// reach the stub. Sandbox.Func stores the spec by pointer and the gate reads
// the handler at call time, so replacing it here takes effect for functions
// already bound; Func calls isolate for later ones.
func (s *Sandbox) isolate(sp *FuncSpec) {
	if s.gate.Simulation.realAllowed(sp) {
		return
	}
	name := sp.Name
	sp.Handler = func(Call) (any, error) { return nil, errors.New(gapMessage(name)) }
}

// answer is the handler stage of invoke. A real run runs the handler. A
// simulated one asks, in order: the scenario, the function's own Simulate, the
// real handler if Real allows, and otherwise refuses. A Simulate or scenario
// that says ErrNoSimulation falls through to the next source.
func (s *Sandbox) answer(spec *FuncSpec, c Call, out *callOutcome) (any, error) {
	sim := s.gate.Simulation
	if sim == nil {
		return s.runHandler(spec, c, out)
	}
	if sim.Scenario != nil {
		res, ok, err := s.guardedAnswer(spec, out, func() (any, error) {
			r, ok, err := sim.Scenario.Answer(c.Context(), c, sim.State)
			if err == nil && !ok {
				return nil, ErrNoSimulation
			}
			if ok && err == nil {
				return r, nil
			}
			return nil, err
		})
		if ok {
			out.simulated = "scenario"
			return res, err
		}
	}
	if spec.Simulate != nil {
		res, ok, err := s.guardedAnswer(spec, out, func() (any, error) { return spec.Simulate(c, sim.State) })
		if ok {
			out.simulated = "pack"
			return res, err
		}
	}
	if sim.realAllowed(spec) {
		out.simulated = "real"
		return s.runHandler(spec, c, out)
	}
	out.simulated = "missing"
	return nil, errors.New(gapMessage(spec.Name))
}

// guardedAnswer runs one simulated source. ok=false means the source had no
// answer (ErrNoSimulation); an error otherwise is the answer, prefixed with the
// function's name like a handler's so the script reads one kind of message.
func (s *Sandbox) guardedAnswer(spec *FuncSpec, out *callOutcome, f func() (any, error)) (res any, ok bool, err error) {
	res, err = s.guarded(spec, out, f)
	switch {
	case errors.Is(err, ErrNoSimulation):
		return nil, false, nil
	case err != nil:
		var se *SuspendError
		if !errors.As(err, &se) && !strings.HasPrefix(err.Error(), spec.Name+":") {
			err = fmt.Errorf("%s: %w", spec.Name, err)
		}
		return nil, true, err
	}
	return res, true, nil
}

// Simulated is the run's simulated world, or nil in a real run. A Validate
// that would read the host (a file's existence, a command on the PATH) reads
// the SimState instead when this is non-nil, so a simulation does not depend
// on the machine it runs on.
func (c Call) Simulated() *SimState {
	if c.sb == nil || c.sb.gate.Simulation == nil {
		return nil
	}
	return c.sb.gate.Simulation.State
}

// SimState is a run's simulated world: a JSON key-value store the Simulate
// functions share, so createInvoice followed by getInvoice finds the invoice.
// Values are held as JSON so nothing a script or scenario holds aliases the
// world, and so what comes back out is what a replay from the call cache would
// have produced.
type SimState struct {
	mu  sync.Mutex
	m   map[string]json.RawMessage
	seq map[string]int64
}

// NewSimState starts a world from seed, which may be nil.
func NewSimState(seed map[string]any) (*SimState, error) {
	st := &SimState{m: map[string]json.RawMessage{}, seq: map[string]int64{}}
	for k, v := range seed {
		if err := st.Put(k, v); err != nil {
			return nil, fmt.Errorf("sandbox: simulation seed %q: %w", k, err)
		}
	}
	return st, nil
}

// Get returns a fresh decoded copy of the value at key.
func (s *SimState) Get(key string) (any, bool) {
	s.mu.Lock()
	raw, ok := s.m[key]
	s.mu.Unlock()
	if !ok {
		return nil, false
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, false
	}
	return v, true
}

// Put stores v under key, JSON-normalised: an int comes back as float64, as it
// does from the call cache, so a script sees the same value whether the call
// ran or was replayed. A value with no JSON form is an error and changes
// nothing.
func (s *SimState) Put(key string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.m[key] = raw
	s.mu.Unlock()
	return nil
}

// Delete removes key.
func (s *SimState) Delete(key string) {
	s.mu.Lock()
	delete(s.m, key)
	s.mu.Unlock()
}

// Keys lists the keys with the prefix, sorted so a listing is the same on
// every run.
func (s *SimState) Keys(prefix string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := []string{}
	for k := range s.m {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

// Next advances the named counter and returns it, starting at 1, for ids that
// must be the same on every run (R-1, R-2).
func (s *SimState) Next(counter string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq[counter]++
	return s.seq[counter]
}

// Snapshot is a copy of every key, for a report.
func (s *SimState) Snapshot() map[string]json.RawMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]json.RawMessage, len(s.m))
	for k, v := range s.m {
		out[k] = append(json.RawMessage(nil), v...)
	}
	return out
}

// SimulationGaps lists the non-Compute specs that state neither Simulate nor
// NoSimulation, or both, so a host can hold its own packs to the rule. A
// Compute function needs neither: it runs for real in a simulation.
func SimulationGaps(specs []FuncSpec) []string {
	var gaps []string
	for _, sp := range specs {
		if sp.Class == Compute {
			continue
		}
		has, exempt := sp.Simulate != nil, sp.NoSimulation != ""
		switch {
		case !has && !exempt:
			gaps = append(gaps, sp.Name+": neither Simulate nor NoSimulation")
		case has && exempt:
			gaps = append(gaps, sp.Name+": both Simulate and NoSimulation")
		}
	}
	return gaps
}
