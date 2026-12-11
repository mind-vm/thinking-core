package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
)

// phaseWorker advances one agent by up to MaxPhasesPerJob phases per job.
type phaseWorker struct {
	river.WorkerDefaults[PhaseArgs]
	e *Engine
}

// pendingResume is agents.pending_resume: the answer to the suspension the
// agent waits at, written by whoever decided (the engine's Decide and Answer,
// or the commit of a sleep that was already over) and consumed by the next phase.
type pendingResume struct {
	Call   sandbox.CallRef      `json:"call"`
	Kind   agentloop.ResumeKind `json:"kind"`
	Value  json.RawMessage      `json:"value,omitempty"`
	Reason string               `json:"reason,omitempty"`
}

func (p pendingResume) resume() *agentloop.Resume {
	return &agentloop.Resume{Call: p.Call, Kind: p.Kind, Value: p.Value, Reason: p.Reason}
}

func (w *phaseWorker) Work(ctx context.Context, job *river.Job[PhaseArgs]) error {
	// The slot comes before the registration: a job that is turned away
	// never ran, so a kill has nothing to cancel and the registry must not
	// say it is in flight.
	out, err := w.e.acquire(ctx, job.Args.AgentID, job.ID)
	if err != nil {
		return err
	}
	if out == leaseFull {
		return w.e.snooze()
	}
	defer w.e.release(job.Args.AgentID, job.ID)

	// Registered for the whole job: a hard kill reaches the phase through
	// this context, wherever in the job it is.
	ctx, end := w.e.runs.begin(ctx, job.Args.AgentID)
	defer end()
	return w.e.work(ctx, job)
}

type phaseOutcome int

const (
	// outContinue: the phase committed and the job may run another.
	outContinue phaseOutcome = iota + 1
	// outFinished: the job is done and has been completed (or there is no
	// River job to complete).
	outFinished
	// outFenced: someone else changed the agent; nothing was written.
	outFenced
	// outRetry, outSnooze, outStop: the phase was dropped; see classify.
	outRetry
	outSnooze
	outStop
)

// maxFences bounds how often one job reloads an agent that keeps changing
// under it before it gives the agent back to the queue.
const maxFences = 3

func (e *Engine) work(ctx context.Context, job *river.Job[PhaseArgs]) error {
	start := time.Now()
	fences := 0
	for phases := 0; ; phases++ {
		if phases > 0 && time.Since(start) >= e.opts.PhaseWindow {
			// A phase started inside the window can still run a whole
			// PhaseTimeout, so a job is bounded by PhaseWindow + PhaseTimeout
			// only if no phase starts after the window; New checks JobTimeout
			// against that sum.
			return e.finishJob(ctx, job, job.Args.AgentID)
		}
		more := phases+1 < e.opts.MaxPhasesPerJob && time.Since(start) < e.opts.PhaseWindow && fences < maxFences
		out, err := e.runPhase(ctx, job, job.Args.AgentID, more)
		switch out {
		case outContinue:
		case outFenced:
			fences++
			if fences > maxFences {
				// Give the agent back instead of chasing it.
				return e.finishJob(ctx, job, job.Args.AgentID)
			}
		case outFinished:
			return err
		case outStop:
			return nil
		case outSnooze:
			return river.JobSnooze(0)
		default:
			if job != nil && job.Attempt >= job.MaxAttempts {
				// River discards the job after this return and nothing
				// else queues one, so an agent left running would be
				// stranded without a word.
				return e.giveUp(ctx, job, job.Args.AgentID, err)
			}
			return err
		}
	}
}

// giveUp fails the agent whose last attempt errored and completes the job.
// It runs on a context of its own: the error may be that of the job's own
// expired one.
func (e *Engine) giveUp(ctx context.Context, job *river.Job[PhaseArgs], agentID string, cause error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		return cause
	}
	defer tx.Rollback(ctx) //nolint:errcheck // a committed tx makes this a no-op
	ag, err := scanAgent(tx.QueryRow(ctx, `SELECT `+agentCols+` FROM agents WHERE id = $1 FOR UPDATE`, agentID))
	if err != nil && !errors.Is(err, ErrNotFound) {
		return cause
	}
	if err == nil && allowed(ag.Status, StatusFailed) {
		if _, err := tx.Exec(ctx,
			`UPDATE agents SET status = 'failed', version = version + 1, failure = $2, updated_at = now() WHERE id = $1`,
			agentID, cause.Error()); err != nil {
			return cause
		}
		if err := addEvent(ctx, tx, ag.TenantID, agentID, nil, "status", map[string]any{
			"from": ag.Status, "to": StatusFailed, "failure": cause.Error(),
		}); err != nil {
			return cause
		}
	}
	if _, err := river.JobCompleteTx[*riverpgxv5.Driver](ctx, tx, job); err != nil {
		return cause
	}
	if err := tx.Commit(ctx); err != nil {
		return cause
	}
	e.log.Error("workflow: agent failed on the last attempt", "agent", agentID, "error", cause)
	return nil
}

// step is what runPhase has decided to ask of the loop.
type step struct {
	resume *agentloop.Resume
	// from is the status the move is checked from: waking a sleeper is a
	// move from running, taken in the same breath.
	from Status
}

// plan decides what an agent in its stored state needs, or nothing at all.
func (e *Engine) plan(ag Agent) (step, bool, error) {
	switch ag.Status {
	case StatusRunning:
		if len(ag.PendingResume) > 0 {
			var p pendingResume
			if err := json.Unmarshal(ag.PendingResume, &p); err != nil {
				return step{}, false, fmt.Errorf("workflow: agent %s has an unreadable pending_resume: %w", ag.ID, err)
			}
			return step{resume: p.resume(), from: StatusRunning}, true, nil
		}
		return step{from: StatusRunning}, true, nil
	case StatusSleeping:
		if ag.WakeAt == nil || ag.WakeAt.After(e.now()) {
			return step{}, false, nil
		}
		if ag.Suspension == nil {
			// Not expected; a plain Step finds the suspension in the log and
			// repairs the row.
			return step{from: StatusRunning}, true, nil
		}
		return step{resume: &agentloop.Resume{Call: ag.Suspension.Call, Kind: agentloop.ResumeWoke}, from: StatusRunning}, true, nil
	}
	return step{}, false, nil
}

// runPhase loads the agent, runs one phase and settles it. more says the job
// may run another phase after this one.
func (e *Engine) runPhase(ctx context.Context, job *river.Job[PhaseArgs], agentID string, more bool) (phaseOutcome, error) {
	ag, err := loadAgent(ctx, e.pool, agentID)
	if errors.Is(err, ErrNotFound) {
		return outFinished, e.finishJob(ctx, job, agentID)
	}
	if err != nil {
		return outRetry, err
	}
	st, ok, err := e.plan(ag)
	if err != nil {
		return outRetry, err
	}
	if !ok {
		return outFinished, e.finishJob(ctx, job, agentID)
	}
	def, err := loadDefinition(ctx, e.pool, ag.TenantID, ag.DefinitionID, ag.DefinitionVersion)
	if err != nil {
		return outRetry, err
	}

	// A fresh Phase every time: one that was flushed cannot be flushed
	// again, and one that was dropped carries sequence numbers of steps
	// that never existed.
	phase := e.store.BeginPhase()
	l := e.loopFor(ag, def, phase)
	req := agentloop.StepRequest{SessionID: ag.ID, Scope: agentloop.Scope{WorkspaceID: ag.TenantID}, Resume: st.resume}
	res, err := l.Step(ctx, req)

	var inboxID int64
	if errors.Is(err, agentloop.ErrNoOpenRun) && st.resume == nil {
		// The last run is over. A waiting message starts the next one; the
		// row is consumed in the commit, so a dropped phase leaves it.
		var body string
		var state *string
		qerr := e.pool.QueryRow(ctx,
			`SELECT id, body, initial_state::text FROM agent_inbox WHERE agent_id = $1 AND consumed_at IS NULL ORDER BY id LIMIT 1`,
			agentID).Scan(&inboxID, &body, &state)
		switch {
		case qerr == nil:
			req.Message = body
			if state != nil {
				req.InitialState = json.RawMessage(*state)
			}
			res, err = l.Step(ctx, req)
		case errors.Is(qerr, pgx.ErrNoRows):
		default:
			return outRetry, qerr
		}
	}

	in := classifyInput{Res: res, Err: err, Cause: context.Cause(ctx), Attempt: 1, MaxAttempts: maxAttempts}
	if job != nil {
		in.Attempt, in.MaxAttempts = job.Attempt, job.MaxAttempts
	}
	if err == nil && res.Outcome == agentloop.OutcomeAnswered {
		if err := e.pool.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM agent_inbox WHERE agent_id = $1 AND consumed_at IS NULL AND id <> $2)`,
			agentID, inboxID).Scan(&in.InboxPending); err != nil {
			return outRetry, err
		}
	}
	v := classify(in)

	switch v.Action {
	case actRetry:
		e.log.Warn("workflow: phase dropped, will retry", "agent", agentID, "attempt", in.Attempt, "error", v.Err)
		return outRetry, v.Err
	case actSnooze:
		return outSnooze, nil
	case actStop:
		return outStop, nil
	}

	spec := commitSpec{Agent: ag, From: st.from, Phase: phase, Verdict: v, RunID: res.RunID, InboxID: inboxID, Job: job}
	switch v.Action {
	case actCommit:
		spec.Flush = true
	case actClearResume:
		spec.Warning = "the stored resume matched no suspension of the run and was dropped"
	case actStatusOnly:
		// A pause for budget drops a phase that had not yet applied its
		// resume, so the resume and the suspension it answers must survive.
		spec.KeepWaiting = v.Status == StatusPaused
	}
	if v.Status == StatusSleeping && !v.WakeAt.After(e.now()) {
		// Slept past its own wake-up time (a short sleep, a slow commit):
		// nothing to schedule, only the answer to hand to the next phase.
		spec.Verdict.Status = StatusRunning
		spec.Verdict.Continue = true
		spec.PendingResume = &pendingResume{Call: v.Suspension.Call, Kind: agentloop.ResumeWoke}
	}
	spec.Last = !spec.Verdict.Continue || !more

	if e.hooks.beforeCommit != nil {
		e.hooks.beforeCommit(ctx, agentID)
	}
	switch err := e.commitPhase(ctx, spec); {
	case errors.Is(err, errFenced):
		return outFenced, nil
	case err != nil:
		return outRetry, err
	case spec.Last:
		return outFinished, nil
	}
	return outContinue, nil
}

// finishJob ends a job that has nothing more to do. It looks at the agent
// once more under its row lock and queues the next job if the agent needs one:
// a Decide or a Message that arrived while this job ran was refused a job of
// its own (this one was still running), and without the look nobody would
// ever run it. The lock makes the two orders safe: committed before ours, we
// see it; after ours, its insert comes after this job is completed.
func (e *Engine) finishJob(ctx context.Context, job *river.Job[PhaseArgs], agentID string) error {
	if job == nil {
		return nil
	}
	if e.hooks.beforeFinish != nil {
		e.hooks.beforeFinish(ctx, agentID)
	}
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // a committed tx makes this a no-op
	var ag Agent
	row := tx.QueryRow(ctx, `SELECT `+agentCols+` FROM agents WHERE id = $1 FOR UPDATE`, agentID)
	if ag, err = scanAgent(row); err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	if errors.Is(err, ErrNotFound) {
		ag = Agent{}
	}
	if err := e.completeAndEnqueue(ctx, tx, job, ag); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
