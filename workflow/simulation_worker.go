package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"

	"github.com/mind-vm/thinking-core/llm"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// simulationChannel is notified once, in the transaction that finishes a
// simulation, so a reader waiting on it need not poll.
const simulationChannel = "workflow_simulations"

// simulationWorker runs one run of one simulation. It is the only place a
// simulation executes: the API process only inserts jobs, because it has no
// model client and is not meant to hold a worker's memory.
type simulationWorker struct {
	river.WorkerDefaults[SimulationRunArgs]
	e *Engine
}

// NextRetry is short and linear. River's default (attempt^4 seconds) is for
// transient trouble with a shared service; here a retry only repeats work in
// memory, and the person who asked is waiting for the answer.
func (w *simulationWorker) NextRetry(job *river.Job[SimulationRunArgs]) time.Time {
	return time.Now().Add(time.Duration(job.Attempt) * time.Second)
}

func (w *simulationWorker) Work(ctx context.Context, job *river.Job[SimulationRunArgs]) error {
	e, args := w.e, job.Args
	var scJSON, defJSON, polJSON, kind, tenant string
	var srcJSON *string
	var hosts []string
	var runs int
	var passRequired *int
	err := e.pool.QueryRow(ctx,
		`SELECT scenario::text, definition::text, policy::text, runs, kind, sources::text, hosts, tenant_id::text, pass_required
		 FROM simulations WHERE id = $1`, args.SimulationID).
		Scan(&scJSON, &defJSON, &polJSON, &runs, &kind, &srcJSON, &hosts, &tenant, &passRequired)
	if errors.Is(err, pgx.ErrNoRows) {
		// The tenant (and with it the simulation) was deleted: nothing will
		// ever read this run.
		return river.JobCancel(fmt.Errorf("simulation %s no longer exists", args.SimulationID))
	}
	if err != nil {
		return err
	}

	var exists bool
	if err := e.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM simulation_runs WHERE simulation_id = $1 AND run = $2)`,
		args.SimulationID, args.Run).Scan(&exists); err != nil {
		return err
	}
	if exists {
		// A retry of a job whose result was stored but whose completion was
		// not, or a duplicate: finish what is left (nothing, normally).
		return e.storeSimulationRun(ctx, job, nil)
	}

	if _, err := e.pool.Exec(ctx,
		`UPDATE simulations SET status = 'running', started_at = now() WHERE id = $1 AND status = 'queued'`, args.SimulationID); err != nil {
		return err
	}

	var res scenario.Result
	switch kind {
	case "replay":
		var sources []replaySource
		if srcJSON != nil {
			if err := json.Unmarshal([]byte(*srcJSON), &sources); err != nil {
				return e.failSimulationRun(ctx, job, fmt.Errorf("stored sources: %w", err))
			}
		}
		res, err = e.replayJob(ctx, args, scJSON, defJSON, polJSON, tenant, sources)
	case "shadow":
		var sources []shadowSource
		if srcJSON != nil {
			if err := json.Unmarshal([]byte(*srcJSON), &sources); err != nil {
				err = fmt.Errorf("stored sources: %w", err)
				return e.failSimulationRun(ctx, job, err)
			}
		}
		res, err = e.shadowJob(ctx, args, scJSON, defJSON, polJSON, tenant, hosts, sources)
	default:
		if passRequired != nil {
			res, err = e.probeJob(ctx, args, scJSON, defJSON, polJSON, tenant)
		} else {
			res, err = e.simulateJob(ctx, args, scJSON, defJSON, polJSON)
		}
	}
	if err == nil && ctx.Err() != nil {
		// The job was cancelled (shutdown) and the run with it: what it
		// reports is "stopped", which is not what the scenario does. Hand the
		// job back instead of storing that as the answer.
		err = ctx.Err()
	}
	if err != nil {
		if ctx.Err() != nil || job.Attempt < job.MaxAttempts {
			return err
		}
		// The last attempt. Failing the job would leave the simulation
		// queued forever; an error run says what happened and lets the
		// simulation finish, like giving up on an agent does.
		res = scenario.Result{Run: args.Run, Status: scenario.StatusError, Failure: fmt.Sprintf("the run could not be carried out: %v", err)}
		e.log.Error("workflow: simulation run failed and will not be retried", "simulation", args.SimulationID, "run", args.Run, "error", err)
	}
	return e.storeSimulationRun(ctx, job, &res)
}

// failSimulationRun is the give-up path for a run that cannot even be set up.
func (e *Engine) failSimulationRun(ctx context.Context, job *river.Job[SimulationRunArgs], err error) error {
	if ctx.Err() != nil || job.Attempt < job.MaxAttempts {
		return err
	}
	res := scenario.Result{Run: job.Args.Run, Status: scenario.StatusError, Failure: fmt.Sprintf("the run could not be carried out: %v", err)}
	return e.storeSimulationRun(ctx, job, &res)
}

// shadowJob runs one run of a shadow run: the stored scenario with the
// instance it replays, on the real model through the shadow meter. Like
// simulateJob a panic costs one run.
func (e *Engine) shadowJob(ctx context.Context, args SimulationRunArgs, scJSON, defJSON, polJSON, tenant string, hosts []string, sources []shadowSource) (res scenario.Result, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	if e.hooks.beforeSimulate != nil {
		e.hooks.beforeSimulate(args.SimulationID, args.Run)
	}
	if e.opts.LLM == nil {
		return res, errors.New("this engine has no model client (Options.LLM), which a shadow run needs")
	}
	sc, err := scenario.Parse([]byte(scJSON))
	if err != nil {
		return res, fmt.Errorf("stored scenario: %w", err)
	}
	doc, agents, err := readSnapshot(defJSON)
	if err != nil {
		return res, fmt.Errorf("stored definition: %w", err)
	}
	if _, err := parseTenantPolicy(json.RawMessage(polJSON)); err != nil {
		return res, err
	}
	sr := &shadowRun{TenantID: tenant, Hosts: hosts}
	var src *shadowSource
	if len(sources) > 0 {
		if args.Run < 1 || args.Run > len(sources) {
			return res, fmt.Errorf("run %d has no source (%d stored)", args.Run, len(sources))
		}
		src = &sources[args.Run-1]
		if sc, err = shadowRunScenario(sc, *src); err != nil {
			return res, err
		}
		sr.Start = src.CreatedAt
	}
	var total atomic.Int64
	meterFor := func(def Definition) llm.Client {
		return e.newRealMeter(meterShadow, tenant, args.SimulationID, def, e.opts.LLM, &total)
	}
	def := doc.definition()
	sr.Client, sr.ClientFor = meterFor(def), meterFor

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go e.watchShadow(ctx, args.SimulationID, cancel)

	o := withSimDefaults(e.opts)
	in := SimulationInput{Scenario: sc, Definition: def, Policy: json.RawMessage(polJSON), Agents: agents, shadowRun: sr}
	res = simulateRun(ctx, o, in, args.Run)
	if src != nil {
		res.Source = &scenario.SourceRef{InstanceID: src.InstanceID, Version: src.Version, CreatedAt: src.CreatedAt}
	}
	res.Model.CostMicros = total.Load()

	rep, err := redactReport(o, scenario.NewReport(sc.Name, scenario.DefinitionRef{}, []scenario.Result{res}))
	if err != nil {
		return res, err
	}
	out := rep.Runs[0]
	if src != nil && src.Real != nil {
		// After redaction on both sides: the real side was stored redacted, so
		// comparing it with an unredacted result would report a difference the
		// redactor made.
		d := scenario.Diff(*src.Real, out)
		out.Diff = &d
	}
	return out, nil
}

// probeJob runs one run of a model probe: the stored scenario on the real model
// through the probe meter, with no Shadow, so no Read or External is ever real.
// It ends a run in error, not in a miss, whenever the model could not be asked
// (the budget, a provider failure, a provider that reports no usage): a miss
// would blame the prompt for an empty ledger. This is the rule simulateProbe
// applies offline, and the two must agree.
func (e *Engine) probeJob(ctx context.Context, args SimulationRunArgs, scJSON, defJSON, polJSON, tenant string) (res scenario.Result, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	if e.hooks.beforeSimulate != nil {
		e.hooks.beforeSimulate(args.SimulationID, args.Run)
	}
	if e.opts.LLM == nil {
		return res, errors.New("this engine has no model client (Options.LLM), which a model probe needs")
	}
	sc, err := scenario.Parse([]byte(scJSON))
	if err != nil {
		return res, fmt.Errorf("stored scenario: %w", err)
	}
	doc, agents, err := readSnapshot(defJSON)
	if err != nil {
		return res, fmt.Errorf("stored definition: %w", err)
	}
	if _, err := parseTenantPolicy(json.RawMessage(polJSON)); err != nil {
		return res, err
	}
	var total atomic.Int64
	var blind atomic.Bool
	notes := newProbeRunMeter(nil, nil)
	meterFor := func(def Definition) llm.Client {
		m := e.newRealMeter(meterProbe, tenant, args.SimulationID, def, e.opts.LLM, &total)
		m.notes, m.blind = notes, &blind
		if sc.Probe != nil && sc.Probe.MaxCostMicros > 0 {
			m.probeMax = &sc.Probe.MaxCostMicros
		}
		return m
	}
	def := doc.definition()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go e.watchShadow(ctx, args.SimulationID, cancel)

	o := withSimDefaults(e.opts)
	in := SimulationInput{Scenario: sc, Definition: def, Policy: json.RawMessage(polJSON), Agents: agents,
		probeRun: &realModel{Client: meterFor(def), ClientFor: meterFor}}
	res = simulateRun(ctx, o, in, args.Run)
	res.Model.CostMicros = total.Load()
	if err := notes.budgetErr(); err != nil && res.Status != scenario.StatusError {
		res.Status, res.Failure = scenario.StatusError, fmt.Sprintf("the model could not be asked: %v", err)
	} else if err := notes.firstErr(); err != nil && (res.Status == scenario.StatusFailed || res.Status == scenario.StatusPaused) {
		res.Status, res.Failure = scenario.StatusError, fmt.Sprintf("the model could not be asked: %v", err)
	}

	rep, err := redactReport(o, scenario.NewReport(sc.Name, scenario.DefinitionRef{}, []scenario.Result{res}))
	if err != nil {
		return res, err
	}
	return rep.Runs[0], nil
}

// simulateJob runs the stored scenario once. A panic is an error, not a dead
// worker: a pack's Build or a Simulate that panics must cost one run.
func (e *Engine) simulateJob(ctx context.Context, args SimulationRunArgs, scJSON, defJSON, polJSON string) (res scenario.Result, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	if e.hooks.beforeSimulate != nil {
		e.hooks.beforeSimulate(args.SimulationID, args.Run)
	}
	sc, err := scenario.Parse([]byte(scJSON))
	if err != nil {
		return res, fmt.Errorf("stored scenario: %w", err)
	}
	doc, agents, err := readSnapshot(defJSON)
	if err != nil {
		return res, fmt.Errorf("stored definition: %w", err)
	}
	if _, err := parseTenantPolicy(json.RawMessage(polJSON)); err != nil {
		return res, err
	}
	o := withSimDefaults(e.opts)
	in := SimulationInput{Scenario: sc, Definition: doc.definition(), Policy: json.RawMessage(polJSON), Agents: agents}
	res = simulateRun(ctx, o, in, args.Run)

	// As Simulate does, and per run: the report leaves through here.
	rep, err := redactReport(o, scenario.NewReport(sc.Name, scenario.DefinitionRef{}, []scenario.Result{res}))
	if err != nil {
		return res, err
	}
	return rep.Runs[0], nil
}

// storeSimulationRun records a run (res nil: only look at the totals),
// completes the job and, when the last run is in, finishes the simulation, all
// in one transaction. The simulation row is locked first: two jobs finishing
// together serialise there, so exactly one of them sees the full count and
// marks it done, and exactly one notifies.
func (e *Engine) storeSimulationRun(ctx context.Context, job *river.Job[SimulationRunArgs], res *scenario.Result) error {
	// Its own context: the job's may be the thing that ran out, and a
	// finished run is worth the few milliseconds to write.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // a committed tx makes this a no-op

	id := job.Args.SimulationID
	var runs int
	var status string
	if err := tx.QueryRow(ctx, `SELECT runs, status FROM simulations WHERE id = $1 FOR UPDATE`, id).Scan(&runs, &status); err != nil {
		return err
	}
	if res != nil {
		raw, err := json.Marshal(res)
		if err != nil {
			return err
		}
		// The key makes a repeated run a no-op, so a rescued job cannot
		// count twice.
		tag, err := tx.Exec(ctx,
			`INSERT INTO simulation_runs (simulation_id, run, passed, report) VALUES ($1, $2, $3, $4::json)
			 ON CONFLICT DO NOTHING`, id, job.Args.Run, res.Passed(), string(raw))
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 1 && res.Status == scenario.StatusError {
			if _, err := tx.Exec(ctx, `UPDATE simulations SET failure = coalesce(failure, $2) WHERE id = $1`, id, res.Failure); err != nil {
				return err
			}
		}
	}
	var finished, passed int
	if err := tx.QueryRow(ctx,
		`SELECT count(*), count(*) FILTER (WHERE passed) FROM simulation_runs WHERE simulation_id = $1`, id).Scan(&finished, &passed); err != nil {
		return err
	}
	if finished >= runs && (status == SimQueued || status == SimRunning) {
		if _, err := tx.Exec(ctx,
			`UPDATE simulations SET status = 'done', passed = $2, finished_at = now(),
			        started_at = coalesce(started_at, now()) WHERE id = $1`, id, passed); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT pg_notify($1, $2)`, simulationChannel, id); err != nil {
			return err
		}
	}
	if _, err := river.JobCompleteTx[*riverpgxv5.Driver](ctx, tx, job); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
