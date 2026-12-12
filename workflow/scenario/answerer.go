package scenario

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/mind-vm/thinking-core/sandbox"
)

// Answerer plays a scenario's side of one run: it answers function calls for
// the sandbox (as its Simulator) and hands the driver the approval and ask()
// answers a person would have given. One Answerer is one run; its counters are
// the run's, so the driver builds a fresh one per run.
//
// Every counter counts consultations, not script executions. A script that is
// re-run after an approval replays its earlier gated calls from the call cache
// and never reaches the Simulator, so counting executions would move a
// sequence forward on a replay and give the second call the first one's slot.
//
// It fails closed: a call it cannot answer (no entry, a sequence past its
// end, no `when` that matches) is ErrNoSimulation, never a guess and never a
// repeat of the last answer. A gap in the report is a finding; a repeated
// answer is a test that passes for the wrong reason.
type Answerer struct {
	s *Scenario

	mu        sync.Mutex
	funcCalls map[string]int // sequence position per function
	whenUsed  map[string][]bool
	seen      map[string]bool // functions consulted at all
	apprNext  map[string]int
	askNext   int
}

var _ sandbox.Simulator = (*Answerer)(nil)

// NewAnswerer starts a run's answers from s. The scenario is read, never
// changed, so one parsed Scenario can feed any number of runs.
func NewAnswerer(s *Scenario) *Answerer {
	return &Answerer{
		s:         s,
		funcCalls: map[string]int{},
		whenUsed:  map[string][]bool{},
		seen:      map[string]bool{},
		apprNext:  map[string]int{},
	}
}

// Answer implements sandbox.Simulator.
func (a *Answerer) Answer(_ context.Context, c sandbox.Call, _ *sandbox.SimState) (any, bool, error) {
	fa, ok := a.s.Functions[c.Name]
	if !ok {
		return nil, false, ErrNoSimulation
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.seen[c.Name] = true

	switch {
	case fa.Sequence != nil:
		i := a.funcCalls[c.Name]
		if i >= len(fa.Sequence) {
			// No wrap-around and no repeat of the last entry: a third
			// createInvoice that the scenario never expected must show as a gap.
			return nil, false, ErrNoSimulation
		}
		a.funcCalls[c.Name] = i + 1
		return resolve(fa.Sequence[i])
	case fa.When != nil:
		used := a.whenUsed[c.Name]
		if used == nil {
			used = make([]bool, len(fa.When))
			a.whenUsed[c.Name] = used
		}
		for i, w := range fa.When {
			if argsSubset(w.Args, c.Args) {
				used[i] = true
				return resolve(w.Answer)
			}
		}
		return nil, false, ErrNoSimulation
	default:
		return resolve(fa.Answer)
	}
}

// ErrNoSimulation is sandbox.ErrNoSimulation, so a caller holding only this
// package can compare against it.
var ErrNoSimulation = sandbox.ErrNoSimulation

func resolve(ans Answer) (any, bool, error) {
	if ans.Error != nil {
		return nil, true, errors.New(*ans.Error)
	}
	if ans.Returns == nil {
		// Validate refuses an answer with neither; reaching here means a
		// Scenario built by hand. Say so rather than answer nil.
		return nil, false, ErrNoSimulation
	}
	var v any
	if err := json.Unmarshal(ans.Returns, &v); err != nil {
		return nil, true, fmt.Errorf("scenario answer is not JSON: %w", err)
	}
	return v, true, nil
}

// argsSubset is the positional rule Evaluate uses for calls: each wanted
// argument must be a JSON subset of the same-position actual one, and extra
// actual arguments are fine.
func argsSubset(want []json.RawMessage, got []any) bool {
	if len(want) > len(got) {
		return false
	}
	for i := range want {
		raw, err := json.Marshal(got[i])
		if err != nil || !jsonSubset(want[i], raw) {
			return false
		}
	}
	return true
}

// NextApproval is the answer for the next approval request of fn. A single
// answer (the scalar form) applies to every request; a list is consumed one
// per request and is missing once spent, so the run waits instead of
// approving a call the scenario never planned for.
func (a *Answerer) NextApproval(fn string) (ApprovalAnswer, bool) {
	aa, ok := a.s.Answers.Approvals[fn]
	if !ok || len(aa.Each) == 0 {
		return ApprovalAnswer{}, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if aa.Repeat {
		a.apprNext[fn]++
		return aa.Each[0], true
	}
	i := a.apprNext[fn]
	if i >= len(aa.Each) {
		return ApprovalAnswer{}, false
	}
	a.apprNext[fn] = i + 1
	return aa.Each[i], true
}

// NextAsk is the answer for an ask(question). Answers are consumed in file
// order and only the next one is offered: when its match is not in the
// question, nothing is consumed and the answer is missing. Skipping ahead to a
// later entry that fits would let a reordered script pass with the answers
// attached to the wrong questions.
func (a *Answerer) NextAsk(question string) (json.RawMessage, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.askNext >= len(a.s.Answers.Ask) {
		return nil, false
	}
	next := a.s.Answers.Ask[a.askNext]
	if next.Match != "" && !strings.Contains(question, next.Match) {
		return nil, false
	}
	a.askNext++
	return next.Answer, true
}

// Unused lists the scenario's answers the run never consumed, sorted, as
// field paths. It is information for the report and never fails a run: a
// scenario may legitimately cover a branch the model did not take.
func (a *Answerer) Unused() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := []string{}
	for name, fa := range a.s.Functions {
		p := "functions." + name
		switch {
		case !a.seen[name]:
			out = append(out, p)
		case fa.Sequence != nil:
			for i := a.funcCalls[name]; i < len(fa.Sequence); i++ {
				out = append(out, fmt.Sprintf("%s.sequence[%d]", p, i))
			}
		case fa.When != nil:
			for i := range fa.When {
				if used := a.whenUsed[name]; i >= len(used) || !used[i] {
					out = append(out, fmt.Sprintf("%s.when[%d]", p, i))
				}
			}
		}
	}
	for fn, aa := range a.s.Answers.Approvals {
		p := "answers.approvals." + fn
		if aa.Repeat {
			if a.apprNext[fn] == 0 {
				out = append(out, p)
			}
			continue
		}
		for i := a.apprNext[fn]; i < len(aa.Each); i++ {
			out = append(out, fmt.Sprintf("%s[%d]", p, i))
		}
	}
	for i := a.askNext; i < len(a.s.Answers.Ask); i++ {
		out = append(out, fmt.Sprintf("answers.ask[%d]", i))
	}
	sort.Strings(out)
	return out
}
