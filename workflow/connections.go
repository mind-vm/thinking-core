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

	"github.com/mind-vm/thinking-core/sandbox"
)

// waitModeConnection is the wait of a call that failed with NeedsConnection. It
// is an event wait like signal(), but no script asks for it: the call itself
// runs again when the wait ends.
const waitModeConnection = "connection"

// maxConnectionName bounds a connection's name; it is a key, not a text.
const maxConnectionName = 200

type connectionError struct {
	name string
	err  error
}

func (c connectionError) Error() string {
	return fmt.Sprintf("the connection %s has to be signed in again: %v", c.name, c.err)
}

// Unwrap gives the gate a suspension to find, so that a handler needs no more
// than to return the error.
func (c connectionError) Unwrap() []error {
	return []error{c.err, sandbox.Suspend(sandbox.SuspendEvent, waitPayload{Mode: waitModeConnection, Connection: c.name, Error: c.err.Error()})}
}

// NeedsConnection marks the error of a call or a delivery that failed because
// the named connection has to be signed in again (an expired token, a revoked
// consent). The agent waits, or the delivery is held back, until
// Engine.ConnectionReady names the connection; then the same call is made again.
// The script sees none of it.
//
// Return it only while certainly nothing has happened, because the call is
// repeated. The name is the application's own; the engine keeps no credentials.
func NeedsConnection(connection string, err error) error {
	if err == nil {
		return nil
	}
	if connection == "" || len(connection) > maxConnectionName {
		return fmt.Errorf("%w (and the connection it needs has no usable name: %q)", err, truncate(connection, 40))
	}
	return connectionError{connection, err}
}

// A connection's end of the wait races with its beginning: the person may sign
// in while the call that failed is still being recorded as waiting. Two rules
// close the gap. Whoever records a wait first notes, before the call, how often
// the tenant has heard "ready" (readyMark), and does not wait if this
// connection has been named since. And both write the connection's row: a
// ConnectionReady is counted only when no wait for it is halfway recorded, and
// looks for waiters only after that, so it finds each one or was seen by it.

// readyMark is how many times the tenant has been told that a connection works.
const readyMarkSQL = `(SELECT coalesce(max(ready_seq), 0) FROM connections WHERE tenant_id = $1)`

// mustWait records in tx that something needs the connection, and reports
// whether it has to wait. first says that nobody needed it before.
func (e *Engine) mustWait(ctx context.Context, tx pgx.Tx, tenantID, connection string, mark int64) (wait, first bool, err error) {
	// Written before it is read: the write holds the row until this transaction
	// ends, also where it changes nothing, and that is what a ConnectionReady
	// waits for.
	tag, err := tx.Exec(ctx,
		`INSERT INTO connections (tenant_id, name, needed, needed_at) VALUES ($1, $2, true, now())
		 ON CONFLICT (tenant_id, name) DO UPDATE SET needed = true, needed_at = now()
		 WHERE NOT connections.needed AND connections.ready_seq <= $3`, tenantID, connection, mark)
	if err != nil {
		return false, false, fmt.Errorf("workflow: record connection: %w", err)
	}
	var seq int64
	if err := tx.QueryRow(ctx, `SELECT ready_seq FROM connections WHERE tenant_id = $1 AND name = $2`, tenantID, connection).Scan(&seq); err != nil {
		return false, false, fmt.Errorf("workflow: read connection: %w", err)
	}
	return seq <= mark, tag.RowsAffected() == 1, nil
}

func (e *Engine) connectionNeededEvent(ctx context.Context, tx pgx.Tx, tenantID, agentID, connection, name, errText string, seq int64, index int) error {
	return addEvent(ctx, tx, tenantID, agentID, nil, "connection_needed", map[string]any{
		"connection": connection, "name": name, "error": errText, "seq": seq, "index": index,
	})
}

// ConnectionReady says that the named connection works again. Every agent whose
// call waits for it makes the call again, and every delivery held back for it
// is made. It reports how many it set going. If the connection does not work
// after all they come back to wait, and connection_needed is sent again.
//
// Each is set going in a transaction of its own. After an error some may still
// wait; call it again.
func (e *Engine) ConnectionReady(ctx context.Context, tenantID, connection string) (woken int, err error) {
	if err := notFoundIfNotUUID(tenantID); err != nil {
		return 0, err
	}
	if connection == "" || len(connection) > maxConnectionName {
		return 0, invalidf("a connection's name has 1 to %d bytes", maxConnectionName)
	}
	// Alone and committed before anyone is looked for, see above. It holds no
	// agent's lock, which a recorder that waits for this one does. The lock is
	// among ConnectionReady calls: their counts must become visible in order, or
	// a mark could be past one that is not to be seen yet.
	err = e.withTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "connections/"+tenantID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx,
			`INSERT INTO connections (tenant_id, name, ready_seq) VALUES ($1, $2, `+readyMarkSQL+` + 1)
			 ON CONFLICT (tenant_id, name) DO UPDATE SET needed = false, ready_seq = excluded.ready_seq`, tenantID, connection)
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("workflow: connection ready: %w", err)
	}
	ids, err := e.idsOf(ctx, `SELECT id::text FROM agents WHERE tenant_id = $1 AND status IN ('waiting', 'paused') AND suspension->'payload'->>'mode' = 'connection'
		 AND suspension->'payload'->>'connection' = $2 ORDER BY created_at, id`, tenantID, connection)
	if err != nil {
		return 0, err
	}
	for _, id := range ids {
		ok, err := e.retryCall(ctx, tenantID, id, connection)
		if err != nil {
			return woken, err
		}
		if ok {
			woken++
		}
	}
	ids, err = e.idsOf(ctx, `SELECT id::text FROM outbox WHERE tenant_id = $1 AND status = 'blocked' AND connection = $2 ORDER BY created_at, id`, tenantID, connection)
	if err != nil {
		return woken, err
	}
	for _, id := range ids {
		ok, err := e.unblockEffect(ctx, tenantID, id, connection)
		if err != nil {
			return woken, err
		}
		if ok {
			woken++
		}
	}
	return woken, nil
}

func (e *Engine) idsOf(ctx context.Context, q string, args ...any) ([]string, error) {
	rows, err := e.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("workflow: find what waits for a connection: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func (e *Engine) retryCall(ctx context.Context, tenantID, agentID, connection string) (woken bool, err error) {
	err = e.withTx(ctx, func(tx pgx.Tx) error {
		woken = false
		ag, err := lockAgent(ctx, tx, tenantID, agentID)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		p, ok := waitOf(ag)
		if !ok || p.Mode != waitModeConnection || p.Connection != connection || len(ag.PendingResume) > 0 {
			return nil
		}
		resume := e.deliveredResume(ag.Suspension.Call, json.RawMessage("null"))
		switch ag.Status {
		case StatusWaiting:
			woken = true
			return e.wake(ctx, tx, ag, resume, "connection "+connection)
		case StatusPaused:
			// Not woken, but it will not wait again when it is resumed.
			woken = true
			_, err := tx.Exec(ctx, `UPDATE agents SET pending_resume = $2::json, version = version + 1, updated_at = now() WHERE id = $1`, ag.ID, jsonText(resume))
			return err
		}
		return nil
	})
	return woken, err
}

func (e *Engine) unblockEffect(ctx context.Context, tenantID, effectID, connection string) (ok bool, err error) {
	err = e.withTx(ctx, func(tx pgx.Tx) error {
		ok = false
		var agentID, key, name string
		var seq int64
		var index, attempts int
		var limit *int
		err := tx.QueryRow(ctx,
			`UPDATE outbox SET status = 'pending', connection = NULL WHERE id = $1 AND tenant_id = $2 AND status = 'blocked' AND connection = $3
			 RETURNING agent_id::text, idem_key, name, script_seq, call_index, attempts, attempt_limit`, effectID, tenantID, connection).
			Scan(&agentID, &key, &name, &seq, &index, &attempts, &limit)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("workflow: unblock effect: %w", err)
		}
		left := e.effectMaxAttempts(name) - attempts
		if limit != nil {
			left = *limit - attempts
		}
		if _, err := e.river.InsertTx(ctx, tx, OutboxArgs{EffectID: effectID}, outboxInsertOpts(max(left, 1))); err != nil {
			return fmt.Errorf("workflow: enqueue delivery of %s: %w", key, err)
		}
		ok = true
		return addEvent(ctx, tx, tenantID, agentID, nil, "effect_queued", map[string]any{"id": effectID, "name": name, "key": key, "seq": seq, "index": index})
	})
	return ok, err
}

// blockEffect holds a delivery back for a connection. The attempt did nothing,
// so it does not count. again says that the connection was signed in while the
// attempt ran.
func (e *Engine) blockEffect(ctx context.Context, job *river.Job[OutboxArgs], attempt int, mark int64, ce connectionError) (again bool, err error) {
	id := job.Args.EffectID
	ctx = context.WithoutCancel(ctx)
	errText := e.opts.Redactor.Apply(ce.err.Error())
	err = e.withTx(ctx, func(tx pgx.Tx) error {
		again = false
		var tenantID, agentID, key, name string
		var seq int64
		var index int
		err := tx.QueryRow(ctx,
			`UPDATE outbox SET attempts = attempts - 1, attempt_started_at = NULL, last_error = $3
			 WHERE id = $1 AND status = 'pending' AND attempts = $2
			 RETURNING tenant_id::text, agent_id::text, idem_key, name, script_seq, call_index`, id, attempt, errText).
			Scan(&tenantID, &agentID, &key, &name, &seq, &index)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // cancelled in the meantime
		}
		if err != nil {
			return fmt.Errorf("workflow: block effect: %w", err)
		}
		wait, first, err := e.mustWait(ctx, tx, tenantID, ce.name, mark)
		if err != nil {
			return err
		}
		if !wait {
			again = true
			return nil
		}
		// The job ends with the attempt. Were it still alive when the connection
		// is ready, its successor would be taken for a duplicate and the
		// delivery would lie there until the sweep.
		if _, err := river.JobCompleteTx[*riverpgxv5.Driver](ctx, tx, job); err != nil {
			return fmt.Errorf("workflow: end the delivery job: %w", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE outbox SET status = 'blocked', connection = $2 WHERE id = $1`, id, ce.name); err != nil {
			return fmt.Errorf("workflow: block effect: %w", err)
		}
		if first {
			if err := e.connectionNeededEvent(ctx, tx, tenantID, agentID, ce.name, name, errText, seq, index); err != nil {
				return err
			}
		}
		return addEvent(ctx, tx, tenantID, agentID, nil, "effect_blocked", map[string]any{
			"id": id, "name": name, "key": key, "connection": ce.name, "error": errText, "seq": seq, "index": index,
		})
	})
	return again, err
}

// ConnectionNeed is a connection something waits for.
type ConnectionNeed struct {
	Connection string
	// Since is when the first of them failed.
	Since time.Time
	// Agents and Effects are how many calls and deliveries wait.
	Agents, Effects int
}

// ConnectionsNeeded lists the tenant's connections that have to be signed in
// again, by name.
func (e *Engine) ConnectionsNeeded(ctx context.Context, tenantID string) ([]ConnectionNeed, error) {
	if err := notFoundIfNotUUID(tenantID); err != nil {
		return nil, err
	}
	rows, err := e.pool.Query(ctx,
		`SELECT w.name, coalesce(c.needed_at, now()), sum(w.a)::int, sum(w.o)::int FROM (
		   SELECT suspension->'payload'->>'connection' AS name, 1 AS a, 0 AS o FROM agents
		   WHERE tenant_id = $1 AND status IN ('waiting', 'paused') AND suspension->'payload'->>'mode' = 'connection' AND pending_resume IS NULL
		   UNION ALL SELECT connection, 0, 1 FROM outbox WHERE tenant_id = $1 AND status = 'blocked') w
		 LEFT JOIN connections c ON c.tenant_id = $1 AND c.name = w.name GROUP BY w.name, c.needed_at ORDER BY w.name`, tenantID)
	if err != nil {
		return nil, fmt.Errorf("workflow: list connections: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (ConnectionNeed, error) {
		var c ConnectionNeed
		return c, r.Scan(&c.Connection, &c.Since, &c.Agents, &c.Effects)
	})
	if out == nil {
		out = []ConnectionNeed{}
	}
	return out, err
}
