package workflow

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// ErrErased means that an instance's contents were erased. It is an ErrState.
var ErrErased = fmt.Errorf("%w: the contents of this instance were erased", ErrState)

// maxRetentionDays is a hundred years. Forever is no setting at all.
const maxRetentionDays = 36500

// OpenDeliveriesError is why an instance cannot be erased yet: a delivery that
// has not ended needs its arguments, and a person may still have to say what
// became of it. It is an ErrState.
type OpenDeliveriesError struct {
	// Effects are the open deliveries, of the instance and of its agents.
	Effects []OpenDelivery
}

// OpenDelivery names one delivery that is pending, blocked or unclear.
type OpenDelivery struct {
	ID, AgentID, Name, Status string
}

func (o *OpenDeliveriesError) Error() string {
	names := make([]string, len(o.Effects))
	for i, d := range o.Effects {
		names[i] = fmt.Sprintf("%s (%s, %s)", d.Name, d.Status, d.ID)
	}
	return "workflow: deliveries are still open; settle or cancel them first: " + strings.Join(names, ", ")
}

func (o *OpenDeliveriesError) Unwrap() error { return ErrState }

// eraseSQL empties everything a run wrote that can hold what it was about. $1
// is the instance and all agents it started.
//
// What stays says that something happened and how it ended, never what it was
// about: names, times, verdicts, costs, who decided. A text that says why
// something failed goes, and the word 'erased' stands for it where its presence
// is itself the outcome.
var eraseSQL = []string{
	`UPDATE steps SET content = '', tool_args = '{}' WHERE session_id = ANY($1)`,
	`UPDATE sessions SET data = NULL, last_summary = NULL, system_prompt = '' WHERE id = ANY($1)`,
	`DELETE FROM grants WHERE session_id = ANY($1)`,
	// The hash goes too: arguments one can guess can be checked against it.
	`UPDATE pack_calls SET result = 'null', args_hash = '', err = CASE WHEN err = '' THEN '' ELSE 'erased' END WHERE session_id = ANY($1)`,
	`DELETE FROM agent_inbox WHERE agent_id = ANY($1)`,
	`UPDATE inputs SET request = '{}', answer = NULL WHERE agent_id = ANY($1)`,
	`UPDATE signals SET payload = 'null', payload_hash = '', idempotency_key = NULL WHERE agent_id = ANY($1)`,
	// The checksum proves later, to somebody who has the text, that this is
	// the text that was approved.
	`UPDATE approvals SET question = '', reason = '', targets = '{}', script = '', decision_reason = NULL,
	   payload = json_build_object('erased', true, 'sha256', encode(sha256(convert_to(payload::text, 'UTF8')), 'hex')),
	   edits = (SELECT json_object_agg(e.key, NULL) FROM json_each(edits) e)
	 WHERE agent_id = ANY($1)`,
	`UPDATE outbox SET args = '[]', last_error = NULL, decision_reason = NULL WHERE agent_id = ANY($1)`,
	`UPDATE webhook_deliveries SET last_error = NULL WHERE event_id IN (SELECT id FROM events WHERE agent_id = ANY($1))`,
	// By what may stay and not by what must go: an event added later loses its
	// contents until somebody has thought about it.
	`UPDATE events SET payload = coalesce((SELECT json_object_agg(p.key, CASE WHEN p.key IN ('error', 'failure') THEN '"erased"'::json ELSE p.value END)
	   FROM json_each(events.payload) p WHERE p.key IN ('` + strings.Join(keptEventKeys, `', '`) + `')
	     AND NOT (p.key IN ('error', 'failure') AND p.value::text = '""')), '{}')
	 WHERE agent_id = ANY($1)`,
	// River keeps the error of a finished job for days.
	`DELETE FROM river_job WHERE state IN ('completed', 'cancelled', 'discarded')
	   AND (args->>'agent_id' = ANY($1::uuid[]::text[]) OR args->>'effect_id' IN (SELECT id::text FROM outbox WHERE agent_id = ANY($1)))`,
	`UPDATE agents SET output = NULL, suspension = NULL, pending_resume = NULL, foreign_input = NULL, correlation_key = NULL,
	   failure = CASE WHEN failure IS NULL THEN NULL ELSE 'erased' END, erased_at = now() WHERE id = ANY($1)`,
}

// keptEventKeys are the fields of the feed that say what happened and not what
// it was about.
var keptEventKeys = []string{
	"run_id", "seq", "index", "name", "verdict", "line", "col", "sites", "id", "key", "status", "by", "approval_id", "func", "class",
	"role", "from", "to", "expires_at", "edited", "child_id", "stage", "mode", "signal", "timeout_ms", "killed", "input_id", "signal_id",
	"source", "label", "value", "watched", "definition_version", "event", "definition_id", "origin", "origin_ref", "started_by", "slot",
	"from_code_hash", "code_hash", "cause", "error", "failure",
}

// EraseContent erases for good what an ended instance and the agents it started
// were about, and keeps that they ran, when, how they ended and who decided
// what. For a person who asks to be forgotten, the application names the
// instances: the engine knows no persons.
//
// It is refused with ErrState while the instance has not ended, and with an
// OpenDeliveriesError while a delivery is open. An agent goes with the instance
// that started it (ErrInvalid). Erasing twice is nothing.
//
// It cannot reach copies: backups, traces, the application's own logs, what a
// receiver already has, exported scenarios, and for up to 14 days the shadow
// runs and replays made of the instance.
func (e *Engine) EraseContent(ctx context.Context, tenantID, instanceID string, actor Actor) error {
	if err := notFoundIfNotUUID(tenantID, instanceID); err != nil {
		return err
	}
	return e.erase(ctx, tenantID, instanceID, map[string]any{"by": actor.Name, "cause": "request"})
}

func (e *Engine) erase(ctx context.Context, tenantID, instanceID string, event map[string]any) error {
	return e.withTx(ctx, func(tx pgx.Tx) error {
		ag, err := lockAgent(ctx, tx, tenantID, instanceID)
		if err != nil {
			return err
		}
		switch {
		case ag.ParentID != "":
			return invalidf("this agent was started by the instance %s and is erased with it", ag.ParentID)
		case ag.ErasedAt != nil:
			return nil
		case !isEnded(ag.Status):
			return fmt.Errorf("%w: the instance is %s; end it first", ErrState, ag.Status)
		}
		// Their parent has ended, so no agent is added to them any more, and a
		// parent is locked before its children as everywhere.
		rows, err := tx.Query(ctx,
			`WITH RECURSIVE tree AS (SELECT id, 0 AS depth FROM agents WHERE id = $1
			   UNION ALL SELECT c.id, t.depth + 1 FROM agents c JOIN tree t ON c.parent_id = t.id)
			 SELECT id::text FROM tree ORDER BY depth, id`, ag.ID)
		if err != nil {
			return fmt.Errorf("workflow: find the instance's agents: %w", err)
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		for _, id := range ids[1:] {
			child, err := lockAgent(ctx, tx, tenantID, id)
			if err != nil {
				return err
			}
			if !isEnded(child.Status) {
				return fmt.Errorf("%w: the agent %s it started is still %s", ErrState, id, child.Status)
			}
		}
		rows, err = tx.Query(ctx,
			`SELECT id::text, agent_id::text, name, status FROM outbox WHERE agent_id = ANY($1::uuid[]) AND status IN ('pending', 'blocked', 'unclear')
			 ORDER BY created_at, id FOR UPDATE`, ids)
		if err != nil {
			return fmt.Errorf("workflow: find open deliveries: %w", err)
		}
		open, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (OpenDelivery, error) {
			var d OpenDelivery
			return d, r.Scan(&d.ID, &d.AgentID, &d.Name, &d.Status)
		})
		if err != nil {
			return err
		}
		if len(open) > 0 {
			return &OpenDeliveriesError{Effects: open}
		}
		for _, q := range eraseSQL {
			if _, err := tx.Exec(ctx, q, ids); err != nil {
				return fmt.Errorf("workflow: erase contents: %w", err)
			}
		}
		event["agents"] = len(ids)
		return addEvent(ctx, tx, tenantID, ag.ID, nil, "content_erased", event)
	})
}

// Retention is how long the contents of ended instances are kept.
type Retention struct {
	// Definition is the workflow (or agent) it is for, empty for the tenant's
	// default.
	Definition string
	// Days are counted from the end of the instance.
	Days  int
	SetBy string
	SetAt time.Time
}

// Retentions lists the tenant's settings, the default first. No setting keeps
// everything.
func (e *Engine) Retentions(ctx context.Context, tenantID string) ([]Retention, error) {
	if err := notFoundIfNotUUID(tenantID); err != nil {
		return nil, err
	}
	rows, err := e.pool.Query(ctx, `SELECT definition_id, days, set_by, set_at FROM retention WHERE tenant_id = $1 ORDER BY definition_id`, tenantID)
	if err != nil {
		return nil, fmt.Errorf("workflow: list retention: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Retention, error) {
		var x Retention
		return x, r.Scan(&x.Definition, &x.Days, &x.SetBy, &x.SetAt)
	})
	if out == nil {
		out = []Retention{}
	}
	return out, err
}

// SetRetention sets for how many days after its end an instance keeps its
// contents: for one definition, or with an empty name for all that have no
// setting of their own. Zero days removes the setting. It holds for instances
// that have ended already, so a new or shorter one starts erasing within the
// minute. due is how many instances are past their time by then; with dryRun
// nothing is set, and due is what a person should see before it is.
func (e *Engine) SetRetention(ctx context.Context, tenantID, definition string, days int, dryRun bool, actor Actor) (due int, err error) {
	if err := notFoundIfNotUUID(tenantID); err != nil {
		return 0, err
	}
	if days < 0 || days > maxRetentionDays {
		return 0, invalidf("days must be between 1 and %d, or 0 to remove the setting", maxRetentionDays)
	}
	if definition != "" {
		// A misspelt name would be a deadline that never comes.
		if _, err := loadDefinition(ctx, e.pool, tenantID, definition, 0); err != nil {
			return 0, err
		}
	}
	errDry := errors.New("dry run")
	err = e.withTx(ctx, func(tx pgx.Tx) error {
		var err error
		if days == 0 {
			_, err = tx.Exec(ctx, `DELETE FROM retention WHERE tenant_id = $1 AND definition_id = $2`, tenantID, definition)
		} else {
			_, err = tx.Exec(ctx,
				`INSERT INTO retention (tenant_id, definition_id, days, set_by) VALUES ($1, $2, $3, $4)
				 ON CONFLICT (tenant_id, definition_id) DO UPDATE SET days = excluded.days, set_by = excluded.set_by, set_at = now()`,
				tenantID, definition, days, actor.Name)
		}
		if err != nil {
			return fmt.Errorf("workflow: set retention: %w", err)
		}
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM (`+overdueSQL+`) o WHERE o.tenant_id = $2`, e.now(), tenantID).Scan(&due); err != nil {
			return fmt.Errorf("workflow: count what is due: %w", err)
		}
		if dryRun {
			return errDry // rolls the setting back
		}
		return nil
	})
	if errors.Is(err, errDry) {
		err = nil
	}
	return due, err
}

// overdueSQL finds the instances whose time has passed at $1. updated_at of an
// ended instance is its end.
const overdueSQL = `SELECT a.id, a.tenant_id, a.updated_at FROM agents a
	JOIN LATERAL (SELECT days FROM retention r WHERE r.tenant_id = a.tenant_id AND r.definition_id IN (a.definition_id, '')
	              ORDER BY r.definition_id DESC LIMIT 1) r ON true
	WHERE a.parent_id IS NULL AND a.erased_at IS NULL AND a.status IN ('completed', 'failed', 'killed')
	  AND a.updated_at < $1::timestamptz - make_interval(days => r.days)`

// eraseBatch bounds what one sweep erases, so that a first setting on years of
// instances is worked off over many sweeps and holds up nothing else.
const eraseBatch = 200

// eraseOverdue erases what is past its time. An instance with an open delivery
// stays until that is settled; the next sweep finds it again.
func (e *Engine) eraseOverdue(ctx context.Context) (int, error) {
	n := 0
	// Pages by id, or a batch full of instances that cannot be erased yet would
	// be all that is ever looked at.
	for after := "00000000-0000-0000-0000-000000000000"; n < eraseBatch; {
		rows, err := e.pool.Query(ctx, `SELECT o.id::text, o.tenant_id::text FROM (`+overdueSQL+`) o WHERE o.id > $2 ORDER BY o.id LIMIT $3`, e.now(), after, eraseBatch)
		if err != nil {
			return n, fmt.Errorf("workflow: find overdue instances: %w", err)
		}
		type inst struct{ id, tenant string }
		due, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (inst, error) {
			var x inst
			return x, r.Scan(&x.id, &x.tenant)
		})
		if err != nil || len(due) == 0 {
			return n, err
		}
		for _, x := range due {
			after = x.id
			switch err := e.erase(ctx, x.tenant, x.id, map[string]any{"by": "system", "cause": "retention"}); {
			case err == nil:
				n++
			case errors.Is(err, ErrState), errors.Is(err, ErrNotFound):
			default:
				return n, err
			}
		}
	}
	return n, nil
}
