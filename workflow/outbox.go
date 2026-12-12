package workflow

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
)

// QueueEffects is the River queue outbox_effect jobs run in. Its own queue
// keeps a slow receiver from holding the slots agents advance in.
const QueueEffects = "effects"

// OutboxArgs is the job that delivers one outbox row.
type OutboxArgs struct {
	EffectID string `json:"effect_id" river:"unique"`
}

func (OutboxArgs) Kind() string { return "outbox_effect" }

// enqueueEffects writes the intents the phase staged and the jobs that
// deliver them, in the phase's own commit transaction. A row that exists
// already (this call was queued by an earlier commit) is left alone: it is
// the same effect, and its job exists.
func (e *Engine) enqueueEffects(ctx context.Context, tx pgx.Tx, ag Agent, items []stagedEffect) error {
	for _, it := range items {
		key := effectKey(ag.ID, it.Seq, it.Index)
		var id string
		err := tx.QueryRow(ctx,
			`INSERT INTO outbox (tenant_id, agent_id, script_seq, call_index, name, args, idem_key, status)
			 VALUES ($1, $2, $3, $4, $5, $6::json, $7, 'pending')
			 ON CONFLICT DO NOTHING RETURNING id::text`,
			ag.TenantID, ag.ID, it.Seq, it.Index, it.Name, string(it.Args), key).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return fmt.Errorf("workflow: queue effect %s: %w", key, err)
		}
		attempts := e.opts.Effects[it.Name].MaxAttempts
		if attempts == 0 {
			attempts = defaultEffectAttempts
		}
		if _, err := e.river.InsertTx(ctx, tx, OutboxArgs{EffectID: id}, &river.InsertOpts{Queue: QueueEffects, MaxAttempts: attempts}); err != nil {
			return fmt.Errorf("workflow: enqueue delivery of %s: %w", key, err)
		}
		if err := addEvent(ctx, tx, ag.TenantID, ag.ID, nil, "effect_queued", map[string]any{
			"id": id, "name": it.Name, "key": key,
		}); err != nil {
			return err
		}
	}
	return nil
}

// effectBackoff is the wait before attempt n+1. Doubling from five seconds
// to ten minutes: a receiver that is down is not helped by being asked often.
func (e *Engine) effectBackoff(attempt int) time.Duration {
	if e.opts.EffectBackoff != nil {
		return e.opts.EffectBackoff(attempt)
	}
	d := 5 * time.Second
	for i := 1; i < attempt && d < 10*time.Minute; i++ {
		d *= 2
	}
	return min(d, 10*time.Minute)
}

type outboxWorker struct {
	river.WorkerDefaults[OutboxArgs]
	e *Engine
}

func (w *outboxWorker) NextRetry(job *river.Job[OutboxArgs]) time.Time {
	return time.Now().Add(w.e.effectBackoff(job.Attempt))
}

// Work delivers one row. The delivery runs outside any transaction, so a slow
// receiver holds no lock; what it costs is that the row can say pending for
// an effect that happened, if the worker dies in between. That is the
// at-least-once the Key is for.
func (w *outboxWorker) Work(ctx context.Context, job *river.Job[OutboxArgs]) error {
	e := w.e
	var (
		tenantID, agentID, name, args, key string
		attempt                            int
	)
	// Counted before the delivery, so an attempt that killed its worker still
	// counts toward MaxAttempts and a poison effect cannot be retried forever.
	err := e.pool.QueryRow(ctx,
		`UPDATE outbox SET attempts = attempts + 1 WHERE id = $1 AND status = 'pending'
		 RETURNING tenant_id::text, agent_id::text, name, args::text, idem_key, attempts`,
		job.Args.EffectID).Scan(&tenantID, &agentID, &name, &args, &key, &attempt)
	if errors.Is(err, pgx.ErrNoRows) {
		// Delivered by an earlier attempt, cancelled by a kill, or gone
		// with its agent.
		return nil
	}
	if err != nil {
		return err
	}

	var derr error
	if ef, ok := e.opts.Effects[name]; !ok {
		derr = Permanent(fmt.Errorf("%s: %w", name, errNoEffect))
	} else {
		derr = e.deliver(ctx, ef, Delivery{
			Key: key, TenantID: tenantID, AgentID: agentID, Name: name, Args: []byte(args), Attempt: attempt,
		})
	}
	if derr == nil {
		return e.settleEffect(ctx, job.Args.EffectID, tenantID, agentID, key, name, "delivered", "", "effect_delivered")
	}
	if ctx.Err() != nil {
		// The process is going away; nothing is known about the outcome, and
		// a half-recorded failure would only hide that. The job comes back.
		return ctx.Err()
	}

	msg := e.opts.Redactor.Apply(derr.Error())
	var perm permanentError
	if errors.As(derr, &perm) || job.Attempt >= job.MaxAttempts {
		if err := e.settleEffect(ctx, job.Args.EffectID, tenantID, agentID, key, name, "failed", msg, "effect_failed"); err != nil {
			return err
		}
		return river.JobCancel(derr)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE outbox SET last_error = $2 WHERE id = $1 AND status = 'pending'`, job.Args.EffectID, msg); err != nil {
		e.log.Warn("workflow: could not record an effect's error", "effect", key, "error", err)
	}
	return derr
}

// deliver calls Deliver under the effect timeout, turning a panic into an
// error: a receiver's bug must cost one attempt, not the worker.
func (e *Engine) deliver(ctx context.Context, ef Effect, d Delivery) (err error) {
	ctx, cancel := context.WithTimeout(ctx, e.opts.EffectTimeout)
	defer cancel()
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("delivery panicked: %v", r)
		}
	}()
	return ef.Deliver(ctx, d)
}

// settleEffect records the end of a delivery with its event. Only a row that
// is still pending changes: a kill that cancelled it while the receiver was
// being called wins, and says nothing more.
func (e *Engine) settleEffect(ctx context.Context, id, tenantID, agentID, key, name, status, errText, event string) error {
	ctx = context.WithoutCancel(ctx)
	return e.withTx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			`UPDATE outbox SET status = $2, last_error = nullif($3, ''),
			        delivered_at = CASE WHEN $2 = 'delivered' THEN now() END
			 WHERE id = $1 AND status = 'pending'`, id, status, errText)
		if err != nil {
			return fmt.Errorf("workflow: settle effect: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return nil
		}
		payload := map[string]any{"id": id, "name": name, "key": key}
		if errText != "" {
			payload["error"] = errText
		}
		return addEvent(ctx, tx, tenantID, agentID, nil, event, payload)
	})
}
