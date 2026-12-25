package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/mind-vm/thinking-core/redact"
	"github.com/mind-vm/thinking-core/sandbox"
)

// Approval is a question to a person: may this call run. It is made in the
// commit that stores the suspension it answers.
type Approval struct {
	ID        string
	AgentID   string
	ScriptSeq int64
	CallIndex int
	Func      string
	Class     string
	// Role is who the question was addressed to (approve() in a workflow);
	// empty when the tenant's approver rules decide.
	Role string
	// Roles are all who may answer: Role, and whoever was asked before it was
	// handed over.
	Roles    []string
	Question string
	Reason   string
	Targets  []string
	// Payload is the suspension's payload after redaction, arguments
	// included: what the approver sees of the call.
	Payload json.RawMessage
	// Script is the script the call belongs to, as the model wrote it.
	Script string
	// Editable are the fields of the data the person may change with a yes,
	// and nil unless the question is a review(). Edits is what they changed.
	Editable []string
	// Confirm are the fields a yes vouches for: a send to exactly these values
	// does not ask again in this instance. Show them prominently.
	Confirm        []string
	Edits          json.RawMessage
	Status         string
	DecidedBy      string
	DecisionReason string
	CreatedAt      time.Time
	ExpiresAt      time.Time
	// PostponableUntil is the latest ExpiresAt PostponeApproval accepts, and nil
	// when the question is settled or cannot be put off (any more).
	PostponableUntil *time.Time
	DecidedAt        *time.Time
}

// Input is an ask() waiting for a person's answer.
type Input struct {
	ID         string
	AgentID    string
	ScriptSeq  int64
	CallIndex  int
	Request    json.RawMessage
	Status     string
	Answer     json.RawMessage
	AnsweredBy string
	CreatedAt  time.Time
	AnsweredAt *time.Time
}

// redactJSON runs the engine's redactor over stored JSON. The suspension in
// StepResult is not redacted by the loop (only the step it writes is), and
// what lands in these tables is shown to people and read by other systems.
// Redaction works on bytes, so a result that no longer parses is replaced
// whole: a broken document must not be kept in a json column, and the raw
// value must not be kept instead.
func (e *Engine) redactJSON(raw json.RawMessage) json.RawMessage {
	return redactJSONWith(e.opts.Redactor, raw)
}

// redactJSONWith is redactJSON for a caller with no Engine: a simulation
// must store what the engine would, or the taint check would read different
// text in the two.
func redactJSONWith(r *redact.Redactor, raw json.RawMessage) json.RawMessage {
	if out, err := redactJSONValues(r, raw); err == nil {
		return out
	}
	return redactJSONWhole(r, raw)
}

// redactJSONValues redacts each string, key and number of a document on its
// own and writes it back, so a secret that is not inside a string (a number)
// cannot break the document and cost the reader the rest of it. A number the
// redactor changes becomes the redacted string.
func redactJSONValues(r *redact.Redactor, raw json.RawMessage) (json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	// Two keys the redactor makes equal would drop one entry silently, which
	// loses a source; the caller gets an error instead.
	merged := false
	var walk func(any) any
	walk = func(v any) any {
		switch x := v.(type) {
		case string:
			return r.Apply(x)
		case json.Number:
			if s := r.Apply(x.String()); s != x.String() {
				return s
			}
			return x
		case []any:
			for i := range x {
				x[i] = walk(x[i])
			}
			return x
		case map[string]any:
			out := make(map[string]any, len(x))
			for k, e := range x {
				rk := r.Apply(k)
				if _, dup := out[rk]; dup {
					merged = true
				}
				out[rk] = walk(e)
			}
			return out
		}
		return v
	}
	out, err := json.Marshal(walk(v))
	if err != nil {
		return nil, err
	}
	if merged {
		return nil, errors.New("redaction merged object keys")
	}
	return out, nil
}

func redactJSONWhole(r *redact.Redactor, raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return json.RawMessage(`null`)
	}
	out := r.ApplyBytes(append([]byte(nil), raw...))
	if !json.Valid(out) {
		return json.RawMessage(`"[redacted]"`)
	}
	return out
}

// onSuspended is where the records a person acts on are made, in the commit
// that stores the suspension: an approval to decide, an input to answer.
// Making them in the same transaction is what guarantees that an agent that
// waits has something to wait for, and that a crash between the two cannot
// leave it waiting for nothing.
func (e *Engine) onSuspended(ctx context.Context, tx pgx.Tx, ag Agent, s *sandbox.Suspension) error {
	switch s.Reason {
	case sandbox.SuspendApproval, sandbox.SuspendReview:
		return e.openApproval(ctx, tx, ag, s)
	case sandbox.SuspendInput:
		return e.openInput(ctx, tx, ag, s)
	}
	return nil
}

func (e *Engine) openApproval(ctx context.Context, tx pgx.Tx, ag Agent, s *sandbox.Suspension) error {
	payload := e.redactJSON(s.Payload)
	var p workflowApprovalPayload
	// A payload that does not parse still deserves a question: the call's
	// name is known from the suspension itself.
	_ = json.Unmarshal(payload, &p)
	if p.Func == "" {
		p.Func = s.Call.Name
	}
	var script string
	err := tx.QueryRow(ctx, `SELECT content FROM steps WHERE session_id = $1 AND seq = $2`, ag.ID, s.Call.Seq).Scan(&script)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("workflow: read script of approval: %w", err)
	}
	script = e.opts.Redactor.Apply(script)

	ttl, remind := p.stageWait(0, e.opts.ApprovalTTL)
	expires := e.now().Add(ttl)
	timer := expires
	var remindAt *time.Time
	if remind > 0 {
		timer = e.now().Add(remind)
		remindAt = &timer
	}
	var roles []string
	if p.Role != "" {
		roles = []string{p.Role}
	}
	var editable []string
	if p.Review {
		editable = nonNil(p.Editable) // empty is a review without fields to change
	}
	var id string
	err = tx.QueryRow(ctx,
		`INSERT INTO approvals (tenant_id, agent_id, script_seq, call_index, func, class, question, reason, targets, payload, script, expires_at, status, role, editable, roles, remind_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10::json, $11, $12, 'pending', $13, $14, $15, $16)
		 ON CONFLICT (agent_id, script_seq, call_index) DO NOTHING
		 RETURNING id::text`,
		ag.TenantID, ag.ID, s.Call.Seq, s.Call.Index, p.Func, p.Class, p.Question, p.Reason, nonNil(p.Targets),
		string(payload), script, expires, nullIfEmpty(p.Role), editable, roles, remindAt).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		// The same call suspended again (a repair that re-derived the
		// suspension): the question already exists and so does its timer.
		return nil
	}
	if err != nil {
		return fmt.Errorf("workflow: insert approval: %w", err)
	}
	// The timer is a job, so that an approval nobody answers ends the wait
	// even if every process restarted in between.
	if _, err := e.river.InsertTx(ctx, tx, ApprovalExpireArgs{ApprovalID: id}, &river.InsertOpts{ScheduledAt: timer}); err != nil {
		return fmt.Errorf("workflow: schedule approval expiry: %w", err)
	}
	ev := map[string]any{
		"approval_id": id, "func": p.Func, "class": p.Class, "question": p.Question, "expires_at": expires,
		"seq": s.Call.Seq, "index": s.Call.Index,
	}
	if p.Role != "" {
		ev["role"] = p.Role
	}
	return addEvent(ctx, tx, ag.TenantID, ag.ID, nil, "approval", ev)
}

func (e *Engine) openInput(ctx context.Context, tx pgx.Tx, ag Agent, s *sandbox.Suspension) error {
	req := e.redactJSON(s.Payload)
	var id string
	err := tx.QueryRow(ctx,
		`INSERT INTO inputs (tenant_id, agent_id, script_seq, call_index, request, status)
		 VALUES ($1, $2, $3, $4, $5::json, 'pending')
		 ON CONFLICT (agent_id, script_seq, call_index) DO NOTHING
		 RETURNING id::text`,
		ag.TenantID, ag.ID, s.Call.Seq, s.Call.Index, string(req)).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("workflow: insert input: %w", err)
	}
	return addEvent(ctx, tx, ag.TenantID, ag.ID, nil, "input", map[string]any{"input_id": id, "request": req})
}
