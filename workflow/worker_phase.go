package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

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
	// outElsewhere: this worker cannot run the agent, another one may.
	outElsewhere
)

// elsewhereDelay is how long an agent this worker cannot run waits before any
// worker looks at it again.
const elsewhereDelay = 15 * time.Second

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
		case outElsewhere:
			return river.JobSnooze(elsewhereDelay)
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
	if err := lockParentOf(ctx, tx, agentID); err != nil {
		return cause
	}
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
		if err := statusEvent(ctx, tx, ag, ag.Status, StatusFailed, map[string]any{
			"from": ag.Status, "to": StatusFailed, "failure": cause.Error(),
		}); err != nil {
			return cause
		}
		if err := e.onEnded(ctx, tx, agentID, false); err != nil {
			return cause
		}
	}
	if job != nil {
		if _, err := river.JobCompleteTx[*riverpgxv5.Driver](ctx, tx, job); err != nil {
			return cause
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return cause
	}
	e.log.Error("workflow: agent failed and will not be retried", "agent", agentID, "error", cause)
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

	// A phase that kills its worker (an out-of-memory script, a crash) never
	// reaches a line of code that could record it, so the start is recorded
	// instead and cleared again on every way out that is not a death.
	n, ok, err := e.enterPhase(ctx, ag)
	if err != nil {
		return outRetry, err
	}
	if !ok {
		return outFenced, nil
	}
	if n > e.opts.MaxCrashes {
		return outFinished, e.failCrashed(ctx, job, ag, n-1)
	}
	out, err := e.advance(ctx, job, ag, st, more)
	if out != outContinue && out != outFinished {
		// A committed phase has already zeroed the counter; every other
		// return is one where this process is still alive to say so. The
		// shutdown path (outStop, a cancelled context) is in here on
		// purpose: without it every rolling deploy would count as a crash.
		e.leavePhase(ctx, ag.ID)
	}
	return out, err
}

// enterPhase counts the phase as started. It is fenced by epoch, so a phase
// of an agent someone has since killed or restarted counts for nothing and
// reports ok false.
func (e *Engine) enterPhase(ctx context.Context, ag Agent) (n int, ok bool, err error) {
	err = e.pool.QueryRow(ctx,
		`UPDATE agents SET unfinished_phases = unfinished_phases + 1 WHERE id = $1 AND epoch = $2 RETURNING unfinished_phases`,
		ag.ID, ag.Epoch).Scan(&n)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	return n, err == nil, err
}

// leavePhase undoes enterPhase. It runs on a context of its own because the
// phase's may be the cancelled one that is the reason for leaving, and it
// never goes below zero, so a double call cannot hide a real crash.
func (e *Engine) leavePhase(ctx context.Context, agentID string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if _, err := e.pool.Exec(ctx,
		`UPDATE agents SET unfinished_phases = GREATEST(unfinished_phases - 1, 0) WHERE id = $1`, agentID); err != nil {
		// Left at one too many, which costs the agent one of its crashes.
		e.log.Warn("workflow: could not clear the phase counter", "agent", agentID, "error", err)
	}
}

// failCrashed ends an agent whose phases keep killing workers. Without it the
// sweep re-queues the agent after River discards its lost job, and the agent
// takes every worker that picks it up down, forever.
func (e *Engine) failCrashed(ctx context.Context, job *river.Job[PhaseArgs], ag Agent, crashes int) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	failure := fmt.Sprintf("the worker stopped %d times while running this agent's phase (out of memory or a crash); the agent was failed so it cannot take more workers down", crashes)
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // a committed tx makes this a no-op
	if err := lockParentOf(ctx, tx, ag.ID); err != nil {
		return err
	}
	cur, err := scanAgent(tx.QueryRow(ctx, `SELECT `+agentCols+` FROM agents WHERE id = $1 FOR UPDATE`, ag.ID))
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	if err == nil && cur.Epoch == ag.Epoch && allowed(cur.Status, StatusFailed) {
		if _, err := tx.Exec(ctx,
			`UPDATE agents SET status = 'failed', version = version + 1, failure = $2, updated_at = now() WHERE id = $1`,
			ag.ID, failure); err != nil {
			return err
		}
		if err := statusEvent(ctx, tx, cur, cur.Status, StatusFailed, map[string]any{
			"from": cur.Status, "to": StatusFailed, "failure": failure,
		}); err != nil {
			return err
		}
		if err := e.onEnded(ctx, tx, ag.ID, false); err != nil {
			return err
		}
		e.log.Error("workflow: agent failed: it keeps stopping its workers", "agent", ag.ID, "crashes", crashes)
	}
	if job != nil {
		if _, err := river.JobCompleteTx[*riverpgxv5.Driver](ctx, tx, job); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// advance runs one planned phase of ag and settles it, inside the phase's span.
func (e *Engine) advance(ctx context.Context, job *river.Job[PhaseArgs], ag Agent, st step, more bool) (phaseOutcome, error) {
	ctx, span, traceID := e.startPhase(ctx, ag)
	out, err := e.advancePhase(ctx, job, ag, st, more, traceID)
	e.endPhase(span, out, err)
	return out, err
}

func (e *Engine) advancePhase(ctx context.Context, job *river.Job[PhaseArgs], ag Agent, st step, more bool, traceID string) (phaseOutcome, error) {
	agentID := ag.ID
	def, err := loadDefinition(ctx, e.pool, ag.TenantID, ag.DefinitionID, ag.DefinitionVersion)
	if err != nil {
		return outRetry, err
	}

	lang, err := languageOf(&e.opts, def)
	if err != nil {
		// Not the instance's fault and not this worker's to fail: another
		// worker, or the next build of this one, knows the language.
		if _, seen := e.warned.LoadOrStore("language\x00"+def.ID+"\x00"+strconv.Itoa(def.Version), true); !seen {
			e.log.Error("workflow: this worker cannot run a definition; its instances wait for one that can",
				"definition", def.ID, "version", def.Version, "error", err)
		}
		return outElsewhere, nil
	}

	// A fresh Phase every time: one that was flushed cannot be flushed
	// again, and one that was dropped carries sequence numbers of steps
	// that never existed.
	var mark int64
	if err := e.pool.QueryRow(ctx, `SELECT `+readyMarkSQL, ag.TenantID).Scan(&mark); err != nil {
		return outRetry, err
	}
	phase := e.store.BeginPhase()
	l, stage := e.loopFor(ag, def, lang, phase)
	// Only an instance's calls go on its feed: an agent's script is the
	// model's, and its positions mean nothing to a diagram.
	var feed *callFeed
	onEvent := e.onLoopEvent(ctx)
	if def.Kind == KindWorkflow {
		feed = newCallFeed()
		onEvent = feed.sink(onEvent)
	}
	req := agentloop.StepRequest{SessionID: ag.ID, Scope: agentloop.Scope{WorkspaceID: ag.TenantID}, Resume: st.resume, OnEvent: onEvent}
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
			if def.Kind == KindWorkflow {
				// The only way a workflow run starts: its script is the
				// definition's, and the model is never asked. A Message
				// without a Script would start an agent run in a session of
				// program runs, which would read their steps (the children's
				// outputs among them) as its own history.
				req.Script = lang.Program(def.Code)
				// The commit below pins run_version to the definition version
				// as this run starts, but the script runs before that commit.
				// The loop built above holds the number of the run that just
				// ended, so build it again with the one this run will have;
				// otherwise version() would read the old run's number in the
				// first phase and the new one in every later phase.
				ag.RunVersion = ag.DefinitionVersion
				l, stage = e.loopFor(ag, def, lang, phase)
			}
			if state != nil {
				req.InitialState = json.RawMessage(*state)
			}
			res, err = l.Step(ctx, req)
		case errors.Is(qerr, pgx.ErrNoRows):
		default:
			return outRetry, qerr
		}
	}

	if e.tracing() {
		name := map[agentloop.Phase]string{agentloop.PhaseThink: "think", agentloop.PhaseAct: "act"}[res.Phase]
		trace.SpanFromContext(ctx).SetAttributes(attribute.String("workflow.phase", name))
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

	spec := commitSpec{Agent: ag, From: st.from, Phase: phase, Effects: stage, Verdict: v, RunID: res.RunID, InboxID: inboxID, Job: job, TraceID: traceID, ReadyMark: mark}
	if feed != nil {
		spec.Calls, spec.Code = feed, def.Code
	}
	// What an instance returned, and what a child answered, is read by whoever
	// waits for it; any other agent's answer is in its steps.
	if (def.Kind == KindWorkflow || ag.ParentID != "") && err == nil && res.Outcome == agentloop.OutcomeAnswered {
		spec.Answered, spec.Output = true, &res.FinalText
	}
	switch v.Action {
	case actCommit:
		spec.Flush = true
	case actClearResume:
		spec.Warning = "the stored resume matched no suspension of the run and was dropped"
	case actStatusOnly:
		// A pause for budget drops a phase that had not yet applied its
		// resume, so the resume and the suspension it answers must survive.
		spec.KeepWaiting = v.Status == StatusPaused
		// Only a terminal drop writes its calls. A dropped phase that will be
		// retried leaves them to the retry: most calls are already in the call
		// cache, so the retry replays them as cached and records them in its own
		// commit. A phase that ends the instance is never retried.
		spec.CallsOnly = v.Status == StatusFailed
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
	case errors.Is(err, errDiverged):
		// Nothing was written; the agent cannot go on without lying about an
		// effect, so it ends here with the reason.
		return outFinished, e.giveUp(ctx, job, agentID, err)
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
