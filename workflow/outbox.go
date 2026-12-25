package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// QueueEffects is the River queue outbox_effect jobs run in. Its own queue
// keeps a slow receiver from holding the slots agents advance in.
const QueueEffects = "effects"

// OutboxArgs is the job that delivers one outbox row.
type OutboxArgs struct {
	EffectID string `json:"effect_id" river:"unique"`
}

func (OutboxArgs) Kind() string { return "outbox_effect" }

// errDiverged means a script re-ran differently from the run that committed
// one of its effects. Retrying would diverge the same way, and delivering
// either side would be a lie to the script or to the world.
var errDiverged = errors.New("the script diverged from an effect it already committed")

func sameJSON(a, b string) bool {
	var x, y any
	if json.Unmarshal([]byte(a), &x) != nil || json.Unmarshal([]byte(b), &y) != nil {
		return a == b
	}
	return reflect.DeepEqual(x, y)
}

func (e *Engine) effectMaxAttempts(name string) int {
	if n := e.opts.Effects[name].MaxAttempts; n > 0 {
		return n
	}
	return defaultEffectAttempts
}

// outboxInsertOpts makes the job unique per row while one is live, so the
// sweep can offer a row again without ever doubling a delivery. Options passed
// to InsertTx replace the args' own, hence spelled out here.
func outboxInsertOpts(maxAttempts int) *river.InsertOpts {
	return &river.InsertOpts{
		Queue:       QueueEffects,
		MaxAttempts: maxAttempts,
		UniqueOpts: river.UniqueOpts{
			ByArgs: true,
			ByState: []rivertype.JobState{
				rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning,
				rivertype.JobStateRetryable, rivertype.JobStateScheduled,
			},
		},
	}
}

// sweepOutbox re-offers pending rows that have no live job: River discards a
// job whose worker died on its last attempt, and nothing else would ever
// deliver that row. A row past its attempts is failed instead. Attempts are
// not reset: the new job gets only what is left, so the sweep cannot turn a
// poison effect into an endless one. The grace period keeps it off rows whose
// job is merely being committed or rescued.
func (e *Engine) sweepOutbox(ctx context.Context) (int, error) {
	n := 0
	err := e.withTx(ctx, func(tx pgx.Tx) error {
		n = 0
		rows, err := tx.Query(ctx,
			`SELECT o.id::text, o.tenant_id::text, o.agent_id::text, o.name, o.idem_key, o.attempts, o.script_seq, o.call_index,
			        o.unrepeatable AND o.attempt_started_at IS NOT NULL, o.attempt_limit FROM outbox o
			 WHERE o.status = 'pending' AND o.created_at < $1
			   AND NOT EXISTS (SELECT 1 FROM river_job j WHERE j.kind = 'outbox_effect' AND j.args->>'effect_id' = o.id::text AND `+liveJob+`)
			 ORDER BY o.created_at LIMIT 500 FOR UPDATE OF o SKIP LOCKED`, e.now().Add(-(e.opts.EffectTimeout + time.Minute)))
		if err != nil {
			return err
		}
		type row struct {
			id, tenant, agent, name, key string
			attempts                     int
			seq                          int64
			index                        int
			interrupted                  bool
			limit                        *int
		}
		pending, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
			var x row
			return x, r.Scan(&x.id, &x.tenant, &x.agent, &x.name, &x.key, &x.attempts, &x.seq, &x.index, &x.interrupted, &x.limit)
		})
		if err != nil {
			return err
		}
		for _, r := range pending {
			if r.interrupted {
				if err := e.markUnclear(ctx, tx, r.id, r.tenant, r.agent, r.key, r.name, r.seq, r.index, interruptedText); err != nil {
					return err
				}
				continue
			}
			left := e.effectMaxAttempts(r.name) - r.attempts
			if r.limit != nil {
				left = *r.limit - r.attempts
			}
			if left <= 0 {
				const msg = "delivery attempts ran out without an answer (the worker died on the last one)"
				if _, err := tx.Exec(ctx, `UPDATE outbox SET status = 'failed', last_error = $2 WHERE id = $1`, r.id, msg); err != nil {
					return err
				}
				if err := addEvent(ctx, tx, r.tenant, r.agent, nil, "effect_failed", map[string]any{
					"id": r.id, "name": r.name, "key": r.key, "error": msg, "seq": r.seq, "index": r.index,
				}); err != nil {
					return err
				}
				continue
			}
			res, err := e.river.InsertTx(ctx, tx, OutboxArgs{EffectID: r.id}, outboxInsertOpts(left))
			if err != nil {
				return err
			}
			if !res.UniqueSkippedAsDuplicate {
				n++
			}
		}
		return nil
	})
	return n, err
}

// enqueueEffects writes the intents the phase staged and the jobs that
// deliver them, in the phase's own commit transaction. A row that exists
// already (this call was queued by an earlier commit) is left alone: it is
// the same effect, and its job exists.
func (e *Engine) enqueueEffects(ctx context.Context, tx pgx.Tx, ag Agent, items []stagedEffect) error {
	for _, it := range items {
		key := effectKey(ag.ID, it.Seq, it.Index)
		var id string
		err := tx.QueryRow(ctx,
			`INSERT INTO outbox (tenant_id, agent_id, script_seq, call_index, name, args, idem_key, status, unrepeatable, class)
			 VALUES ($1, $2, $3, $4, $5, $6::json, $7, 'pending', $8, $9)
			 ON CONFLICT DO NOTHING RETURNING id::text`,
			ag.TenantID, ag.ID, it.Seq, it.Index, it.Name, string(it.Args), key,
			e.opts.Effects[it.Name].Unrepeatable, e.opts.Effects[it.Name].Class.String()).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			// Queued by an earlier commit. The same call again is the replay
			// of a script, and nothing is owed; a different one means the
			// script is no longer the one that got that receipt.
			var name, args string
			if err := tx.QueryRow(ctx,
				`SELECT name, args::text FROM outbox WHERE agent_id = $1 AND script_seq = $2 AND call_index = $3`,
				ag.ID, it.Seq, it.Index).Scan(&name, &args); err != nil {
				return fmt.Errorf("workflow: read queued effect %s: %w", key, err)
			}
			if name != it.Name || !sameJSON(args, string(it.Args)) {
				return fmt.Errorf("%w: call %d of the script at step %d is now %s%s, but %s%s was already queued under that receipt",
					errDiverged, it.Index, it.Seq, it.Name, it.Args, name, args)
			}
			continue
		}
		if err != nil {
			return fmt.Errorf("workflow: queue effect %s: %w", key, err)
		}
		if _, err := e.river.InsertTx(ctx, tx, OutboxArgs{EffectID: id}, outboxInsertOpts(e.effectMaxAttempts(it.Name))); err != nil {
			return fmt.Errorf("workflow: enqueue delivery of %s: %w", key, err)
		}
		if err := addEvent(ctx, tx, ag.TenantID, ag.ID, nil, "effect_queued", map[string]any{
			"id": id, "name": it.Name, "key": key, "seq": it.Seq, "index": it.Index,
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
// at-least-once the Key is for, and for an Unrepeatable effect the reason to
// ask a person instead (see markUnclear).
func (w *outboxWorker) Work(ctx context.Context, job *river.Job[OutboxArgs]) error {
	e := w.e
	var (
		tenantID, agentID, name, args, key string
		attempt, index                     int
		seq, mark                          int64
		unrepeatable                       bool
	)
	// Counted before the delivery, so an attempt that killed its worker still
	// counts toward MaxAttempts and a poison effect cannot be retried forever.
	err := e.pool.QueryRow(ctx,
		// The start of an attempt is committed before the attempt, so that the
		// next one can tell that this one may have got through. A row that was
		// left in the middle and must not be repeated is not taken.
		`UPDATE outbox SET attempts = attempts + 1, attempt_started_at = now()
		 WHERE id = $1 AND status = 'pending' AND NOT (unrepeatable AND attempt_started_at IS NOT NULL)
		 RETURNING tenant_id::text, agent_id::text, name, args::text, idem_key, attempts, script_seq, call_index, unrepeatable,
		   (SELECT coalesce(max(ready_seq), 0) FROM connections c WHERE c.tenant_id = outbox.tenant_id)`,
		job.Args.EffectID).Scan(&tenantID, &agentID, &name, &args, &key, &attempt, &seq, &index, &unrepeatable, &mark)
	if errors.Is(err, pgx.ErrNoRows) {
		// Delivered by an earlier attempt, cancelled by a kill, gone with its
		// agent, or left in the middle of an attempt.
		return e.settleInterrupted(ctx, job.Args.EffectID)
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
		return e.settleEffect(ctx, job.Args.EffectID, tenantID, agentID, key, name, seq, index, "delivered", "", "effect_delivered")
	}
	var ce connectionError
	if errors.As(derr, &ce) {
		again, err := e.blockEffect(ctx, job, attempt, mark, ce)
		if err == nil && again {
			return river.JobSnooze(0)
		}
		return err
	}
	msg := e.opts.Redactor.Apply(derr.Error())
	var (
		perm permanentError
		not  notPerformedError
	)
	nothingHappened := errors.As(derr, &perm) || errors.As(derr, &not)
	if unrepeatable && !nothingHappened {
		// Before the check for a process that is going away: the next one would
		// find the same unanswered question.
		if err := e.settleUnclear(ctx, job.Args.EffectID, attempt, msg); err != nil {
			return err
		}
		return river.JobCancel(derr)
	}
	if nothingHappened {
		// Without this the next attempt would take this one for interrupted.
		// The attempt's number keeps a late answer from clearing a newer one.
		if _, err := e.pool.Exec(context.WithoutCancel(ctx),
			`UPDATE outbox SET attempt_started_at = NULL WHERE id = $1 AND attempts = $2`, job.Args.EffectID, attempt); err != nil {
			return fmt.Errorf("workflow: record that %s did not happen: %w", key, err)
		}
	}
	if ctx.Err() != nil {
		// The process is going away; nothing is known about the outcome, and
		// a half-recorded failure would only hide that. The job comes back.
		return ctx.Err()
	}

	if errors.As(derr, &perm) || job.Attempt >= job.MaxAttempts {
		if err := e.settleEffect(ctx, job.Args.EffectID, tenantID, agentID, key, name, seq, index, "failed", msg, "effect_failed"); err != nil {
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
	ctx, span := e.tracer.Start(ctx, spanEffectDeliver, trace.WithAttributes(
		attribute.String("workflow.tenant_id", d.TenantID),
		attribute.String("workflow.agent_id", d.AgentID),
		attribute.String("workflow.effect.name", d.Name),
		attribute.Int("workflow.attempt", d.Attempt),
	))
	// Ends after the recover below has turned a panic into err, so the span
	// reports what the attempt cost; Args are never attributes.
	defer func() { e.failSpan(span, err); span.End() }()
	ctx, cancel := context.WithTimeout(ctx, e.opts.EffectTimeout)
	defer cancel()
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("delivery panicked: %v", r)
		}
	}()
	return ef.Deliver(ctx, d)
}

// settleEffect records the end of a delivery with its event. A delivery that
// happened is recorded over a kill's cancellation, because the kill could not
// recall a call already in progress and the row must not say otherwise; and over
// unclear, because it is the answer to that question. A
// failure is only recorded on a pending row: a cancelled one stays cancelled.
func (e *Engine) settleEffect(ctx context.Context, id, tenantID, agentID, key, name string, seq int64, index int, status, errText, event string) error {
	ctx = context.WithoutCancel(ctx)
	return e.withTx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			`UPDATE outbox SET status = $2, last_error = nullif($3, ''),
			        delivered_at = CASE WHEN $2 = 'delivered' THEN now() END
			 WHERE id = $1 AND (status = 'pending' OR ($2 = 'delivered' AND status IN ('cancelled', 'unclear')))`, id, status, errText)
		if err != nil {
			return fmt.Errorf("workflow: settle effect: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return nil
		}
		payload := map[string]any{"id": id, "name": name, "key": key, "seq": seq, "index": index}
		if errText != "" {
			payload["error"] = errText
		}
		return addEvent(ctx, tx, tenantID, agentID, nil, event, payload)
	})
}
