package workflow

import (
	"context"
	"fmt"

	"github.com/mind-vm/thinking-core/workflow/flowstate"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// CoverageOf is what the reports' runs covered of a workflow's diagram. The
// API and the CLI both call it, so the same simulations give the same picture
// in either place; the state names the code it belongs to by CodeHash.
func CoverageOf(o Options, d Definition, agents map[string]Definition, reports []*scenario.Report) (flowstate.State, error) {
	g, err := DiagramOf(o, d, agents)
	if err != nil {
		return flowstate.State{}, err
	}
	var runs []scenario.Result
	var names []string
	for _, r := range reports {
		for _, run := range r.Runs {
			runs = append(runs, run)
			names = append(names, r.Scenario)
		}
	}
	st := flowstate.Coverage(g, runs, names)
	st.CodeHash = CodeHash(d.Code)
	return st, nil
}

// SimulationCoverage is the coverage of one finished simulation, over the
// definition it ran against: the snapshot stored with it, never the newest
// version, because the call positions in its reports belong to that code.
// A simulation of an agent has no diagram and is refused as invalid; one that
// has not finished has no complete set of runs and is ErrState.
func (e *Engine) SimulationCoverage(ctx context.Context, tenantID, id string) (flowstate.State, error) {
	rec, err := e.Simulation(ctx, tenantID, id)
	if err != nil {
		return flowstate.State{}, err
	}
	var raw string
	if err := e.pool.QueryRow(ctx, `SELECT definition::text FROM simulations WHERE id = $1 AND tenant_id = $2`, id, tenantID).Scan(&raw); err != nil {
		return flowstate.State{}, err
	}
	doc, agents, err := readSnapshot(raw)
	if err != nil {
		return flowstate.State{}, fmt.Errorf("workflow: simulation %s has an unreadable definition: %w", id, err)
	}
	d := doc.definition()
	if d.Kind != KindWorkflow {
		return flowstate.State{}, invalidf("simulation %s ran an agent, not a workflow: there is no diagram to cover", id)
	}
	if rec.Status != SimDone || rec.Result == nil {
		return flowstate.State{}, fmt.Errorf("%w: simulation %s is %s, not done", ErrState, id, rec.Status)
	}
	return CoverageOf(e.opts, d, agents, []*scenario.Report{rec.Result})
}
