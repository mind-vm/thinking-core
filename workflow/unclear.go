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
)

// The states of a delivery (EffectRecord.Status).
const (
	EffectPending   = "pending"
	EffectDelivered = "delivered"
	EffectFailed    = "failed"
	EffectCancelled = "cancelled"
	// EffectUnclear is an Unrepeatable effect whose attempt ended without a
	// known outcome. Nothing happens to it until ResolveEffect.
	EffectUnclear = "unclear"
	// EffectBlocked waits for a connection to be signed in again
	// (NeedsConnection).
	EffectBlocked = "blocked"
)

// EffectOutcome is what a person says about an unclear delivery.
type EffectOutcome string

const (
	// EffectPerformed: it happened, record it as delivered.
	EffectPerformed EffectOutcome = "performed"
	// EffectRetry: do it (again). If it had happened after all, it happens
	// twice, and this decision is the record of who took that on.
	EffectRetry EffectOutcome = "retry"
	// EffectAbandon: leave it, whether or not it happened. A customer who was
	// called in the meantime needs no mail.
	EffectAbandon EffectOutcome = "abandon"
	// EffectCancel: CancelEffect took it back before it began. It is no answer
	// to an unclear delivery, so ResolveEffect refuses it.
	EffectCancel EffectOutcome = "cancel"
)

// EffectRecord is one delivery an instance asked for.
type EffectRecord struct {
	ID        string
	AgentID   string
	ScriptSeq int64
	CallIndex int
	Name      string
	Class     string
	// Args are the call's arguments after redaction, as a JSON array.
	Args json.RawMessage
	// Key is what the receiver was handed (Delivery.Key), to look for it there.
	Key            string
	Status         string
	Unrepeatable   bool
	Attempts       int
	LastError      string
	Connection     string // what a blocked one waits for
	CreatedAt      time.Time
	StartedAt      *time.Time // the last attempt, if it is not known to have done nothing
	DeliveredAt    *time.Time
	Decision       EffectOutcome // the last one, empty for none
	DecidedBy      string
	DecisionReason string
	DecidedAt      *time.Time
}

// EffectDecision answers an unclear delivery.
type EffectDecision struct {
	Outcome EffectOutcome
	Reason  string
	Actor   Actor
}

const interruptedText = "the worker stopped during the delivery, so it may or may not have happened"

// settleInterrupted is for a job that got no row to deliver. The row is marked
// if it was left in the middle of an attempt; anything else needs nothing.
func (e *Engine) settleInterrupted(ctx context.Context, job *river.Job[OutboxArgs], id string) error {
	return e.withTx(ctx, func(tx pgx.Tx) error {
		var tenantID, agentID, key, name string
		var seq int64
		var index int
		err := tx.QueryRow(ctx,
			`SELECT tenant_id::text, agent_id::text, idem_key, name, script_seq, call_index FROM outbox
			 WHERE id = $1 AND status = 'pending' AND unrepeatable AND attempt_started_at IS NOT NULL FOR UPDATE`, id).
			Scan(&tenantID, &agentID, &key, &name, &seq, &index)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := endJob(ctx, tx, job); err != nil {
			return err
		}
		return e.markUnclear(ctx, tx, id, tenantID, agentID, key, name, seq, index, interruptedText)
	})
}

// settleUnclear records an attempt that came back without a known outcome. The
// attempt's number keeps one that answers late, after a person had it tried
// again, from calling the newer attempt unclear.
func (e *Engine) settleUnclear(ctx context.Context, job *river.Job[OutboxArgs], attempt int, errText string) error {
	id := job.Args.EffectID
	ctx = context.WithoutCancel(ctx)
	return e.withTx(ctx, func(tx pgx.Tx) error {
		var tenantID, agentID, key, name string
		var seq int64
		var index int
		err := tx.QueryRow(ctx,
			`SELECT tenant_id::text, agent_id::text, idem_key, name, script_seq, call_index FROM outbox
			 WHERE id = $1 AND status = 'pending' AND attempts = $2 FOR UPDATE`, id, attempt).
			Scan(&tenantID, &agentID, &key, &name, &seq, &index)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := endJob(ctx, tx, job); err != nil {
			return err
		}
		return e.markUnclear(ctx, tx, id, tenantID, agentID, key, name, seq, index, errText)
	})
}

// endJob ends a delivery's job together with what is recorded about it. Were it
// still alive when the row can be set going again, the new job would be taken
// for its duplicate and the delivery would lie there until the sweep. nil is no
// job (tests).
func endJob(ctx context.Context, tx pgx.Tx, job *river.Job[OutboxArgs]) error {
	if job == nil {
		return nil
	}
	if _, err := river.JobCompleteTx[*riverpgxv5.Driver](ctx, tx, job); err != nil {
		return fmt.Errorf("workflow: end the delivery job: %w", err)
	}
	return nil
}

// markUnclear is the one place a delivery becomes unclear. The caller holds the
// row's lock.
func (e *Engine) markUnclear(ctx context.Context, tx pgx.Tx, id, tenantID, agentID, key, name string, seq int64, index int, errText string) error {
	if _, err := tx.Exec(ctx, `UPDATE outbox SET status = 'unclear', last_error = $2 WHERE id = $1`, id, errText); err != nil {
		return fmt.Errorf("workflow: mark effect unclear: %w", err)
	}
	return addEvent(ctx, tx, tenantID, agentID, nil, "effect_unclear", map[string]any{
		"id": id, "name": name, "key": key, "error": errText, "seq": seq, "index": index,
	})
}

// ResolveEffect answers an unclear delivery. Who may decide the call may decide
// this. A delivery that is not unclear (any more) is ErrState: a late answer of
// the receiver settles it too, and then there is nothing left to say.
func (e *Engine) ResolveEffect(ctx context.Context, tenantID, effectID string, d EffectDecision) error {
	switch d.Outcome {
	case EffectPerformed, EffectRetry, EffectAbandon:
	default:
		return invalidf("the outcome is %s, %s or %s, got %q", EffectPerformed, EffectRetry, EffectAbandon, d.Outcome)
	}
	if err := notFoundIfNotUUID(tenantID, effectID); err != nil {
		return err
	}
	return e.withTx(ctx, func(tx pgx.Tx) error {
		var agentID, key, name, class, status string
		var seq int64
		var index, attempts int
		err := tx.QueryRow(ctx,
			`SELECT agent_id::text, idem_key, name, class, status, script_seq, call_index, attempts FROM outbox
			 WHERE id = $1 AND tenant_id = $2 FOR UPDATE`, effectID, tenantID).
			Scan(&agentID, &key, &name, &class, &status, &seq, &index, &attempts)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if err := checkDecider(ctx, tx, tenantID, d.Actor, name, class, nil); err != nil {
			return err
		}
		if status != EffectUnclear {
			return fmt.Errorf("%w: the delivery is %s, not unclear", ErrState, status)
		}
		next := map[EffectOutcome]string{EffectPerformed: EffectDelivered, EffectRetry: EffectPending, EffectAbandon: EffectCancelled}[d.Outcome]
		reason := e.opts.Redactor.Apply(d.Reason)
		limit := e.effectMaxAttempts(name)
		if _, err := tx.Exec(ctx,
			`UPDATE outbox SET status = $2, decision = $3, decided_by = $4, decision_reason = $5, decided_at = now(),
			        attempt_started_at = CASE WHEN $2 = 'pending' THEN NULL ELSE attempt_started_at END,
			        attempt_limit = CASE WHEN $2 = 'pending' THEN $6::int ELSE attempt_limit END,
			        delivered_at = CASE WHEN $2 = 'delivered' THEN now() ELSE delivered_at END
			 WHERE id = $1`,
			effectID, next, string(d.Outcome), nullIfEmpty(d.Actor.Name), nullIfEmpty(reason), attempts+limit); err != nil {
			return fmt.Errorf("workflow: resolve effect: %w", err)
		}
		if next == EffectPending {
			if _, err := e.river.InsertTx(ctx, tx, OutboxArgs{EffectID: effectID}, outboxInsertOpts(limit)); err != nil {
				return fmt.Errorf("workflow: enqueue delivery of %s: %w", key, err)
			}
		}
		return addEvent(ctx, tx, tenantID, agentID, nil, "effect_resolved", map[string]any{
			"id": effectID, "name": name, "key": key, "status": d.Outcome, "by": d.Actor.Name, "reason": reason, "seq": seq, "index": index,
		})
	})
}

// CancelEffect takes back a delivery before its first attempt, so that what it
// would have done certainly does not happen. Once an attempt has begun it is
// ErrState, also between two attempts: the first may have got through whatever
// it reported, and "cancelled" would be a promise nobody can keep. Who may
// decide the call may cancel it. The script had its receipt and learns nothing.
func (e *Engine) CancelEffect(ctx context.Context, tenantID, effectID, reason string, actor Actor) error {
	if err := notFoundIfNotUUID(tenantID, effectID); err != nil {
		return err
	}
	return e.withTx(ctx, func(tx pgx.Tx) error {
		var agentID, key, name, class, status string
		var seq int64
		var index, attempts int
		// The worker counts its attempt on this row before it delivers, so
		// under the lock either it finds the row cancelled or we find it begun.
		err := tx.QueryRow(ctx,
			`SELECT agent_id::text, idem_key, name, class, status, script_seq, call_index, attempts FROM outbox
			 WHERE id = $1 AND tenant_id = $2 FOR UPDATE`, effectID, tenantID).
			Scan(&agentID, &key, &name, &class, &status, &seq, &index, &attempts)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if err := checkDecider(ctx, tx, tenantID, actor, name, class, nil); err != nil {
			return err
		}
		if status != EffectPending && status != EffectBlocked {
			return fmt.Errorf("%w: the delivery is already %s", ErrState, status)
		}
		if attempts > 0 {
			return fmt.Errorf("%w: the delivery has begun and may have happened", ErrState)
		}
		reason := e.opts.Redactor.Apply(reason)
		if _, err := tx.Exec(ctx,
			`UPDATE outbox SET status = 'cancelled', connection = NULL, decision = 'cancel', decided_by = $2, decision_reason = $3, decided_at = now() WHERE id = $1`,
			effectID, nullIfEmpty(actor.Name), nullIfEmpty(reason)); err != nil {
			return fmt.Errorf("workflow: cancel effect: %w", err)
		}
		return addEvent(ctx, tx, tenantID, agentID, nil, "effect_resolved", map[string]any{
			"id": effectID, "name": name, "key": key, "status": EffectCancel, "by": actor.Name, "reason": reason, "seq": seq, "index": index,
		})
	})
}

// EffectsPage lists the tenant's deliveries newest first, at most limit; status
// "" lists all. After is the id of the last one seen, empty for the first page.
// An unknown After is ErrNotFound.
func (e *Engine) EffectsPage(ctx context.Context, tenantID, status, after string, limit int) ([]EffectRecord, error) {
	if err := notFoundIfNotUUID(tenantID); err != nil {
		return nil, err
	}
	tail, args := "", []any{tenantID, status, pageSize(limit)}
	if after != "" {
		if err := notFoundIfNotUUID(after); err != nil {
			return nil, err
		}
		var exists bool
		if err := e.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM outbox WHERE tenant_id = $1 AND id = $2)`, tenantID, after).Scan(&exists); err != nil {
			return nil, fmt.Errorf("workflow: list effects: %w", err)
		}
		if !exists {
			return nil, ErrNotFound
		}
		tail, args = `AND (created_at, id) < (SELECT created_at, id FROM outbox WHERE id = $4 AND tenant_id = $1) `, append(args, after)
	}
	rows, err := e.pool.Query(ctx,
		`SELECT id::text, agent_id::text, script_seq, call_index, name, class, args::text, idem_key, status, unrepeatable, attempts,
		        coalesce(last_error, ''), created_at, attempt_started_at, delivered_at,
		        coalesce(decision, ''), coalesce(decided_by, ''), coalesce(decision_reason, ''), decided_at, coalesce(connection, '')
		 FROM outbox WHERE tenant_id = $1 AND ($2 = '' OR status = $2) `+tail+`ORDER BY created_at DESC, id DESC LIMIT $3`, args...)
	if err != nil {
		return nil, fmt.Errorf("workflow: list effects: %w", err)
	}
	defer rows.Close()
	out := []EffectRecord{}
	for rows.Next() {
		var r EffectRecord
		var raw string
		if err := rows.Scan(&r.ID, &r.AgentID, &r.ScriptSeq, &r.CallIndex, &r.Name, &r.Class, &raw, &r.Key, &r.Status, &r.Unrepeatable, &r.Attempts,
			&r.LastError, &r.CreatedAt, &r.StartedAt, &r.DeliveredAt, &r.Decision, &r.DecidedBy, &r.DecisionReason, &r.DecidedAt, &r.Connection); err != nil {
			return nil, err
		}
		// Stored as they were, because Deliver needs them so; nobody else does.
		r.Args = e.redactJSON(json.RawMessage(raw))
		out = append(out, r)
	}
	return out, rows.Err()
}
