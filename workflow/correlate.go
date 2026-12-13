package workflow

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mind-vm/thinking-core/workflow/pgstore"
)

// otherKeyHolder is the live instance, other than ag, that holds key among the
// instances of ag's definition ("" when none does). It reads the pool, outside
// the phase's transaction: it only lets a script see a refusal early enough to
// catch it, and the unique index is what actually keeps the key unique.
func (e *Engine) otherKeyHolder(ctx context.Context, ag Agent, key string) (string, error) {
	return otherKeyHolderOn(ctx, e.pool, ag, key)
}

// otherKeyHolderOn is otherKeyHolder on the connection the caller holds.
func otherKeyHolderOn(ctx context.Context, q pgstore.Querier, ag Agent, key string) (string, error) {
	var holder string
	err := q.QueryRow(ctx,
		`SELECT id::text FROM agents WHERE tenant_id = $1 AND definition_id = $2 AND correlation_key = $3
		   AND id <> $4 AND status NOT IN ('completed', 'failed', 'killed')`,
		ag.TenantID, ag.DefinitionID, key, ag.ID).Scan(&holder)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return holder, err
}

// writeCorrelations sets the keys a phase staged, in the phase's commit. A
// key that another instance took since Validate looked fails the commit, which
// fails the phase: the retry stages again, and Validate then refuses with an
// error the script can catch. Writing it here and not in the handler is what
// keeps a dropped phase from leaving a key behind.
func (e *Engine) writeCorrelations(ctx context.Context, tx pgx.Tx, ag Agent, keys []stagedCorrelate) error {
	for _, k := range keys {
		// Only an unset key or the same one: the Validate that let the call
		// through cannot see a key set by a concurrent writer, and a key does
		// not change once set.
		tag, err := tx.Exec(ctx,
			`UPDATE agents SET correlation_key = $2 WHERE id = $1 AND (correlation_key IS NULL OR correlation_key = $2)`,
			ag.ID, k.Key)
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return fmt.Errorf("workflow: the key %q was taken by another live instance of %s while the phase ran: %w", k.Key, ag.DefinitionID, err)
		}
		if err != nil {
			return fmt.Errorf("workflow: set correlation key: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("workflow: instance %s already has another key than %q", ag.ID, k.Key)
		}
	}
	return nil
}
