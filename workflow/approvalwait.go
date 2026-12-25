package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
)

// maxHandOvers bounds the roles a question is passed on to. More is a chain
// nobody follows.
const maxHandOvers = 5

// waitPlan is what approve() and review() say about a question nobody answers:
// when to remind, whom to ask next, and how long it may be put off. All of it
// is in the script, so that whoever reads the workflow sees it.
type waitPlan struct {
	RemindMs int64      `json:"remind_ms,omitempty"`
	Then     []handOver `json:"then,omitempty"`
	// PostponeMs is how long the question may be postponed, all together. nil
	// is the deadline of the stage once more, zero is not at all.
	PostponeMs *int64 `json:"postpone_ms,omitempty"`
}

// handOver is the next role to ask, with its own deadline.
type handOver struct {
	Role     string `json:"role"`
	TTLMs    int64  `json:"ttl_ms"`
	RemindMs int64  `json:"remind_ms,omitempty"`
}

// stageWait is the deadline and the reminder of a stage, both as durations from
// its start; remind is zero for none.
func (p workflowApprovalPayload) stageWait(stage int, def time.Duration) (ttl, remind time.Duration) {
	ms, rem := p.TTLMs, p.RemindMs
	if stage > 0 && stage <= len(p.Then) {
		ms, rem = p.Then[stage-1].TTLMs, p.Then[stage-1].RemindMs
	}
	ttl, remind = time.Duration(ms)*time.Millisecond, time.Duration(rem)*time.Millisecond
	if ttl <= 0 {
		ttl = def
	}
	if remind >= ttl {
		remind = 0 // only when the engine's default is shorter than the script assumed
	}
	return ttl, remind
}

// postponeLeft is how much further the question may be put off.
func (p workflowApprovalPayload) postponeLeft(stage int, usedMs int64, def time.Duration) time.Duration {
	limit, _ := p.stageWait(stage, def)
	if p.PostponeMs != nil {
		limit = time.Duration(*p.PostponeMs) * time.Millisecond
	}
	return max(limit-time.Duration(usedMs)*time.Millisecond, 0)
}

// planArg reads the plan the library passes as {remind, then, postpone}, with
// durations in milliseconds. It is one argument, and passed only when the
// script says something about it, so that a question asked before there were
// plans still matches its record.
func planArg(fn string, arg any, role string, ttl time.Duration) (waitPlan, error) {
	var p waitPlan
	if arg == nil {
		return p, nil
	}
	m, ok := arg.(map[string]any)
	if !ok {
		return p, fmt.Errorf("%s: remind, then and postpone must come as an object, got %v", fn, arg)
	}
	for k := range m {
		if k != "remind" && k != "then" && k != "postpone" {
			return p, fmt.Errorf("%s: %q is not something to do about an unanswered question; there is remind, then and postpone", fn, k)
		}
	}
	remind := func(v any, ttl time.Duration) (int64, error) {
		if v == nil {
			return 0, nil
		}
		ms, err := waitMs(fn, "remind", v, 1)
		if err == nil && ttl > 0 && ms >= ttl.Milliseconds() {
			err = fmt.Errorf("%s: remind must come before the deadline: %dms is not before %dms", fn, ms, ttl.Milliseconds())
		}
		return ms, err
	}
	var err error
	if p.RemindMs, err = remind(m["remind"], ttl); err != nil {
		return p, err
	}
	if v := m["postpone"]; v != nil {
		ms, err := waitMs(fn, "postpone", v, 0)
		if err != nil {
			return p, err
		}
		p.PostponeMs = &ms
	}
	if m["then"] == nil {
		return p, nil
	}
	list, ok := m["then"].([]any)
	if !ok {
		list = []any{m["then"]}
	}
	if len(list) > maxHandOvers {
		return p, fmt.Errorf("%s: then names %d roles, over the %d a question may be passed on to", fn, len(list), maxHandOvers)
	}
	asked := []string{role}
	for _, v := range list {
		s, ok := v.(map[string]any)
		if !ok {
			return p, fmt.Errorf("%s: then must say who is asked next and how long, like {role: \"lead\", ttl: ms(\"1d\")}, got %v", fn, v)
		}
		for k := range s {
			if k != "role" && k != "ttl" && k != "remind" {
				return p, fmt.Errorf("%s: then has %q; there is role, ttl and remind", fn, k)
			}
		}
		var h handOver
		h.Role, _ = s["role"].(string)
		if !roleName.MatchString(h.Role) {
			return p, fmt.Errorf("%s: the role in then must be a name of 1 to 64 letters, digits, '_', '.' or '-', got %v", fn, s["role"])
		}
		if slices.Contains(asked, h.Role) {
			return p, fmt.Errorf("%s: then passes the question to %s, who was asked before and may still answer", fn, h.Role)
		}
		asked = append(asked, h.Role)
		if h.TTLMs, err = waitMs(fn, "the ttl in then", s["ttl"], 1); err != nil {
			return p, err
		}
		if h.RemindMs, err = remind(s["remind"], time.Duration(h.TTLMs)*time.Millisecond); err != nil {
			return p, err
		}
		p.Then = append(p.Then, h)
	}
	return p, nil
}

func waitMs(fn, what string, v any, least float64) (int64, error) {
	var ms float64
	switch n := v.(type) {
	case int64:
		ms = float64(n)
	case float64:
		ms = n
	default:
		return 0, fmt.Errorf("%s: %s must be a duration like ms(\"1d\"), got %v", fn, what, v)
	}
	if math.IsNaN(ms) || !(ms >= least) || ms > float64(maxApproveTTL.Milliseconds()) {
		return 0, fmt.Errorf("%s: %s must be between %vms and 365 days, got %v", fn, what, least, v)
	}
	return int64(ms), nil
}

// openQuestion is a pending approval under its lock, with its agent.
type openQuestion struct {
	agent       Agent
	payload     workflowApprovalPayload
	status      string
	fn, class   string
	question    string
	seq         int64
	index       int
	role        *string
	roles       []string
	stage       int
	expires     time.Time
	remindAt    *time.Time
	postponedMs int64
}

// lockQuestion takes the agent before the approval: Kill locks in that order,
// and the reverse would let the two wait for each other.
func lockQuestion(ctx context.Context, tx pgx.Tx, tenantID, approvalID string) (openQuestion, error) {
	var q openQuestion
	var agentID, payload string
	err := tx.QueryRow(ctx, `SELECT agent_id::text FROM approvals WHERE id = $1 AND tenant_id = $2`, approvalID, tenantID).Scan(&agentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return q, ErrNotFound
	}
	if err != nil {
		return q, err
	}
	if q.agent, err = lockAgent(ctx, tx, tenantID, agentID); err != nil {
		return q, err
	}
	if err := tx.QueryRow(ctx,
		`SELECT status, func, class, question, script_seq, call_index, role, `+approvalRoles+`, stage, expires_at, remind_at, postponed_ms, payload::text
		 FROM approvals WHERE id = $1 FOR UPDATE`, approvalID).
		Scan(&q.status, &q.fn, &q.class, &q.question, &q.seq, &q.index, &q.role, &q.roles, &q.stage, &q.expires, &q.remindAt, &q.postponedMs, &payload); err != nil {
		return q, err
	}
	// A payload that does not parse has no plan; the question stands anyway.
	_ = json.Unmarshal([]byte(payload), &q.payload)
	return q, nil
}

// approvalRoles is who may answer: NULL for a question the tenant's rules
// decide about.
const approvalRoles = `coalesce(roles, CASE WHEN role IS NOT NULL THEN ARRAY[role] END)`

// runApprovalTimer does what is due for a question nobody has answered: remind,
// hand it to the next role, or let it expire. next is when to look again, zero
// when nothing is left to do.
//
// There is one kind of timer and it always asks the row what is due, never what
// it was set for. A deadline that was postponed is then simply not due yet, and
// a second timer for the same question finds nothing to do.
func (e *Engine) runApprovalTimer(ctx context.Context, tenantID, approvalID string) (next time.Time, err error) {
	err = e.withTx(ctx, func(tx pgx.Tx) error {
		next = time.Time{}
		q, err := lockQuestion(ctx, tx, tenantID, approvalID)
		if err != nil {
			return err
		}
		if q.status != "pending" {
			return nil
		}
		now := e.now()
		next = q.expires
		if q.remindAt != nil && q.remindAt.Before(next) {
			next = *q.remindAt
		}
		if next.After(now) {
			return nil
		}
		// Only of an agent that waits here can the question be answered: a
		// reminder to somebody who would be refused helps nobody.
		if err := waitingAt(q.agent, ReasonApproval, q.seq, q.index); err != nil {
			return err
		}
		if q.expires.After(now) {
			next = q.expires
			if _, err := tx.Exec(ctx, `UPDATE approvals SET remind_at = NULL WHERE id = $1`, approvalID); err != nil {
				return fmt.Errorf("workflow: remind of approval: %w", err)
			}
			return addEvent(ctx, tx, tenantID, q.agent.ID, nil, "approval_reminder", q.event(approvalID, nil))
		}
		if q.stage < len(q.payload.Then) {
			next, err = e.handOver(ctx, tx, tenantID, approvalID, q)
			return err
		}
		next = time.Time{}
		return e.settleApprovalTx(ctx, tx, tenantID, approvalID, "expired", agentloop.ResumeDenied, expiredReason, nil, Actor{Name: "system", Admin: true})
	})
	return next, err
}

func (q openQuestion) event(approvalID string, more map[string]any) map[string]any {
	ev := map[string]any{"approval_id": approvalID, "func": q.fn, "question": q.question, "expires_at": q.expires, "seq": q.seq, "index": q.index}
	if q.role != nil {
		ev["role"] = *q.role
	}
	for k, v := range more {
		ev[k] = v
	}
	return ev
}

// handOver asks the next role as well. It is the same question, so an answer of
// whoever was asked before still counts.
func (e *Engine) handOver(ctx context.Context, tx pgx.Tx, tenantID, approvalID string, q openQuestion) (time.Time, error) {
	from := q.role
	q.stage++
	to := q.payload.Then[q.stage-1].Role
	ttl, remind := q.payload.stageWait(q.stage, e.opts.ApprovalTTL)
	// From now and not from the old deadline: a queue that was down for a day
	// must not use up the time of the person who is only now asked.
	q.role, q.expires, q.remindAt = &to, e.now().Add(ttl), nil
	next := q.expires
	if remind > 0 {
		at := e.now().Add(remind)
		q.remindAt, next = &at, at
	}
	if q.payload.PostponeMs == nil {
		// Without a limit in the script each stage may be put off by its own
		// deadline.
		q.postponedMs = 0
	}
	if _, err := tx.Exec(ctx,
		`UPDATE approvals SET role = $2, roles = $3, stage = $4, expires_at = $5, remind_at = $6, postponed_ms = $7 WHERE id = $1`,
		approvalID, to, append(slices.Clone(q.roles), to), q.stage, q.expires, q.remindAt, q.postponedMs); err != nil {
		return next, fmt.Errorf("workflow: hand over approval: %w", err)
	}
	return next, addEvent(ctx, tx, tenantID, q.agent.ID, nil, "approval_handed_over", q.event(approvalID, map[string]any{"from": from}))
}

// PostponeApproval puts the deadline of an open question off until a point in
// time, and with it the hand-over and the reminder, which keeps its distance to
// the deadline. Who may decide may postpone, up to what the workflow allows
// (postpone in the script; without it the stage's deadline once more), counted
// over all postponements: without a limit any hand-over could be put off
// forever. The script does not notice.
func (e *Engine) PostponeApproval(ctx context.Context, tenantID, approvalID string, until time.Time, reason string, actor Actor) error {
	if err := notFoundIfNotUUID(tenantID, approvalID); err != nil {
		return err
	}
	return e.withTx(ctx, func(tx pgx.Tx) error {
		q, err := lockQuestion(ctx, tx, tenantID, approvalID)
		if err != nil {
			return err
		}
		if err := checkDecider(ctx, tx, tenantID, actor, q.fn, q.class, q.roles); err != nil {
			return err
		}
		if q.status != "pending" {
			return fmt.Errorf("%w: the approval is already %s", ErrState, q.status)
		}
		if err := waitingAt(q.agent, ReasonApproval, q.seq, q.index); err != nil {
			return err
		}
		if !until.After(q.expires) {
			return invalidf("the question is open until %s anyway; postpone it to a later time", q.expires.UTC().Format(time.RFC3339))
		}
		if last := q.expires.Add(q.payload.postponeLeft(q.stage, q.postponedMs, e.opts.ApprovalTTL)); until.After(last) {
			return invalidf("this question can be postponed until %s at the latest", last.UTC().Format(time.RFC3339))
		}
		by := until.Sub(q.expires)
		ttl, remind := q.payload.stageWait(q.stage, e.opts.ApprovalTTL)
		q.remindAt = nil
		if remind > 0 {
			if at := until.Add(remind - ttl); at.After(e.now()) {
				q.remindAt = &at
			}
		}
		q.expires = until
		if _, err := tx.Exec(ctx, `UPDATE approvals SET expires_at = $2, remind_at = $3, postponed_ms = postponed_ms + $4 WHERE id = $1`,
			// Rounded up, or many small steps would go past the limit.
			approvalID, until, q.remindAt, (by + time.Millisecond - 1).Milliseconds()); err != nil {
			return fmt.Errorf("workflow: postpone approval: %w", err)
		}
		if q.remindAt != nil {
			// The timer sleeps until the old deadline, which may be later.
			if _, err := e.river.InsertTx(ctx, tx, ApprovalExpireArgs{ApprovalID: approvalID}, &river.InsertOpts{ScheduledAt: *q.remindAt}); err != nil {
				return fmt.Errorf("workflow: schedule reminder: %w", err)
			}
		}
		return addEvent(ctx, tx, tenantID, q.agent.ID, nil, "approval_postponed", q.event(approvalID, map[string]any{
			"by": actor.Name, "reason": e.opts.Redactor.Apply(reason)}))
	})
}

// withPlan reads the plan of approve() or review() into its payload.
func withPlan(fn string, c sandbox.Call, arg int, p workflowApprovalPayload) (workflowApprovalPayload, error) {
	plan, err := planArg(fn, c.Arg(arg), p.Role, time.Duration(p.TTLMs)*time.Millisecond)
	p.waitPlan = plan
	return p, err
}
