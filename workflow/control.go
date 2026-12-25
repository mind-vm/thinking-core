package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
)

// ErrState is returned when an agent, an approval or an input is not in a
// state that allows what was asked: pausing a finished agent, deciding an
// approval twice. It is not ErrNotFound: the thing exists and is the
// caller's, it has just moved on.
var ErrState = errors.New("workflow: not possible in the current state")

// errParked says the agent is paused: its approval can neither be decided
// nor expire until it is resumed. The expiry job waits for that; a caller of
// Decide sees ErrState.
var errParked = fmt.Errorf("%w: the agent is paused", ErrState)

// errProgramMessage is what a message to a workflow instance is told. Its
// session holds program runs; a message would start an agent run there, which
// would read the program's steps, a child's output among them, as its own
// turns. What a workflow takes after it started is an event or an approval.
var errProgramMessage = fmt.Errorf("%w: a workflow instance takes no messages; it was started with an input, and what it waits for arrives as an approval or an event", ErrState)

// continueMessage is what resumes an agent that stopped at its iteration
// limit: its run is over, so only a message starts another.
const continueMessage = "Continue the task."

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// notFoundIfNotUUID keeps a malformed id from reaching a uuid column, where
// it would be a database error instead of the not found it is.
func notFoundIfNotUUID(ids ...string) error {
	for _, id := range ids {
		if !uuidRe.MatchString(id) {
			return ErrNotFound
		}
	}
	return nil
}

// withTx runs f in one transaction, which commits if f returns nil.
func (e *Engine) withTx(ctx context.Context, f func(tx pgx.Tx) error) error {
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // a committed tx makes this a no-op
	if err := f(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// lockAgent reads the tenant's agent under its row lock. Every writer of an
// agent takes this lock first, which is what makes the order of two
// concurrent changes a matter of who locked first and nothing else; locks on
// approvals and inputs are only ever taken after it, so two writers cannot
// wait for each other.
//
// A child's parent is locked before the child (see children.go): the end of a
// child writes to its parent, and a parent's kill writes to its children, so
// two writers that took the pair in opposite orders would wait for each other.
func lockAgent(ctx context.Context, tx pgx.Tx, tenantID, agentID string) (Agent, error) {
	if err := notFoundIfNotUUID(tenantID, agentID); err != nil {
		return Agent{}, err
	}
	if err := lockParentOf(ctx, tx, agentID); err != nil {
		return Agent{}, err
	}
	return scanAgent(tx.QueryRow(ctx,
		`SELECT `+agentCols+` FROM agents WHERE id = $1 AND tenant_id = $2 FOR UPDATE`, agentID, tenantID))
}

// change is one move of an agent's status, with what goes with it.
type change struct {
	To     Status
	Reason string
	// BumpEpoch fences the phase that may be running: its commit finds the
	// epoch moved and drops what it did. Status changes that only answer a
	// wait (Decide, Answer) leave it, because no phase is running then.
	BumpEpoch bool
	// Suspension and Resume are what the agent has afterwards.
	Suspension *sandbox.Suspension
	Resume     *pendingResume
	// WakeAt is when a sleeping agent is due; zero for any other status.
	WakeAt time.Time
	// Event carries extra fields of the status event ("by", "message").
	Event map[string]any
}

// move applies a change to a locked agent. The version moves with every
// status change: it is the other half of the commit fence.
func (e *Engine) move(ctx context.Context, tx pgx.Tx, ag Agent, c change) error {
	if !allowed(ag.Status, c.To) {
		return fmt.Errorf("%w: an agent that is %s cannot become %s", ErrState, ag.Status, c.To)
	}
	var reason *string
	if c.Reason != "" {
		reason = &c.Reason
	}
	bump := 0
	if c.BumpEpoch {
		bump = 1
	}
	var wake *time.Time
	if !c.WakeAt.IsZero() {
		w := c.WakeAt.UTC()
		wake = &w
	}
	if _, err := tx.Exec(ctx,
		`UPDATE agents SET status = $2, version = version + 1, epoch = epoch + $3, waiting_reason = $4, wake_at = $7,
		        suspension = $5::json, pending_resume = $6::json, updated_at = now()
		 WHERE id = $1`,
		ag.ID, c.To, bump, reason, jsonText(c.Suspension), jsonText(c.Resume), wake); err != nil {
		return fmt.Errorf("workflow: update agent: %w", err)
	}
	ev := map[string]any{"from": ag.Status, "to": c.To, "reason": c.Reason}
	for k, v := range c.Event {
		ev[k] = v
	}
	return statusEvent(ctx, tx, ag, ag.Status, c.To, ev)
}

// enqueue queues a phase job. A job that is already waiting or running for
// the agent makes this a no-op: the running one is covered by finishJob, the
// waiting one will find the state this transaction leaves.
func (e *Engine) enqueue(ctx context.Context, tx pgx.Tx, agentID string) error {
	if _, err := e.river.InsertTx(ctx, tx, PhaseArgs{AgentID: agentID}, nil); err != nil {
		return fmt.Errorf("workflow: enqueue phase: %w", err)
	}
	return nil
}

func addInbox(ctx context.Context, tx pgx.Tx, agentID, body string) error {
	if _, err := tx.Exec(ctx, `INSERT INTO agent_inbox (agent_id, body) VALUES ($1, $2)`, agentID, body); err != nil {
		return fmt.Errorf("workflow: insert inbox: %w", err)
	}
	return nil
}

// Message tells an agent something. A finished agent starts another run; one
// that is working takes it when its current run ends, because a message in
// the middle of a run would abandon the run's suspension.
func (e *Engine) Message(ctx context.Context, tenantID, agentID, text string) error {
	if text == "" {
		return errors.New("workflow: a message needs text")
	}
	return e.withTx(ctx, func(tx pgx.Tx) error {
		ag, err := lockAgent(ctx, tx, tenantID, agentID)
		if err != nil {
			return err
		}
		if ag.Kind == KindWorkflow {
			return errProgramMessage
		}
		if ag.Status == StatusFailed || ag.Status == StatusKilled {
			return fmt.Errorf("%w: the agent is %s", ErrState, ag.Status)
		}
		if err := addInbox(ctx, tx, ag.ID, text); err != nil {
			return err
		}
		if ag.Status != StatusCompleted {
			return nil
		}
		if err := e.move(ctx, tx, ag, change{To: StatusRunning, Event: map[string]any{"message": true}}); err != nil {
			return err
		}
		return e.enqueue(ctx, tx, ag.ID)
	})
}

// Pause stops an agent where it is. The phase that may be running is dropped
// (one model call at most), and a wait is kept: resuming goes back to it.
func (e *Engine) Pause(ctx context.Context, tenantID, agentID string) error {
	return e.withTx(ctx, func(tx pgx.Tx) error {
		ag, err := lockAgent(ctx, tx, tenantID, agentID)
		if err != nil {
			return err
		}
		// The wait it was in stays on the row, and the run in the log still
		// says so; the repair path of the worker derives it again.
		return e.move(ctx, tx, ag, change{
			To: StatusPaused, Reason: ReasonManual, BumpEpoch: true,
			Suspension: ag.Suspension, Resume: resumeOf(ag),
		})
	})
}

func resumeOf(ag Agent) *pendingResume {
	if len(ag.PendingResume) == 0 {
		return nil
	}
	var p pendingResume
	if json.Unmarshal(ag.PendingResume, &p) != nil {
		return nil
	}
	return &p
}

// Resume continues a paused agent. An agent that stopped at its iteration
// limit has no open run and needs a message: message, or a plain "continue"
// if none is given. A pause for budget or by hand keeps its run (and a
// resume that was pending), which simply goes on.
func (e *Engine) Resume(ctx context.Context, tenantID, agentID, message string) error {
	return e.withTx(ctx, func(tx pgx.Tx) error {
		ag, err := lockAgent(ctx, tx, tenantID, agentID)
		if err != nil {
			return err
		}
		if ag.Status != StatusPaused {
			return fmt.Errorf("%w: the agent is %s, not paused", ErrState, ag.Status)
		}
		if message != "" && ag.Kind == KindWorkflow {
			return errProgramMessage
		}
		if message == "" && ag.WaitingReason == ReasonMaxIterations {
			// "Continue" is for an agent with nothing else to go on; a
			// message already waiting is what it continues with, and a
			// second one would start a run nobody asked for.
			var queued bool
			if err := tx.QueryRow(ctx,
				`SELECT EXISTS (SELECT 1 FROM agent_inbox WHERE agent_id = $1 AND consumed_at IS NULL)`, ag.ID).Scan(&queued); err != nil {
				return err
			}
			if !queued {
				message = continueMessage
			}
		}
		if message != "" {
			if err := addInbox(ctx, tx, ag.ID, message); err != nil {
				return err
			}
		}
		to, wake := resumeTarget(ag)
		if err := e.move(ctx, tx, ag, change{
			To: to, Reason: waitReason(to, ag), WakeAt: wake, BumpEpoch: true, Suspension: ag.Suspension, Resume: resumeOf(ag),
		}); err != nil {
			return err
		}
		switch to {
		case StatusWaiting:
			// Back in the wait it was paused in: its approval or input is
			// still open, and nothing is left to run.
			return nil
		case StatusSleeping:
			at := wake
			if at.Before(e.now()) {
				at = time.Time{}
			}
			if _, err := e.river.InsertTx(ctx, tx, PhaseArgs{AgentID: ag.ID}, phaseInsertOpts(at)); err != nil {
				return fmt.Errorf("workflow: schedule wake-up: %w", err)
			}
			return nil
		}
		return e.enqueue(ctx, tx, ag.ID)
	})
}

// resumeTarget is where a paused agent goes back to. One that holds a
// suspension and no answer to it was paused in a wait and returns to it;
// anything else has a run to continue.
func resumeTarget(ag Agent) (Status, time.Time) {
	if ag.Suspension == nil || len(ag.PendingResume) > 0 {
		return StatusRunning, time.Time{}
	}
	switch ag.Suspension.Reason {
	case sandbox.SuspendApproval, sandbox.SuspendReview, sandbox.SuspendInput:
		return StatusWaiting, time.Time{}
	case sandbox.SuspendEvent:
		// Back in the wait. A child that ended while the agent was paused left
		// its delivery in pending_resume, which sent it the other way above.
		return StatusWaiting, time.Time{}
	case sandbox.SuspendSleep:
		var p sandbox.SleepPayload
		if err := json.Unmarshal(ag.Suspension.Payload, &p); err == nil && !p.Until.IsZero() {
			return StatusSleeping, p.Until
		}
	}
	// A suspension that cannot be interpreted is left for the phase's
	// repair, which fails the agent with a reason.
	return StatusRunning, time.Time{}
}

func waitReason(to Status, ag Agent) string {
	if to != StatusWaiting {
		return ""
	}
	switch ag.Suspension.Reason {
	case sandbox.SuspendInput:
		return ReasonInput
	case sandbox.SuspendEvent:
		return eventReason(ag.Suspension)
	}
	return ReasonApproval
}

// Kill ends an agent for good. A soft kill lets the running phase finish and
// drops it at its commit; a hard kill also cancels it, in every process, so
// a model call or a script that would run for minutes stops now.
func (e *Engine) Kill(ctx context.Context, tenantID, agentID string, hard bool) error {
	return e.withTx(ctx, func(tx pgx.Tx) error {
		ag, err := lockAgent(ctx, tx, tenantID, agentID)
		if err != nil {
			return err
		}
		return e.killTx(ctx, tx, ag, hard)
	})
}

func (e *Engine) killTx(ctx context.Context, tx pgx.Tx, ag Agent, hard bool) error {
	if ag.Status == StatusKilled {
		return nil
	}
	if err := e.move(ctx, tx, ag, change{To: StatusKilled, BumpEpoch: true, Suspension: ag.Suspension}); err != nil {
		return err
	}
	// The agent's own children go with it, and its parent hears it ended: the
	// agent() that waits for it throws, where a script can catch it.
	if err := e.onEnded(ctx, tx, ag.ID, hard); err != nil {
		return err
	}
	// Nobody can answer what was waiting for the agent any more; a record
	// left pending would be offered to an approver for nothing.
	if _, err := tx.Exec(ctx,
		`UPDATE approvals SET status = 'abandoned', decided_at = now() WHERE agent_id = $1 AND status = 'pending'`, ag.ID); err != nil {
		return fmt.Errorf("workflow: abandon approvals: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`UPDATE inputs SET status = 'abandoned', answered_at = now() WHERE agent_id = $1 AND status = 'pending'`, ag.ID); err != nil {
		return fmt.Errorf("workflow: abandon inputs: %w", err)
	}
	if hard {
		// What the agent promised and nobody has delivered is taken back; a
		// soft kill lets it go, because those effects were approved and
		// committed before anyone said stop. A delivery already in progress
		// cannot be recalled: its row is recorded delivered when it ends.
		// Their jobs go in the same transaction, so none is left to wake up
		// later and find nothing to do.
		jobs, err := tx.Query(ctx,
			`SELECT j.id FROM river_job j JOIN outbox o ON j.args->>'effect_id' = o.id::text
			 WHERE j.kind = 'outbox_effect' AND o.agent_id = $1 AND o.status = 'pending'
			   AND j.state IN ('available', 'pending', 'running', 'retryable', 'scheduled')`, ag.ID)
		if err != nil {
			return fmt.Errorf("workflow: find effect jobs: %w", err)
		}
		ids, err := pgx.CollectRows(jobs, pgx.RowTo[int64])
		if err != nil {
			return err
		}
		for _, id := range ids {
			if _, err := e.river.JobCancelTx(ctx, tx, id); err != nil {
				return fmt.Errorf("workflow: cancel effect job: %w", err)
			}
		}
		if _, err := tx.Exec(ctx,
			// One that may have happened is not taken back by saying so: its
			// attempt, or the sweep after it, records it as unclear.
			`UPDATE outbox SET status = 'cancelled' WHERE agent_id = $1 AND status = 'pending'
			   AND NOT (unrepeatable AND attempt_started_at IS NOT NULL)`, ag.ID); err != nil {
			return fmt.Errorf("workflow: cancel effects: %w", err)
		}
		// In the same transaction as the status: delivered only if it commits.
		if _, err := tx.Exec(ctx, `SELECT pg_notify($1, $2)`, killChannel, ag.ID); err != nil {
			return fmt.Errorf("workflow: notify kill: %w", err)
		}
	}
	return nil
}

// KillTenant kills every agent of the tenant that has not ended and reports
// how many it was. It is one transaction: a tenant is either stopped or not.
func (e *Engine) KillTenant(ctx context.Context, tenantID string, hard bool) (int, error) {
	if err := notFoundIfNotUUID(tenantID); err != nil {
		return 0, err
	}
	n := 0
	err := e.withTx(ctx, func(tx pgx.Tx) error {
		n = 0
		rows, err := tx.Query(ctx,
			`SELECT id::text FROM agents WHERE tenant_id = $1 AND status NOT IN ('completed', 'failed', 'killed') ORDER BY id`, tenantID)
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		n, err = e.bulkKill(ctx, tx, ids, hard)
		return err
	})
	return n, err
}

// Decision is a person's answer to an approval.
type Decision struct {
	Approve bool
	// Reason reaches the script on a denial, as the error it catches.
	Reason string
	// Edits are the fields the person changed, by name. Only with a yes to a
	// review(), and only fields it opened (Approval.Editable); the rest of the
	// data stays as the script passed it.
	Edits map[string]json.RawMessage
	// Actor is who decided, for the record and for the approver rules.
	Actor Actor
}

// Decide answers an approval. In one transaction the approval is settled and
// the agent goes back to running with the answer stored for its next phase,
// so a crash cannot decide without waking or wake without deciding.
//
// An approval covers the one call it was asked about, however the script is
// re-run until it completes, and nothing a later script does: the same
// arguments in the next script are asked again. The exception is a function
// whose every grant-sharing sibling is External (fetch, by host), which stays
// approved for the agent's session, since allowUrls approves hosts ahead of
// the fetches that use them. This holds for MCP tools too.
//
// An agent that was paused (for budget, or by hand) is not waiting, so its
// approval cannot be decided until Resume puts it back in its wait.
func (e *Engine) Decide(ctx context.Context, tenantID, approvalID string, d Decision) error {
	status, kind := "denied", agentloop.ResumeDenied
	if d.Approve {
		status, kind = "approved", agentloop.ResumeGranted
	}
	if len(d.Edits) > 0 && !d.Approve {
		return invalidf("a no carries no changes")
	}
	return e.settleApproval(ctx, tenantID, approvalID, status, kind, d.Reason, d.Edits, d.Actor)
}

// withdrawnReason starts what a script reads about a withdrawn question. It says
// that nobody decided, which "denied" would not.
const withdrawnReason = "approval withdrawn"

// WithdrawApproval closes a question that no longer needs an answer: somebody
// has dealt with the matter another way. The script goes on as after a no; a
// review() says withdrawn. The tenant token and whoever may decide may do it.
//
// A question that has been answered is ErrState. After a yes the effect may be
// queued or gone; CancelEffect takes back one that has not begun.
func (e *Engine) WithdrawApproval(ctx context.Context, tenantID, approvalID, reason string, actor Actor) error {
	return e.settleApproval(ctx, tenantID, approvalID, "withdrawn", agentloop.ResumeDenied, reason, nil, actor)
}

func (e *Engine) settleApproval(ctx context.Context, tenantID, approvalID, status string, kind agentloop.ResumeKind, reason string, edits map[string]json.RawMessage, actor Actor) error {
	if err := notFoundIfNotUUID(tenantID, approvalID); err != nil {
		return err
	}
	return e.withTx(ctx, func(tx pgx.Tx) error {
		// The agent before the approval: Kill locks in that order, and the
		// reverse would let the two wait for each other.
		var agentID, fn, class string
		var role *string
		err := tx.QueryRow(ctx, `SELECT agent_id::text, func, class, role FROM approvals WHERE id = $1 AND tenant_id = $2`, approvalID, tenantID).Scan(&agentID, &fn, &class, &role)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		// Before the state checks: a refused caller learns nothing about
		// whether the approval was still open.
		if err := checkDecider(ctx, tx, tenantID, actor, fn, class, role); err != nil {
			return err
		}
		ag, err := lockAgent(ctx, tx, tenantID, agentID)
		if err != nil {
			return err
		}
		var cur string
		var seq int64
		var idx int
		var editable []string
		var payload string
		if err := tx.QueryRow(ctx, `SELECT status, script_seq, call_index, editable, payload::text FROM approvals WHERE id = $1 FOR UPDATE`, approvalID).
			Scan(&cur, &seq, &idx, &editable, &payload); err != nil {
			return err
		}
		if cur != "pending" {
			return fmt.Errorf("%w: the approval is already %s", ErrState, cur)
		}
		if err := waitingAt(ag, ReasonApproval, seq, idx); err != nil {
			return err
		}
		if editable == nil && len(edits) > 0 {
			return invalidf("this approval takes a yes or a no; only a review() can be changed")
		}
		resume := pendingResume{Call: ag.Suspension.Call, Kind: kind, Reason: reason}
		if status == "withdrawn" {
			resume.Reason = withdrawnReason
			if reason != "" {
				resume.Reason += ": " + reason
			}
		}
		var storedEdits *string
		names := []string{}
		if editable != nil {
			var p workflowApprovalPayload
			if err := json.Unmarshal([]byte(payload), &p); err != nil {
				return fmt.Errorf("workflow: read review: %w", err)
			}
			if edits, err = checkEdits(e.opts.Redactor, p.Args, editable, edits); err != nil {
				return err
			}
			a := reviewAnswer{Approved: kind == agentloop.ResumeGranted, Expired: status == "expired", Withdrawn: status == "withdrawn", Reason: reason, Edits: edits}
			value, err := json.Marshal(a)
			if err != nil {
				return invalidf("the changes cannot be stored: %v", err)
			}
			resume = pendingResume{Call: ag.Suspension.Call, Kind: agentloop.ResumeAnswered, Value: value}
			if len(edits) > 0 {
				b, err := json.Marshal(edits)
				if err != nil {
					return err
				}
				storedEdits = jsonText(e.redactJSON(b))
				names = slices.Sorted(maps.Keys(edits))
			}
		}
		if _, err := tx.Exec(ctx,
			`UPDATE approvals SET status = $2, decided_by = $3, decision_reason = $4, decided_at = now(), edits = $5::json WHERE id = $1`,
			approvalID, status, nullIfEmpty(actor.Name), nullIfEmpty(e.opts.Redactor.Apply(reason)), storedEdits); err != nil {
			return fmt.Errorf("workflow: settle approval: %w", err)
		}
		if err := addEvent(ctx, tx, tenantID, ag.ID, nil, "approval_decided", map[string]any{
			"approval_id": approvalID, "status": status, "by": actor.Name, "reason": e.opts.Redactor.Apply(reason),
			// The names only: events go out to webhooks, and the content is
			// for whoever may read the approval.
			"seq": seq, "index": idx, "edited": names,
		}); err != nil {
			return err
		}
		return e.wake(ctx, tx, ag, resume, actor.Name)
	})
}

// checkDecider is who may decide about a call: the roles the tenant's rules
// name for the function, or the one role the question was addressed to.
func checkDecider(ctx context.Context, tx pgx.Tx, tenantID string, actor Actor, fn, class string, role *string) error {
	if actor.Admin {
		return nil
	}
	var raw string
	if err := tx.QueryRow(ctx, `SELECT policy::text FROM tenants WHERE id = $1`, tenantID).Scan(&raw); err != nil {
		return err
	}
	var pol tenantPolicy
	// Unreadable rules fail closed: only the tenant token decides.
	if err := json.Unmarshal([]byte(raw), &pol); err != nil {
		return fmt.Errorf("%w: the tenant's approver rules cannot be read", ErrForbidden)
	}
	need := pol.approverRoles(fn, class)
	if role != nil {
		// A question addressed to a role is that role's to answer, whatever the
		// tenant's rules say about the function: a rule written for payments
		// must neither let legal's question be decided by finance nor lock the
		// role out.
		need = []string{*role}
	}
	if !actor.mayDecide(need) {
		return fmt.Errorf("%w: deciding %s needs one of the roles %v", ErrForbidden, fn, need)
	}
	return nil
}

// Answer answers an ask(). Like Decide it settles the input and wakes the
// agent in one transaction.
func (e *Engine) Answer(ctx context.Context, tenantID, inputID string, value json.RawMessage, actor Actor) error {
	if !json.Valid(value) {
		return errors.New("workflow: an answer must be valid JSON")
	}
	if err := notFoundIfNotUUID(tenantID, inputID); err != nil {
		return err
	}
	return e.withTx(ctx, func(tx pgx.Tx) error {
		var agentID string
		err := tx.QueryRow(ctx, `SELECT agent_id::text FROM inputs WHERE id = $1 AND tenant_id = $2`, inputID, tenantID).Scan(&agentID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		ag, err := lockAgent(ctx, tx, tenantID, agentID)
		if err != nil {
			return err
		}
		var cur string
		var seq int64
		var idx int
		if err := tx.QueryRow(ctx, `SELECT status, script_seq, call_index FROM inputs WHERE id = $1 FOR UPDATE`, inputID).Scan(&cur, &seq, &idx); err != nil {
			return err
		}
		if cur != "pending" {
			return fmt.Errorf("%w: the input is already %s", ErrState, cur)
		}
		if err := waitingAt(ag, ReasonInput, seq, idx); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`UPDATE inputs SET status = 'answered', answer = $2::json, answered_by = $3, answered_at = now() WHERE id = $1`,
			inputID, string(e.redactJSON(value)), nullIfEmpty(actor.Name)); err != nil {
			return fmt.Errorf("workflow: settle input: %w", err)
		}
		return e.wake(ctx, tx, ag, pendingResume{Call: ag.Suspension.Call, Kind: agentloop.ResumeAnswered, Value: value}, actor.Name)
	})
}

func nullIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// waitingAt checks that the agent waits exactly where a record says. A
// record that no longer matches (the run moved on, the agent was paused or
// killed) must not wake an agent that is waiting for something else.
func waitingAt(ag Agent, reason string, seq int64, idx int) error {
	switch {
	case ag.Status == StatusPaused:
		return errParked
	case ag.Status != StatusWaiting || ag.WaitingReason != reason || ag.Suspension == nil:
		return fmt.Errorf("%w: the agent is %s, not waiting for this", ErrState, ag.Status)
	case ag.Suspension.Call.Seq != seq || ag.Suspension.Call.Index != idx:
		return fmt.Errorf("%w: the agent waits at another call", ErrState)
	}
	return nil
}

// wake hands a waiting agent the answer to its wait and queues its phase.
//
// The answer is stored redacted, as the core stores its resume step: the row
// is read by Get and by operators. The script therefore sees a placeholder
// where an answer or a reason contained a registered secret.
func (e *Engine) wake(ctx context.Context, tx pgx.Tx, ag Agent, p pendingResume, by string) error {
	if len(p.Value) > 0 {
		p.Value = e.redactJSON(p.Value)
	}
	p.Reason = e.opts.Redactor.Apply(p.Reason)
	if err := e.move(ctx, tx, ag, change{To: StatusRunning, Resume: &p, Event: map[string]any{"by": by}}); err != nil {
		return err
	}
	return e.enqueue(ctx, tx, ag.ID)
}

const (
	defaultPage = 200
	maxPage     = 1000
)

func pageSize(limit int) int {
	if limit <= 0 {
		return defaultPage
	}
	return min(limit, maxPage)
}

// Approvals lists the tenant's approvals, oldest first; status "" lists all.
func (e *Engine) Approvals(ctx context.Context, tenantID, status string) ([]Approval, error) {
	if err := notFoundIfNotUUID(tenantID); err != nil {
		return nil, err
	}
	return e.queryApprovals(ctx, `ORDER BY created_at, id`, tenantID, status)
}

// ApprovalsPage lists the tenant's approvals newest first, at most limit, for
// a reader that wants the recent ones and not the whole history. After is the
// id of the last approval seen (empty for the first page); the next page is
// the ones older than it. An unknown After is ErrNotFound.
func (e *Engine) ApprovalsPage(ctx context.Context, tenantID, status, after string, limit int) ([]Approval, error) {
	if err := notFoundIfNotUUID(tenantID); err != nil {
		return nil, err
	}
	if after == "" {
		return e.queryApprovals(ctx, `ORDER BY created_at DESC, id DESC LIMIT $3`, tenantID, status, pageSize(limit))
	}
	if err := notFoundIfNotUUID(after); err != nil {
		return nil, err
	}
	var exists bool
	if err := e.pool.QueryRow(ctx, `SELECT true FROM approvals WHERE tenant_id = $1 AND id = $2`, tenantID, after).Scan(&exists); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("workflow: list approvals: %w", err)
	}
	return e.queryApprovals(ctx, `AND (created_at, id) < (SELECT created_at, id FROM approvals WHERE id = $4 AND tenant_id = $1)
		 ORDER BY created_at DESC, id DESC LIMIT $3`, tenantID, status, pageSize(limit), after)
}

// queryApprovals is the one scan of the approvals table; tail is the part of
// the statement after the tenant and status filter, with $1 and $2 taken.
func (e *Engine) queryApprovals(ctx context.Context, tail string, args ...any) ([]Approval, error) {
	rows, err := e.pool.Query(ctx,
		`SELECT id::text, agent_id::text, script_seq, call_index, func, class, coalesce(role, ''), question, reason, targets, payload::text, script,
		        status, coalesce(decided_by, ''), coalesce(decision_reason, ''), created_at, expires_at, decided_at, editable, edits::text
		 FROM approvals WHERE tenant_id = $1 AND ($2 = '' OR status = $2) `+tail, args...)
	if err != nil {
		return nil, fmt.Errorf("workflow: list approvals: %w", err)
	}
	defer rows.Close()
	out := []Approval{}
	for rows.Next() {
		var a Approval
		var payload string
		var edits *string
		if err := rows.Scan(&a.ID, &a.AgentID, &a.ScriptSeq, &a.CallIndex, &a.Func, &a.Class, &a.Role, &a.Question, &a.Reason, &a.Targets,
			&payload, &a.Script, &a.Status, &a.DecidedBy, &a.DecisionReason, &a.CreatedAt, &a.ExpiresAt, &a.DecidedAt, &a.Editable, &edits); err != nil {
			return nil, err
		}
		a.Payload = json.RawMessage(payload)
		if a.Editable != nil {
			var p workflowApprovalPayload
			if err := json.Unmarshal(a.Payload, &p); err != nil {
				return nil, fmt.Errorf("workflow: read review: %w", err)
			}
			a.Confirm = p.Confirm
		}
		if edits != nil {
			a.Edits = json.RawMessage(*edits)
		}
		if a.Targets == nil {
			a.Targets = []string{}
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// Inputs lists the tenant's asks, oldest first; status "" lists all.
func (e *Engine) Inputs(ctx context.Context, tenantID, status string) ([]Input, error) {
	if err := notFoundIfNotUUID(tenantID); err != nil {
		return nil, err
	}
	rows, err := e.pool.Query(ctx,
		`SELECT id::text, agent_id::text, script_seq, call_index, request::text, status, answer::text, coalesce(answered_by, ''),
		        created_at, answered_at
		 FROM inputs WHERE tenant_id = $1 AND ($2 = '' OR status = $2) ORDER BY created_at, id`, tenantID, status)
	if err != nil {
		return nil, fmt.Errorf("workflow: list inputs: %w", err)
	}
	defer rows.Close()
	out := []Input{}
	for rows.Next() {
		var in Input
		var req string
		var ans *string
		if err := rows.Scan(&in.ID, &in.AgentID, &in.ScriptSeq, &in.CallIndex, &req, &in.Status, &ans, &in.AnsweredBy, &in.CreatedAt, &in.AnsweredAt); err != nil {
			return nil, err
		}
		in.Request = json.RawMessage(req)
		if ans != nil {
			in.Answer = json.RawMessage(*ans)
		}
		out = append(out, in)
	}
	return out, rows.Err()
}

// Steps returns an agent's committed steps after a sequence number, oldest
// first. An agent of another tenant is ErrNotFound.
func (e *Engine) Steps(ctx context.Context, tenantID, agentID string, after int64, limit int) ([]agentloop.RunStep, error) {
	if _, err := e.Get(ctx, tenantID, agentID); err != nil {
		return nil, err
	}
	return e.store.StepsAfter(ctx, agentID, after, pageSize(limit))
}

// Event is one entry of an agent's feed: a committed step or a change of
// status. ID is the cursor to continue from.
type Event struct {
	ID        int64
	Seq       *int64
	Type      string
	Payload   json.RawMessage
	CreatedAt time.Time
}

// Events returns an agent's feed after a cursor, oldest first. The tenant is
// part of the query, not only of a check before it.
func (e *Engine) Events(ctx context.Context, tenantID, agentID string, after int64, limit int) ([]Event, error) {
	if err := notFoundIfNotUUID(tenantID, agentID); err != nil {
		return nil, err
	}
	if _, err := e.Get(ctx, tenantID, agentID); err != nil {
		return nil, err
	}
	rows, err := e.pool.Query(ctx,
		`SELECT id, seq, type, payload::text, created_at FROM events
		 WHERE tenant_id = $1 AND agent_id = $2 AND id > $3 ORDER BY id LIMIT $4`, tenantID, agentID, after, pageSize(limit))
	if err != nil {
		return nil, fmt.Errorf("workflow: list events: %w", err)
	}
	defer rows.Close()
	out := []Event{}
	for rows.Next() {
		var ev Event
		var p string
		if err := rows.Scan(&ev.ID, &ev.Seq, &ev.Type, &p, &ev.CreatedAt); err != nil {
			return nil, err
		}
		ev.Payload = json.RawMessage(p)
		out = append(out, ev)
	}
	return out, rows.Err()
}
