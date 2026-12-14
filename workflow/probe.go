package workflow

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/mind-vm/thinking-core/llm"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// maxProbeParallel bounds how many runs of one probe ask the model at once: a
// probe is a burst against one provider, and more than a handful is a rate
// limit rather than a faster answer.
const maxProbeParallel = 8

// Probe is what a model probe spends with. Both fields are required, and
// Options.LLM is never used instead: see SimulationInput.Probe.
type Probe struct {
	// Client is the real model. The engine puts its own meter in front of it,
	// so a caller hands over the bare provider client.
	Client llm.Client
	// MaxCostMicros caps what the whole probe may spend, over every run and
	// child, priced by the definitions' own pricing. Runs that start after it
	// is spent end in error instead of calling the model.
	MaxCostMicros int64
	// Parallel is how many runs ask the model at once; 0 is 1. The report's
	// order is by run number either way.
	Parallel int
}

// ErrProbeInput is the refusal of a probe that was not given what it needs to
// spend safely, or of a probe input the scenario cannot use.
var ErrProbeInput = errors.New("workflow: model probe")

// checkProbeInput is the rule that nothing spends by accident: a scenario that
// asks the real model runs only when the caller said so, explicitly, here.
func checkProbeInput(in SimulationInput) error {
	sc := in.Scenario
	if !sc.IsProbe() {
		if in.Probe != nil {
			return fmt.Errorf("%w: scenario %q is not a probe (it has no probe: block), so it asks no real model", ErrProbeInput, sc.Name)
		}
		return nil
	}
	p := in.Probe
	switch {
	case p == nil || p.Client == nil:
		return fmt.Errorf("%w: scenario %q asks the real model; Simulate runs it only with SimulationInput.Probe (a client and a cost cap), never on Options.LLM", ErrProbeInput, sc.Name)
	case p.MaxCostMicros <= 0:
		return fmt.Errorf("%w: a probe needs a cost cap (Probe.MaxCostMicros > 0)", ErrProbeInput)
	case p.Parallel < 0 || p.Parallel > maxProbeParallel:
		return fmt.Errorf("%w: parallel must be between 1 and %d", ErrProbeInput, maxProbeParallel)
	case in.Runs != 0 && in.Runs != sc.Probe.Runs:
		return fmt.Errorf("%w: the file asks for %d runs and the request for %d; the file is the threshold's one source", ErrProbeInput, sc.Probe.Runs, in.Runs)
	}
	return nil
}

// checkProbeDefinition is what needs the definition: a probe that would ask no
// model measures nothing, and one that asks an unpriced model cannot be metered.
func checkProbeDefinition(in SimulationInput) error {
	if in.Definition.Kind != KindWorkflow {
		return probePriced(in.Definition)
	}
	real := probedChildren(in)
	if len(real) == 0 {
		return fmt.Errorf("%w: this probe asks no model: every child of workflow %s is stubbed, scripted or has no definition; leave at least one agent unanswered under agents:, with its definition given", ErrProbeInput, in.Definition.ID)
	}
	for _, n := range real {
		if err := probePriced(in.Agents[n]); err != nil {
			return err
		}
	}
	return nil
}

// probePriced is requirePriced as input to fix: a usage error for the CLI, not
// a simulator failure.
func probePriced(d Definition) error {
	if err := requirePriced(d); err != nil {
		return fmt.Errorf("%w: %v", ErrProbeInput, err)
	}
	return nil
}

// CheckProbe is every refusal Simulate would make of a probe that needs no
// model: the input, the pricing, the packs and the agents. A caller with many
// probes (the CLI) runs it for all of them before the first spends anything,
// so a mistake in the last file does not cost the first ones' money.
func CheckProbe(o Options, in SimulationInput) error {
	if in.Scenario == nil || !in.Scenario.IsProbe() {
		return fmt.Errorf("%w: not a probe", ErrProbeInput)
	}
	if err := in.Scenario.Validate(); err != nil {
		return fmt.Errorf("workflow: scenario: %w", err)
	}
	if err := checkProbeInput(in); err != nil {
		return err
	}
	if wf := in.Definition.Kind == KindWorkflow; wf != in.Scenario.IsWorkflow() {
		return fmt.Errorf("%w: scenario %q runs a %s, but definition %s is a %s", ErrInvalidDefinition,
			in.Scenario.Name, kindName(in.Scenario.IsWorkflow()), in.Definition.ID, kindName(wf))
	}
	if err := checkPacks(o, in.Definition.Packs); err != nil {
		return err
	}
	for _, a := range in.Agents {
		if err := checkPacks(o, a.Packs); err != nil {
			return err
		}
	}
	if err := checkSimAgents(in.Scenario, in.Definition, in.Agents); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidDefinition, err)
	}
	return checkProbeDefinition(in)
}

// probedChildren are the declared children that run on the real model: they
// have a definition and the scenario gave them no answer of their own, the
// same rule shadowOwnModel applies at spawn time.
func probedChildren(in SimulationInput) []string {
	var out []string
	for n := range in.Definition.Agents {
		def, ok := in.Agents[n]
		if !ok || def.Kind == KindWorkflow {
			continue
		}
		if ans, answered := in.Scenario.Agents[n]; answered && (ans.Error != nil || ans.Returns != nil || len(ans.LLM) > 0 || ans.Sequence != nil) {
			continue
		}
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// simulateProbe runs the scenario Probe.Runs times on the real model and
// reports the verdict. Runs are independent, so they may overlap; each has its
// own meter and the probe's cap is shared.
func simulateProbe(ctx context.Context, o *Options, in SimulationInput) (*scenario.Report, error) {
	sc := in.Scenario
	budget := &probeBudget{max: in.Probe.MaxCostMicros}
	if m := sc.Probe.MaxCostMicros; m > 0 && m < budget.max {
		budget.max = m
	}
	results := make([]scenario.Result, sc.Probe.Runs)
	par := max(in.Probe.Parallel, 1)
	sem := make(chan struct{}, par)
	var wg sync.WaitGroup
	for i := range results {
		if err := ctx.Err(); err != nil {
			wg.Wait()
			return nil, err
		}
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() { <-sem; wg.Done() }()
			rm := newProbeRunMeter(in.Probe.Client, budget)
			run := in
			run.probeRun = &realModel{Client: rm.forDef(in.Definition), ClientFor: rm.forDef}
			res := simulateRun(ctx, o, run, i+1)
			res.Model.CostMicros = rm.total.Load()
			if err := rm.budgetErr(); err != nil && res.Status != scenario.StatusError {
				// Whatever the final status: a script that caught the refusal and
				// went on, or a workflow whose child failed on it, did not get an
				// answer from the model, so the run says nothing about it.
				res.Status, res.Failure = scenario.StatusError, fmt.Sprintf("the model could not be asked: %v", err)
			} else if err := rm.firstErr(); err != nil && (res.Status == scenario.StatusFailed || res.Status == scenario.StatusPaused) {
				// A refused or failed model call ends the run paused (a budget) or
				// failed (a provider), and the model caused neither. Counted as a miss it would blame the
				// prompt for an empty budget or a provider outage.
				res.Status, res.Failure = scenario.StatusError, fmt.Sprintf("the model could not be asked: %v", err)
			}
			results[i] = res
		}()
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	rep := scenario.NewProbeReport(sc.Name, scenario.DefinitionRef{
		ID: in.Definition.ID, Version: in.Definition.Version, Draft: len(sc.Definition) > 0,
	}, results, sc.Probe, probeModel(in))
	return redactReport(o, rep)
}

// probeModel names what was asked: the definition's model, or for a workflow
// the models of the children that ran for real.
func probeModel(in SimulationInput) string {
	if in.Definition.Kind != KindWorkflow {
		return in.Definition.Model
	}
	seen := map[string]bool{}
	var names []string
	for _, n := range probedChildren(in) {
		if m := in.Agents[n].Model; !seen[m] {
			seen[m] = true
			names = append(names, m)
		}
	}
	out := ""
	for i, m := range names {
		if i > 0 {
			out += ", "
		}
		out += m
	}
	return out
}

// probeReal is what a probe frees: Compute handlers that state no simulation
// of their own, and ai/aiJSON only when the engine built them and the sandbox
// runs on the real client. Read and
// External are never real here, whatever their pack declared, because a probe
// has no tenant and no hosts to read for real.
func probeReal(realModel bool, ownAI *atomic.Bool) func(sandbox.FuncSpec) bool {
	return func(sp sandbox.FuncSpec) bool {
		if sp.Class != sandbox.Compute {
			return false
		}
		if sp.Name == "ai" || sp.Name == "aiJSON" {
			// Only a sandbox whose model is the real client: freed on a scripted
			// child, ai() would spend that child's scripted replies.
			return realModel && ownAI != nil && ownAI.Load()
		}
		return simReal(sp)
	}
}

// probeBudget is the probe's cap, shared by every run.
type probeBudget struct {
	spent atomic.Int64
	max   int64
	// blind is set when a response carried no usage: the meter counts tokens,
	// so a provider that reports none would make every call free and the cap
	// would never hold.
	blind atomic.Bool
}

// probeRunMeter is one run's meters: a call is priced by the definition that
// makes it, and a definition's own cap (Limits.BudgetMicros) counts what this
// run spent on it, not what the probe did.
type probeRunMeter struct {
	inner  llm.Client
	budget *probeBudget
	total  atomic.Int64

	mu         sync.Mutex
	byDef      map[string]*atomic.Int64
	err        error
	budgetFail error
}

func newProbeRunMeter(c llm.Client, b *probeBudget) *probeRunMeter {
	return &probeRunMeter{inner: c, budget: b, byDef: map[string]*atomic.Int64{}}
}

func (r *probeRunMeter) forDef(def Definition) llm.Client {
	r.mu.Lock()
	spent := r.byDef[def.ID]
	if spent == nil {
		spent = &atomic.Int64{}
		r.byDef[def.ID] = spent
	}
	r.mu.Unlock()
	m := &probeMeter{Client: r.inner, run: r, cap: def.Limits.BudgetMicros, spent: spent, def: def.ID}
	m.pricing, m.pricingErr = parsePricing(def.Pricing)
	return m
}

func (r *probeRunMeter) note(err error) error {
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		r.mu.Lock()
		if r.err == nil {
			r.err = err
		}
		if r.budgetFail == nil && errors.Is(err, ErrBudgetExhausted) {
			r.budgetFail = err
		}
		r.mu.Unlock()
	}
	return err
}

func (r *probeRunMeter) budgetErr() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.budgetFail
}

func (r *probeRunMeter) firstErr() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err
}

// probeMeter refuses a call once the probe's cap or the definition's own is
// spent, and counts what each call cost. The check comes before the call and
// the record after it, so runs in flight can overshoot by their calls.
type probeMeter struct {
	llm.Client
	run        *probeRunMeter
	def        string
	pricing    Pricing
	pricingErr error
	cap        *int64
	spent      *atomic.Int64
}

func (m *probeMeter) check() error {
	if m.pricingErr != nil {
		return fmt.Errorf("%w: %v", ErrPricingUnreadable, m.pricingErr)
	}
	if m.pricing.InputMicrosPerMTok <= 0 && m.pricing.OutputMicrosPerMTok <= 0 {
		return fmt.Errorf("%w: definition %s has no pricing, and a run on the real model spends money", ErrBudgetExhausted, m.def)
	}
	if m.cap != nil && m.spent.Load() >= *m.cap {
		return fmt.Errorf("%w: this run has spent %d of the %d micros definition %s allows", ErrBudgetExhausted, m.spent.Load(), *m.cap, m.def)
	}
	if m.run.budget.blind.Load() {
		return fmt.Errorf("%w: the provider did not report usage, so the cap cannot hold", ErrBudgetExhausted)
	}
	if b := m.run.budget; b.spent.Load() >= b.max {
		return fmt.Errorf("%w: the probe has spent %d of its %d micros", ErrBudgetExhausted, b.spent.Load(), b.max)
	}
	return nil
}

func (m *probeMeter) record(r llm.CompletionResponse) error {
	c := m.pricing.cost(r.InputTokens, r.OutputTokens)
	m.spent.Add(c)
	m.run.total.Add(c)
	m.run.budget.spent.Add(c)
	if r.InputTokens == 0 && r.OutputTokens == 0 {
		m.run.budget.blind.Store(true)
		return m.run.note(fmt.Errorf("%w: the provider did not report usage, so the cap cannot hold", ErrBudgetExhausted))
	}
	return nil
}

func (m *probeMeter) Complete(ctx context.Context, req llm.CompletionRequest) (llm.CompletionResponse, error) {
	if err := m.check(); err != nil {
		return llm.CompletionResponse{}, m.run.note(err)
	}
	r, err := m.Client.Complete(ctx, req)
	if err != nil {
		return r, m.run.note(err)
	}
	return r, m.record(r)
}

func (m *probeMeter) Stream(ctx context.Context, req llm.CompletionRequest, onChunk func(string)) (llm.CompletionResponse, error) {
	if err := m.check(); err != nil {
		return llm.CompletionResponse{}, m.run.note(err)
	}
	r, err := m.Client.Stream(ctx, req, onChunk)
	if err != nil {
		return r, m.run.note(err)
	}
	return r, m.record(r)
}
