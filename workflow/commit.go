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
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/pgstore"
)

// errFenced means the agent was changed by someone else between the moment
// the phase read it and the moment it wanted to commit. Nothing was written;
// the worker reloads and plans again.
var errFenced = errors.New("workflow: agent changed during the phase")

type commitSpec struct {
	// Agent is the agent as the phase read it: its epoch and version are
	// the fence.
	Agent Agent
	From  Status
	Phase *pgstore.Phase
	// Effects are the intents the phase's script recorded; they are written
	// with the phase or not at all.
	Effects *effectStage
	Flush   bool
	Verdict verdict
	RunID   string
	InboxID int64
	Warning string
	// ReadyMark is the tenant's count of ready connections before the phase ran.
	ReadyMark int64

	// Answered says a program run ended with an answer, and Output is that
	// answer. Both are for a workflow instance: what it returned is read by
	// whoever started it, and a continueAsNew it staged takes effect only
	// when the run that asked for it ended well.
	Answered bool
	Output   *string

	// PendingResume is the answer the next phase must give the loop.
	PendingResume *pendingResume
	// KeepWaiting leaves the suspension and pending resume as they were.
	KeepWaiting bool

	// Job is the River job to complete when Last; nil outside River (tests).
	Job  *river.Job[PhaseArgs]
	Last bool

	// Calls are the gate's accounts of this phase's calls and Code the
	// workflow they were made in; both are set for workflow instances only.
	Calls *callFeed
	Code  string
	// CallsOnly writes the calls although the phase is dropped: the phase ends
	// the instance for good (failed with nothing to retry), so no retry will
	// replay them from the cache. A dropped phase that will be retried leaves
	// them to the retry, which records them, cached, in its own commit.
	CallsOnly bool

	// TraceID is the trace of the run this phase belongs to, empty when the
	// engine has no TracerProvider.
	TraceID string
}

// commitPhase is the one transaction that makes a phase count: the fence, the
// buffered steps and state, the agent's new status, the feed, and, when the
// job is done, its completion and the next job. They commit together or not
// at all, which is what makes a crash cost one phase and nothing else.
func (e *Engine) commitPhase(ctx context.Context, s commitSpec) error {
	ctx, span := e.tracer.Start(ctx, spanCommit, trace.WithAttributes(
		attribute.String("workflow.agent_id", s.Agent.ID),
		attribute.String("workflow.tenant_id", s.Agent.TenantID),
		attribute.String("workflow.status", string(s.Verdict.Status)),
	))
	err := e.commitPhaseTx(ctx, s)
	if !errors.Is(err, errFenced) {
		e.failSpan(span, err)
	} else {
		span.SetAttributes(attribute.Bool("workflow.fenced", true))
	}
	span.End()
	return err
}

func (e *Engine) commitPhaseTx(ctx context.Context, s commitSpec) error {
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // a committed tx makes this a no-op

	// A child's parent is locked first: the end of this phase may be the end of
	// the child, which wakes the parent, and a kill of the parent is already
	// holding the parent while it waits for the child (see children.go). The
	// parent id read from the agent as the phase loaded it is enough, because
	// a parent never changes.
	if s.Agent.ParentID != "" {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM agents WHERE id = $1 FOR UPDATE`, s.Agent.ParentID); err != nil {
			return fmt.Errorf("workflow: lock parent: %w", err)
		}
	}
	if e.hooks.afterParentLock != nil {
		e.hooks.afterParentLock(s.Agent.ID, s.Verdict.Status)
	}
	var epoch, version int64
	err = tx.QueryRow(ctx, `SELECT epoch, version FROM agents WHERE id = $1 FOR UPDATE`, s.Agent.ID).Scan(&epoch, &version)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return errFenced
	case err != nil:
		return err
	case epoch != s.Agent.Epoch || version != s.Agent.Version:
		return errFenced
	}
	// The run this phase belongs to is on the agent row before the first event
	// of the phase is written: effect_queued and agent_started come before the
	// steps, and an event is stamped with the row's run (addEvent).
	if rid := specRun(s); rid != "" && rid != s.Agent.RunID {
		// run_version is pinned here, when a run starts, and by startTx for the
		// first one; no other commit writes it. It takes the number the script
		// of this phase saw (the phase rebuilt its loop with it), not
		// definition_version as read now: a migration that moved the instance
		// in between must not pin a number the script never read.
		if _, err := tx.Exec(ctx, `UPDATE agents SET run_id = $2, run_version = $3 WHERE id = $1`, s.Agent.ID, rid, s.Agent.RunVersion); err != nil {
			return fmt.Errorf("workflow: set run: %w", err)
		}
	}
	v := s.Verdict
	// Before the check below, which is what turns the end of this run into
	// the start of the next: the continuation is a waiting message like any
	// other, and it is only this commit that makes it real.
	cont := s.Effects.stagedContinue()
	if s.Flush && s.Answered && cont != nil {
		if _, err := tx.Exec(ctx, `INSERT INTO agent_inbox (agent_id, body, initial_state) VALUES ($1, $2, $3::json)`,
			s.Agent.ID, continuationBody, `{"input":`+string(cont.Input)+`}`); err != nil {
			return fmt.Errorf("workflow: insert continuation: %w", err)
		}
	}
	if v.Status == StatusCompleted {
		// A message that committed while this phase ran was refused a job
		// of its own (this job was running), and InboxPending was read
		// before the lock. Only the read under the lock is not stale.
		var pending bool
		if err := tx.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM agent_inbox WHERE agent_id = $1 AND consumed_at IS NULL AND id <> $2)`,
			s.Agent.ID, s.InboxID).Scan(&pending); err != nil {
			return err
		}
		if pending {
			v.Status = StatusRunning
		}
	}
	if !allowed(s.From, v.Status) {
		return fmt.Errorf("workflow: agent %s cannot go from %s to %s", s.Agent.ID, s.From, v.Status)
	}

	if s.Flush {
		if !s.Answered {
			// A continuation takes effect only when the run ends with an
			// answer. A phase that waits first (a sleep after the request)
			// would otherwise leave the record that says the call ran, and the
			// phase that does answer would skip the handler and never stage it.
			s.Phase.DropPuts(func(name string) bool { return name == "wf.continueAsNew" })
		}
		if err := s.Phase.Flush(ctx, tx); err != nil {
			return err
		}
		if err := e.enqueueEffects(ctx, tx, s.Agent, s.Effects.staged()); err != nil {
			return err
		}
		if err := e.writeCorrelations(ctx, tx, s.Agent, s.Effects.stagedCorrelations()); err != nil {
			return err
		}
		// Not when the run ends here, for good (an end) or into the next run (an
		// answer, which a continueAsNew turns into running): its children
		// would be started only to be stopped, or left running for nobody.
		if !isEnded(v.Status) && !s.Answered {
			if err := e.startChildren(ctx, tx, s.Agent, s.Effects.stagedSpawns()); err != nil {
				return err
			}
		}
		if e.hooks.afterFlush != nil {
			if err := e.hooks.afterFlush(); err != nil {
				return err
			}
		}
	}

	// A wait for agents is decided here, under the parent's lock, and not only
	// by the child that ends later: a child may have ended already (the wait
	// can list agents an earlier phase started), and the child that ends next
	// would find the agent still running, wake nobody, and leave it waiting
	// for good.
	var toKill []string
	var signalTaken *Signal
	if v.Status == StatusWaiting && v.Suspension != nil && v.Suspension.Reason == sandbox.SuspendEvent && !s.KeepWaiting {
		var p waitPayload
		if err := json.Unmarshal(v.Suspension.Payload, &p); err != nil {
			return fmt.Errorf("workflow: agent %s suspended at a wait that cannot be read: %w", s.Agent.ID, err)
		}
		var wv waitVerdict
		var sig *Signal
		if p.Mode == waitModeConnection {
			wait, first, err := e.mustWait(ctx, tx, s.Agent.TenantID, p.Connection, s.ReadyMark)
			if err != nil {
				return err
			}
			call := v.Suspension.Call
			if !wait {
				wv = waitVerdict{Done: true, Value: json.RawMessage("null")}
			} else if first {
				if err := e.connectionNeededEvent(ctx, tx, s.Agent.TenantID, s.Agent.ID, p.Connection, call.Name, e.opts.Redactor.Apply(p.Error), call.Seq, call.Index); err != nil {
					return err
				}
			}
		} else if p.Mode == waitModeSignal {
			// Not a wait for agents: evaluateWait must never see it. Whether a
			// signal is already there is decided here, under the lock a sender
			// takes too, so that a send that arrived while the phase ran is
			// found by this commit and one that arrives later finds the
			// instance waiting.
			if sig, err = e.consumeSignal(ctx, tx, s.Agent, v.Suspension.Call, p.Signal); err != nil {
				return err
			}
			if sig != nil {
				wv = waitVerdict{Done: true, Value: signalValue(sig.Payload, false)}
				signalTaken = sig
			}
		} else if wv, err = e.evaluateWait(ctx, tx, s.Agent.TenantID, s.Agent.ID, p, false); err != nil {
			return err
		}
		if wv.Done {
			v.Status, v.Reason = StatusRunning, ""
			r := e.deliveredResume(v.Suspension.Call, wv.Value)
			s.PendingResume = &r
			toKill = wv.Kill
		} else if p.TimeoutMs > 0 {
			// Only a wait that is going to last gets a deadline. Scheduled in
			// this transaction, so a deadline exists exactly when the
			// suspension that needs it does.
			call := v.Suspension.Call
			if _, err := e.river.InsertTx(ctx, tx, WaitDeadlineArgs{AgentID: s.Agent.ID, Seq: call.Seq, Index: call.Index},
				&river.InsertOpts{ScheduledAt: e.now().Add(time.Duration(p.TimeoutMs) * time.Millisecond)}); err != nil {
				return fmt.Errorf("workflow: schedule wait deadline: %w", err)
			}
		}
	}

	var (
		reason, failure *string
		wake            *time.Time
		susp, resm      *string
		output, stage   *string
	)
	stages := s.Effects.stagedStages()
	if s.Flush && len(stages) > 0 {
		stage = &stages[len(stages)-1].Name
	}
	if s.Flush && s.Answered && cont == nil {
		output = s.Output
	}
	if v.Reason != "" {
		reason = &v.Reason
	}
	if v.Failure != "" {
		failure = &v.Failure
	}
	if !v.WakeAt.IsZero() && v.Status == StatusSleeping {
		w := v.WakeAt.UTC()
		wake = &w
	}
	if s.KeepWaiting {
		susp = jsonText(s.Agent.Suspension)
		resm = jsonText(s.Agent.PendingResume)
	} else {
		susp = jsonText(e.redactedSuspension(v.Suspension))
		resm = jsonText(s.PendingResume)
	}
	runID := specRun(s)
	if _, err := tx.Exec(ctx,
		`UPDATE agents SET status = $2, version = version + 1, run_id = $3, waiting_reason = $4, wake_at = $5,
		        suspension = $6::json, pending_resume = $7::json, failure = $8, unfinished_phases = 0, trace_id = $9, updated_at = now(),
		        stage = coalesce($10, stage), output = coalesce($11, output)
		 WHERE id = $1`,
		s.Agent.ID, v.Status, runID, reason, wake, susp, resm, failure, traceForNext(s), stage, output); err != nil {
		return fmt.Errorf("workflow: update agent: %w", err)
	}
	// After the row above says running: see killSiblings.
	if err := e.killSiblings(ctx, tx, toKill); err != nil {
		return err
	}
	if signalTaken != nil {
		if err := e.signalDeliveredEvent(ctx, tx, s.Agent, signalTaken); err != nil {
			return err
		}
	}
	// Consumed only with the user step it started: a dropped phase (a budget
	// pause) wrote none, and the message must still be there for the next run.
	if s.InboxID != 0 && s.Flush {
		if _, err := tx.Exec(ctx, `UPDATE agent_inbox SET consumed_at = now() WHERE id = $1 AND consumed_at IS NULL`, s.InboxID); err != nil {
			return fmt.Errorf("workflow: consume inbox: %w", err)
		}
	}

	// Only now are the phase's steps real: Written is meaningful after Flush.
	if s.Flush {
		for _, st := range s.Phase.Written() {
			seq := st.Seq
			if err := addEvent(ctx, tx, s.Agent.TenantID, s.Agent.ID, &seq, st.StepType, map[string]any{
				"run_id": st.RunID, "content": st.Content, "tool_args": st.ToolArgs,
			}); err != nil {
				return err
			}
		}
	}
	// With the steps, so a fenced phase leaves none: its calls may not have
	// happened, and a diagram must not show them as done.
	if s.Flush || s.CallsOnly {
		if err := e.writeCalls(ctx, tx, s, runID); err != nil {
			return err
		}
		// The branches ride with the calls and for the same reason: they are
		// what the script saw on the way to them.
		if err := e.writeBranches(ctx, tx, s, runID); err != nil {
			return err
		}
	}
	if s.Flush {
		for _, st := range stages {
			seq := st.Seq
			if err := addEvent(ctx, tx, s.Agent.TenantID, s.Agent.ID, &seq, "stage", map[string]any{
				"name": st.Name, "seq": st.Seq, "index": st.Index,
			}); err != nil {
				return err
			}
		}
	}
	// An end written by this commit is news to the agent's children and to the
	// agent waiting for it. Killed is not decided here: a kill is its own
	// transaction.
	if v.Status == StatusCompleted || v.Status == StatusFailed {
		if err := e.onEnded(ctx, tx, s.Agent.ID, false); err != nil {
			return err
		}
	}
	if s.Warning != "" {
		if err := addEvent(ctx, tx, s.Agent.TenantID, s.Agent.ID, nil, "warning", map[string]any{"content": s.Warning}); err != nil {
			return err
		}
	}
	if v.Status != s.Agent.Status {
		if err := statusEvent(ctx, tx, s.Agent, s.Agent.Status, v.Status, map[string]any{
			"from": s.Agent.Status, "to": v.Status, "reason": v.Reason, "failure": v.Failure,
		}); err != nil {
			return err
		}
	}
	if v.Suspension != nil && s.Flush {
		if err := e.onSuspended(ctx, tx, s.Agent, v.Suspension); err != nil {
			return err
		}
	}

	if s.Last && s.Job != nil {
		next := s.Agent
		next.Status, next.WakeAt = v.Status, wake
		if err := e.completeAndEnqueue(ctx, tx, s.Job, next); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// completeAndEnqueue completes the running job and, in the same transaction,
// queues the agent's next one when it has work. Completing first is what lets
// the insert through: the job is unique per agent while it runs, and the row
// being completed is the one that would otherwise refuse its own successor.
func (e *Engine) completeAndEnqueue(ctx context.Context, tx pgx.Tx, job *river.Job[PhaseArgs], ag Agent) error {
	if _, err := river.JobCompleteTx[*riverpgxv5.Driver](ctx, tx, job); err != nil {
		return fmt.Errorf("workflow: complete job: %w", err)
	}
	var at time.Time
	switch ag.Status {
	case StatusRunning:
	case StatusSleeping:
		if ag.WakeAt == nil {
			return nil
		}
		at = *ag.WakeAt
	default:
		return nil
	}
	res, err := e.river.InsertTx(ctx, tx, PhaseArgs{AgentID: ag.ID}, phaseInsertOpts(at))
	if err != nil {
		return fmt.Errorf("workflow: enqueue next phase: %w", err)
	}
	if res.UniqueSkippedAsDuplicate {
		// Another job for this agent is already queued; it will find the
		// state this commit leaves.
		e.log.Debug("workflow: next phase already queued", "agent", ag.ID)
	}
	return nil
}

// jsonText is the text of a json column's value, nil for SQL NULL.
func jsonText(v any) *string {
	switch x := v.(type) {
	case nil:
		return nil
	case json.RawMessage:
		if len(x) == 0 {
			return nil
		}
		s := string(x)
		return &s
	}
	// A typed nil pointer is as absent as an untyped one.
	b, err := json.Marshal(v)
	if err != nil || string(b) == "null" {
		return nil
	}
	s := string(b)
	return &s
}

// redactedSuspension is the suspension as it is stored on the agent, which is
// shown to callers of Get. Only the call and, for a sleep, the wake-up time
// are read back, so the payload (an approval's arguments, an ask() prompt)
// can be redacted without the engine noticing.
func (e *Engine) redactedSuspension(s *sandbox.Suspension) *sandbox.Suspension {
	if s == nil {
		return nil
	}
	c := *s
	c.Payload = e.redactJSON(s.Payload)
	return &c
}

// traceForNext is the trace id the agent keeps: the run's while it goes on,
// none once it ended, so the next run is a trace of its own. It reads the
// verdict as classified, before a waiting message turns a completed agent
// back into a running one, because that message starts a new run.
func traceForNext(s commitSpec) *string {
	switch s.Verdict.Status {
	case StatusCompleted, StatusFailed, StatusKilled:
		return nil
	}
	return nullIfEmpty(s.TraceID)
}

// writeCalls puts the phase's call accounts on the feed. call_accounts decides
// what is news in one statement: a call not seen before, or one whose stored
// account is "suspended" and whose new one is not. Everything else is a replay
// of a script that waited, or of a phase that was dropped and retried.
func (e *Engine) writeCalls(ctx context.Context, tx pgx.Tx, s commitSpec, runID string) error {
	calls := s.Calls.calls(s.Code)
	if len(calls) == 0 {
		return nil
	}
	seqs, idxs, verdicts := make([]int64, len(calls)), make([]int32, len(calls)), make([]string, len(calls))
	for i, c := range calls {
		seqs[i], idxs[i], verdicts[i] = c.Seq, int32(c.Index), c.Verdict
	}
	rows, err := tx.Query(ctx,
		`INSERT INTO call_accounts (agent_id, seq, idx, verdict)
		 SELECT $1, * FROM unnest($2::bigint[], $3::int[], $4::text[])
		 ON CONFLICT (agent_id, seq, idx) DO UPDATE SET verdict = EXCLUDED.verdict
		   WHERE call_accounts.verdict = 'suspended' AND EXCLUDED.verdict <> 'suspended'
		 RETURNING seq, idx`, s.Agent.ID, seqs, idxs, verdicts)
	if err != nil {
		return fmt.Errorf("workflow: record calls: %w", err)
	}
	type key struct {
		seq int64
		idx int32
	}
	news := map[key]bool{}
	for rows.Next() {
		var k key
		if err := rows.Scan(&k.seq, &k.idx); err != nil {
			rows.Close()
			return err
		}
		news[k] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, c := range calls {
		if !news[key{c.Seq, int32(c.Index)}] {
			continue
		}
		ev := map[string]any{
			"run_id": runID, "seq": c.Seq, "index": c.Index, "name": c.Name, "verdict": c.Verdict,
			"line": c.Line, "col": c.Col, "sites": c.Sites,
		}
		if c.Error != "" {
			// A handler that threw keeps the verdict the gate gave it ("allow"),
			// so the error is the only way a diagram can show the call failed.
			ev["error"] = e.opts.Redactor.Apply(c.Error)
		}
		if err := addEvent(ctx, tx, s.Agent.TenantID, s.Agent.ID, nil, "call", ev); err != nil {
			return err
		}
	}
	return nil
}

// writeBranches puts the way each when() of the phase went on the feed, once
// per place and outcome (branch_accounts, as call_accounts does for calls). Only
// a workflow instance has a call feed, and so a branch log worth keeping: the
// log is the script's, and an agent's script is not on any diagram.
func (e *Engine) writeBranches(ctx context.Context, tx pgx.Tx, s commitSpec, runID string) error {
	if s.Calls == nil {
		return nil
	}
	hits := s.Effects.branchEntries(s.Code)
	if len(hits) == 0 {
		return nil
	}
	lines, cols, vals, labels := make([]int32, len(hits)), make([]int32, len(hits)), make([]bool, len(hits)), make([]string, len(hits))
	for i, h := range hits {
		lines[i], cols[i], vals[i], labels[i] = int32(h.Line), int32(h.Col), h.Value, h.Label
	}
	rows, err := tx.Query(ctx,
		`INSERT INTO branch_accounts (agent_id, run_id, line, col, value, label)
		 SELECT $1, $2, * FROM unnest($3::int[], $4::int[], $5::boolean[], $6::text[])
		 ON CONFLICT DO NOTHING
		 RETURNING line, col, value, label`, s.Agent.ID, runID, lines, cols, vals, labels)
	if err != nil {
		return fmt.Errorf("workflow: record branches: %w", err)
	}
	type news struct {
		line, col int
		value     bool
		label     string
	}
	var fresh []news
	for rows.Next() {
		var n news
		if err := rows.Scan(&n.line, &n.col, &n.value, &n.label); err != nil {
			rows.Close()
			return err
		}
		fresh = append(fresh, n)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, n := range fresh {
		if err := addEvent(ctx, tx, s.Agent.TenantID, s.Agent.ID, nil, "branch", map[string]any{
			"run_id": runID, "line": n.line, "col": n.col, "label": n.label, "value": n.value,
		}); err != nil {
			return err
		}
	}
	return nil
}

// specRun is the run a phase commits into: the one it started, else the
// agent's.
func specRun(s commitSpec) string {
	if s.RunID != "" {
		return s.RunID
	}
	return s.Agent.RunID
}
