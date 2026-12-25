package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/mind-vm/thinking-core/workflow/flowstate"
	"github.com/mind-vm/thinking-core/workflow/mutant"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

const (
	// defaultMaxMutants bounds the counter-tests: scenarios times mutants is
	// the cost of a check, and an author who needs more than this has a
	// workflow too large to review in one proposal.
	defaultMaxMutants = 24

	// defaultCheckDeadline is below the job timeout a host runs the check
	// under, so the check ends itself with a reason instead of being killed
	// with none.
	defaultCheckDeadline = 8 * time.Minute
)

// Check outcomes.
const (
	CheckReady   = "ready"
	CheckBlocked = "blocked"
)

// Mutant outcomes.
const (
	MutantKilled   = "killed"
	MutantSurvived = "survived"
	MutantInvalid  = "invalid"
)

// Criterion is one acceptance criterion a person confirmed (K1, K2, ...).
type Criterion struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

// CheckInput is everything the check reads. Nothing here is a database row:
// the engine's job puts a stored proposal into it, and the CLI a directory,
// so both run the same judgment.
type CheckInput struct {
	Definition Definition
	// Agents are the pinned agent definitions, by the name the workflow calls
	// them, as for Simulate.
	Agents    map[string]Definition
	Policy    json.RawMessage
	Scenarios []*scenario.Scenario
	Criteria  []Criterion
	// MaxMutants caps the counter-tests; 0 is defaultMaxMutants.
	MaxMutants int
	// Deadline is the check's own time; 0 is defaultCheckDeadline.
	Deadline time.Duration

	// afterMutant is a test seam: it runs after each counter-test, so a test
	// can cancel the caller in the middle of the loop.
	afterMutant func()
	// genMutants replaces those of the language in tests, to hand the check copies
	// that cannot be built.
	genMutants func(code string, effects []string) []mutant.Mutant
}

// ScenarioCheck is one scenario's baseline against the draft.
type ScenarioCheck struct {
	Name     string   `json:"name"`
	Passed   bool     `json:"passed"`
	Criteria []string `json:"criteria,omitempty"`
	Detail   string   `json:"detail,omitempty"`
	// Story is the run told as a person reads it (stages, approvals,
	// effects, how it ended), kept with the check so a review does not rerun
	// anything to show it.
	Story string `json:"story,omitempty"`
}

// CriterionCheck says which passing scenarios stand for a criterion.
type CriterionCheck struct {
	ID        string   `json:"id"`
	Text      string   `json:"text"`
	Scenarios []string `json:"scenarios"`
	Covered   bool     `json:"covered"`
}

// MutantResult is one counter-test. It names what was changed and never shows
// code: a person reads the sentence, and an assistant that is told only that
// "the boundary of X is unchecked" has to write a scenario, not patch around
// the test.
type MutantResult struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	Label    string `json:"label"`
	Line     int    `json:"line"`
	Outcome  string `json:"outcome"`
	KilledBy string `json:"killed_by,omitempty"`
	Detail   string `json:"detail,omitempty"`
}

// ProposalCheck is the engine's own verdict on a draft. There is no override:
// the way out of a blocker is a scenario.
type ProposalCheck struct {
	Status      string                 `json:"status"`
	Blockers    []string               `json:"blockers"`
	Scenarios   []ScenarioCheck        `json:"scenarios"`
	Criteria    []CriterionCheck       `json:"criteria"`
	Obligations []flowstate.Obligation `json:"obligations"`
	// Coverage is what the baseline runs covered, for the diagram.
	Coverage flowstate.State `json:"coverage"`
	Mutants  []MutantResult  `json:"mutants"`
	// MutantsRun is false when a failing baseline made them pointless, so a
	// reader does not take an empty list for "nothing to find".
	MutantsRun bool `json:"mutants_run"`
	Capped     bool `json:"capped,omitempty"`
	TimedOut   bool `json:"timed_out,omitempty"`
}

// CheckProposal judges a draft by what the scenarios prove of it, in this
// order: every scenario passes (the baseline); every criterion has a passing
// scenario; every stage and every way out of a branch was exercised; and
// every deliberately wrong copy of the code is caught by some scenario. It has
// no database, like Simulate, so a CI job and the engine's worker give one
// answer. The error is for input that cannot be checked at all.
func CheckProposal(ctx context.Context, o Options, in CheckInput) (*ProposalCheck, error) {
	if in.Definition.Kind != KindWorkflow {
		return nil, invalidf("a proposal check is for a workflow; %s is an agent", in.Definition.ID)
	}
	if err := CheckDefinitionWith(o, in.Definition); err != nil {
		return nil, fmt.Errorf("%w: definition %s: %v", ErrInvalidDefinition, in.Definition.ID, err)
	}
	deadline := in.Deadline
	if deadline <= 0 {
		deadline = defaultCheckDeadline
	}
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()
	// timedOut tells the check's own deadline from the caller giving up: the
	// first is a verdict ("fewer scenarios or mutants"), the second an error.
	timedOut := func() bool { return parent.Err() == nil && ctx.Err() != nil }

	pc := &ProposalCheck{
		Blockers: []string{}, Scenarios: []ScenarioCheck{}, Criteria: []CriterionCheck{},
		Obligations: []flowstate.Obligation{}, Mutants: []MutantResult{},
	}
	block := func(format string, a ...any) { pc.Blockers = append(pc.Blockers, fmt.Sprintf(format, a...)) }
	finish := func() (*ProposalCheck, error) {
		if timedOut() {
			pc.TimedOut = true
			block("check exceeded its time; fewer scenarios or mutants")
		}
		pc.Status = CheckReady
		if len(pc.Blockers) > 0 {
			pc.Status = CheckBlocked
		}
		return redactProposalCheck(&o, pc)
	}
	if len(in.Scenarios) == 0 {
		block("there is no scenario: a draft is checked by what scenarios show of it")
		return finish()
	}

	if len(in.Criteria) == 0 {
		block("no acceptance criteria: a draft cannot be shown to do what was asked without them")
	}

	// 1. Baseline.
	var reports []*scenario.Report
	var active []*scenario.Scenario // the scenarios that check something
	passedBy := map[string]bool{}
	baselineOK := true
	for _, sc := range in.Scenarios {
		if err := parent.Err(); err != nil {
			return nil, err
		}
		// A scenario without an expect passes whatever the draft does, so it
		// would stand for a criterion and cover nodes while proving nothing.
		if sc.Expect == nil {
			pc.Scenarios = append(pc.Scenarios, ScenarioCheck{Name: sc.Name, Criteria: sc.Criteria, Detail: "no expect"})
			block("scenario %s checks nothing (no expect)", sc.Name)
			baselineOK = false
			continue
		}
		rep, err := Simulate(ctx, o, SimulationInput{Scenario: sc, Definition: in.Definition, Agents: in.Agents, Policy: in.Policy, Runs: 1})
		if err != nil {
			if timedOut() {
				return finish()
			}
			if parent.Err() != nil {
				return nil, parent.Err()
			}
			pc.Scenarios = append(pc.Scenarios, ScenarioCheck{Name: sc.Name, Criteria: sc.Criteria, Detail: err.Error()})
			block("scenario %s cannot run against the draft: %v", sc.Name, err)
			baselineOK = false
			continue
		}
		if len(rep.Runs) > 0 && !checksSomething(rep.Runs[0]) {
			pc.Scenarios = append(pc.Scenarios, ScenarioCheck{Name: sc.Name, Criteria: sc.Criteria, Detail: "no expect"})
			block("scenario %s checks nothing (no expect)", sc.Name)
			baselineOK = false
			continue
		}
		reports = append(reports, rep)
		active = append(active, sc)
		ok := rep.Summary.Passed == rep.Summary.Runs
		sck := ScenarioCheck{Name: sc.Name, Passed: ok, Criteria: sc.Criteria}
		if len(rep.Runs) > 0 {
			sck.Story = storyOf(rep.Runs[0])
		}
		if !ok {
			sck.Detail = failureOf(rep)
			baselineOK = false
			block("scenario %s fails against the draft: %s", sc.Name, sck.Detail)
		}
		passedBy[sc.Name] = ok
		pc.Scenarios = append(pc.Scenarios, sck)
	}

	// 2. Criteria.
	known := map[string]bool{}
	for _, c := range in.Criteria {
		known[c.ID] = true
		cc := CriterionCheck{ID: c.ID, Text: c.Text, Scenarios: []string{}}
		for _, sc := range in.Scenarios {
			if passedBy[sc.Name] && slices.Contains(sc.Criteria, c.ID) {
				cc.Scenarios = append(cc.Scenarios, sc.Name)
			}
		}
		cc.Covered = len(cc.Scenarios) > 0
		if !cc.Covered {
			block("criterion %s has no passing scenario", c.ID)
		}
		pc.Criteria = append(pc.Criteria, cc)
	}
	for _, sc := range in.Scenarios {
		for _, id := range sc.Criteria {
			if !known[id] {
				block("scenario %s names criterion %s, which the case does not have", sc.Name, id)
			}
		}
	}

	// 3. Coverage obligation.
	if len(reports) > 0 {
		g, err := DiagramOf(o, in.Definition, in.Agents)
		if err != nil {
			return nil, err
		}
		st, err := CoverageOf(o, in.Definition, in.Agents, reports)
		if err != nil {
			return nil, err
		}
		pc.Coverage = st
		pc.Obligations = flowstate.Obligations(g, st)
		for _, ob := range pc.Obligations {
			if ob.Kind == "stage" {
				block("stage '%s' is reached by no scenario", ob.Label)
			} else {
				block("the way %s is taken by no scenario", ob.Label)
			}
		}
	}

	// 4. Counter-tests. A draft whose own scenarios fail proves nothing by
	// surviving or dying a mutant, so they wait until the baseline is green.
	if !baselineOK {
		block("fix the failing scenarios first; counter-tests are not run")
		return finish()
	}
	pc.MutantsRun = true
	max := in.MaxMutants
	if max <= 0 {
		max = defaultMaxMutants
	}
	lang, err := languageOf(&o, in.Definition)
	if err != nil {
		return nil, err
	}
	gen := lang.Mutants
	if in.genMutants != nil {
		gen = in.genMutants
	}
	muts, capped := mutant.Cap(gen(in.Definition.Code, effectNames(o)), max)
	pc.Capped = capped
	in.Scenarios = active
	invalid := 0
	for _, m := range muts {
		if ctx.Err() != nil {
			break
		}
		res := runMutant(ctx, o, in, m)
		if ctx.Err() != nil {
			// A half-run mutant would read as survived or killed on no
			// evidence; the deadline is the verdict instead.
			break
		}
		pc.Mutants = append(pc.Mutants, res)
		switch res.Outcome {
		case MutantSurvived:
			block("%s: kein Szenario merkt es", m.Label)
		case MutantInvalid:
			invalid++
		}
		if in.afterMutant != nil {
			in.afterMutant()
		}
	}
	// A caller that gave up (CI's SIGTERM) gets an error, never a verdict:
	// counter-tests that did not run must not read as counter-tests that found
	// nothing.
	if err := parent.Err(); err != nil {
		return nil, err
	}
	if len(pc.Mutants) < len(muts) && !timedOut() {
		block("check stopped before all counter-tests ran")
	}
	// Approvals inside all()/race() thunks cannot be mutated by approve-true
	// (the workflow check refuses a thunk with no waiting call), so a script
	// whose only decisions sit there yields invalid copies only. That is a
	// known limit; it is reported, not passed as "every copy was caught".
	if len(muts) > 0 && invalid == len(muts) && len(pc.Mutants) == len(muts) {
		block("no counter-test could be built; the check cannot show the scenarios notice a change")
	}
	return finish()
}

// runMutant runs the scenarios in order against one wrong copy and stops at
// the first that notices.
func runMutant(ctx context.Context, o Options, in CheckInput, m mutant.Mutant) MutantResult {
	res := MutantResult{ID: m.ID, Kind: m.Kind, Label: m.Label, Line: m.Line}
	d := in.Definition
	d.Code = m.Code
	// Signals are read from the code, as publishing does; the original's list
	// would hide a mutant that stops waiting for one.
	d.Signals = nil
	if err := CheckDefinitionWith(o, d); err != nil {
		res.Outcome, res.Detail = MutantInvalid, "the copy is not a valid workflow"
		return res
	}
	for _, sc := range in.Scenarios {
		rep, err := Simulate(ctx, o, SimulationInput{Scenario: sc, Definition: d, Agents: in.Agents, Policy: in.Policy, Runs: 1})
		if err != nil {
			if ctx.Err() != nil {
				return res
			}
			// The copy cannot be run at all (a signal it no longer waits for,
			// say). It says nothing about the scenarios, so it neither kills
			// nor blocks.
			res.Outcome, res.Detail = MutantInvalid, "the copy cannot be simulated"
			return res
		}
		if rep.Summary.Passed != rep.Summary.Runs {
			res.Outcome, res.KilledBy = MutantKilled, sc.Name
			return res
		}
	}
	res.Outcome = MutantSurvived
	return res
}

func effectNames(o Options) []string {
	names := make([]string, 0, len(o.Effects))
	for n := range o.Effects {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// failureOf is the first thing a failing run says was wrong: the expectation
// that did not hold, or the run's own failure.
func failureOf(rep *scenario.Report) string {
	for _, r := range rep.Runs {
		if r.Passed() {
			continue
		}
		if r.Expect != nil {
			var parts []string
			for _, c := range r.Expect.Checks {
				if !c.Passed {
					parts = append(parts, strings.TrimSpace(c.Check+": "+c.Detail))
				}
			}
			if len(parts) > 0 {
				return strings.Join(parts, "; ")
			}
		}
		if r.Failure != "" {
			return r.Failure
		}
		return "the run ended " + r.Status
	}
	return "failed"
}

// redactProposalCheck passes the check through the host's Redactor. Its
// sentences quote scenario output (an expectation's detail), which the
// reports it came from were already redacted for; this is the last stop
// before it is stored or shown, for the same reason as redactReport.
func redactProposalCheck(o *Options, pc *ProposalCheck) (*ProposalCheck, error) {
	if o.Redactor == nil {
		return pc, nil
	}
	b, err := json.Marshal(pc)
	if err != nil {
		return nil, fmt.Errorf("workflow: proposal check: %w", err)
	}
	var out ProposalCheck
	if err := json.Unmarshal(o.Redactor.ApplyBytes(b), &out); err != nil {
		return nil, errors.New("workflow: proposal check could not be redacted and is withheld")
	}
	return &out, nil
}

// checksSomething says whether a run's expect holds a check of the author's
// own. The gaps check is added to every run, so an empty expect still has one
// and would pass for any draft.
func checksSomething(r scenario.Result) bool {
	if r.Expect == nil {
		return false
	}
	for _, c := range r.Expect.Checks {
		if c.Check != "gaps" {
			return true
		}
	}
	return false
}
