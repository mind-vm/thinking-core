package pgstore

import (
	"context"
	"fmt"

	"github.com/mind-vm/thinking-core/sandbox"
)

// Grants is a sandbox.GrantStore. It is a type of its own because
// SessionStore.Get(ctx, string) and CallCache.Get(ctx, CallKey) cannot share
// a Go type, and a grant is not a phase's to take back: the approval was
// given, whatever became of the phase that asked.
type Grants struct{ s *Store }

var _ sandbox.GrantStore = (*Grants)(nil)

// Grants returns the store's grants.
func (s *Store) Grants() *Grants { return &Grants{s} }

// Granted implements sandbox.GrantStore.
func (g *Grants) Granted(ctx context.Context, k sandbox.GrantKey) (bool, error) {
	var ok bool
	err := g.s.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM grants WHERE session_id = $1 AND func = $2 AND key = $3)`,
		k.Session, clean(k.Func), clean(k.Key)).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("pgstore: granted %s/%s: %w", k.Session, k.Func, err)
	}
	return ok, nil
}

// Grant implements sandbox.GrantStore. Granting twice keeps the first label
// and is not an error: a restarted phase asks again and gets the same answer.
func (g *Grants) Grant(ctx context.Context, k sandbox.GrantKey, label string) error {
	_, err := g.s.pool.Exec(ctx,
		`INSERT INTO grants (session_id, func, key, label) VALUES ($1, $2, $3, $4)
		 ON CONFLICT DO NOTHING`, k.Session, clean(k.Func), clean(k.Key), clean(label))
	if err != nil {
		return fmt.Errorf("pgstore: grant %s/%s: %w", k.Session, k.Func, err)
	}
	return nil
}
