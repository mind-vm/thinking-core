package workflow

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/mind-vm/thinking-core/workflow/pgstore"
)

// DefaultWatchCount is how many instances of a new version are watched when
// its definition does not say.
const DefaultWatchCount = 20

// lockOpenVersion refuses a start on a retired version and reports whether
// the version's watch is open, so the instance is flagged.
//
// The row is read FOR SHARE so that KillVersion's retiring waits for a Start
// that already passed the check: that Start's agent is then committed before
// the kill looks for agents, and a start cannot slip in after the kill.
func lockOpenVersion(ctx context.Context, tx pgx.Tx, tenantID string, def Definition) (watched bool, err error) {
	var retired bool
	err = tx.QueryRow(ctx,
		`SELECT retired_at IS NOT NULL, watch_ended_at IS NULL FROM definitions
		 WHERE tenant_id = $1 AND id = $2 AND version = $3 FOR SHARE`,
		tenantID, def.ID, def.Version).Scan(&retired, &watched)
	if err != nil {
		return false, fmt.Errorf("workflow: read watch of %s: %w", def.ID, err)
	}
	if retired {
		return false, fmt.Errorf("%w: %s@%d was killed and starts no more instances; publish a new version", ErrState, def.ID, def.Version)
	}
	return watched, nil
}

// statusEvent writes a status event and everything a watched instance adds to
// it. It is the one place status events are written, so that no transition
// (a commit, a kill, a crash guard) can skip the watch.
//
// A watched instance's status events carry {watched, definition_version}; the
// start, the first completion and every failure also queue a `watched` event,
// which is the one a tenant subscribes to when it wants the first instances of
// a new version reported without receiving every status change of every agent.
func statusEvent(ctx context.Context, q pgstore.Querier, ag Agent, from, to Status, ev map[string]any) error {
	if !ag.Watched {
		return addEvent(ctx, q, ag.TenantID, ag.ID, nil, "status", ev)
	}
	ev["watched"] = true
	ev["definition_version"] = ag.DefinitionVersion
	note := ""
	switch {
	case from == StatusCreated && to == StatusRunning:
		note = "started"
	case to == StatusFailed:
		note = "failed"
	case to == StatusCompleted:
		// An agent that is messaged again completes again; only the first
		// completion is an instance of the version finishing.
		var done bool
		if err := q.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM events WHERE agent_id = $1 AND type = 'status' AND payload->>'to' = 'completed')`,
			ag.ID).Scan(&done); err != nil {
			return fmt.Errorf("workflow: read completions: %w", err)
		}
		if !done {
			note = "completed"
			if err := countCompletion(ctx, q, ag); err != nil {
				return err
			}
		}
	}
	if err := addEvent(ctx, q, ag.TenantID, ag.ID, nil, "status", ev); err != nil {
		return err
	}
	if note == "" {
		return nil
	}
	payload := map[string]any{"event": note, "definition_id": ag.DefinitionID, "definition_version": ag.DefinitionVersion}
	if f, ok := ev["failure"]; ok && note == "failed" {
		payload["failure"] = f
	}
	return addEvent(ctx, q, ag.TenantID, ag.ID, nil, "watched", payload)
}

// countCompletion is the watch's counter. It closes the watch in the same
// statement that reaches the count, so two completions racing for the last
// place cannot both see it open; a watch already closed (by count or by
// Unwatch) is left alone, so a late instance does not count past it.
func countCompletion(ctx context.Context, q pgstore.Querier, ag Agent) error {
	if _, err := q.Exec(ctx,
		`UPDATE definitions
		 SET watch_completed = watch_completed + 1,
		     watch_ended_at = CASE WHEN watch_completed + 1 >= watch_count THEN now() END
		 WHERE tenant_id = $1 AND id = $2 AND version = $3 AND watch_ended_at IS NULL`,
		ag.TenantID, ag.DefinitionID, ag.DefinitionVersion); err != nil {
		return fmt.Errorf("workflow: count watched completion: %w", err)
	}
	return nil
}

// Unwatch closes a version's watch: instances started from now on are not
// watched. Instances already started keep their flag and are still reported.
// It is idempotent. Version 0 means the latest.
func (e *Engine) Unwatch(ctx context.Context, tenantID, id string, version int) error {
	if err := notFoundIfNotUUID(tenantID); err != nil {
		return err
	}
	def, err := loadDefinition(ctx, e.pool, tenantID, id, version)
	if err != nil {
		return err
	}
	if _, err := e.pool.Exec(ctx,
		`UPDATE definitions SET watch_ended_at = coalesce(watch_ended_at, now()) WHERE tenant_id = $1 AND id = $2 AND version = $3`,
		tenantID, def.ID, def.Version); err != nil {
		return fmt.Errorf("workflow: unwatch: %w", err)
	}
	return nil
}

// KillVersion stops every instance of one version of a definition (an agent
// or a workflow) that has not ended, and retires the version so that Start
// refuses it from now on. Other versions are untouched. It reports how many
// instances it killed.
//
// Retiring is its own transaction, committed before the kills. The commit of a
// phase locks its agent and then bumps the version's watch counter; a kill
// that locked the definition and then the agents would take the same two locks
// in the opposite order. Retiring first is also what makes a repeat after a
// crash between the two steps correct: it finds the version retired and kills
// what is left.
func (e *Engine) KillVersion(ctx context.Context, tenantID, id string, version int, hard bool) (int, error) {
	if err := notFoundIfNotUUID(tenantID); err != nil {
		return 0, err
	}
	if version < 1 {
		return 0, fmt.Errorf("%w: kill needs the version to stop", ErrInvalid)
	}
	tag, err := e.pool.Exec(ctx,
		`UPDATE definitions SET retired_at = coalesce(retired_at, now()) WHERE tenant_id = $1 AND id = $2 AND version = $3`,
		tenantID, id, version)
	if err != nil {
		return 0, fmt.Errorf("workflow: retire version: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return 0, fmt.Errorf("%w: definition %q version %d", ErrNotFound, id, version)
	}
	n := 0
	err = e.withTx(ctx, func(tx pgx.Tx) error {
		n = 0
		rows, err := tx.Query(ctx,
			`SELECT id::text FROM agents WHERE tenant_id = $1 AND definition_id = $2 AND definition_version = $3
			   AND status NOT IN ('completed', 'failed', 'killed') ORDER BY id`, tenantID, id, version)
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		for _, aid := range ids {
			ag, err := lockAgent(ctx, tx, tenantID, aid)
			if err != nil {
				return err
			}
			if err := e.killTx(ctx, tx, ag, hard); err != nil {
				if errors.Is(err, ErrState) {
					continue
				}
				return err
			}
			if err := e.killDescendants(ctx, tx, ag, hard); err != nil {
				return err
			}
			n++
		}
		return nil
	})
	return n, err
}

// killDescendants is the seam for killing the child agents of a killed
// workflow instance. Children arrive with agent(); until then there are none,
// and the function does nothing. A child of another version of another
// definition is killed too: it exists only for the instance that started it.
func (e *Engine) killDescendants(ctx context.Context, tx pgx.Tx, parent Agent, hard bool) error {
	return nil
}
