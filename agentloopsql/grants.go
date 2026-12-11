package agentloopsql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/mind-vm/thinking-core/sandbox"
)

// grantSchema is applied alongside the main schema.
//
// A grant is keyed by what the sandbox's gate approved — (session, function,
// key), where the key is a host, a path, a command line — and carries the
// question that was answered as its label, for listings. The table it
// replaces was keyed by the question text alone, because the only thing the
// old approval seam carried was a prompt string; that made two functions
// asking the same words share an answer, and a reworded question forget it.
//
// The old table is dropped, not migrated. Its rows are question strings with
// no function or key to carry over, and an approval that cannot be mapped
// exactly would have to be guessed — wrongly guessing yes is the one error
// that matters here. Approvals are cheap to give again.
const grantSchema = `
DROP TABLE IF EXISTS session_grants;
CREATE TABLE IF NOT EXISTS call_grants (
    session_id TEXT NOT NULL,
    func       TEXT NOT NULL,
    key        TEXT NOT NULL,
    label      TEXT NOT NULL,
    granted_at TEXT NOT NULL,
    PRIMARY KEY (session_id, func, key)
);
`

// GrantRecord is one approval, as `sessions show` lists it.
type GrantRecord struct {
	Func      string
	Key       string
	Label     string
	GrantedAt time.Time
}

var _ sandbox.GrantStore = (*Store)(nil)

// Grant implements sandbox.GrantStore: it records that the user approved k
// in answer to label, so resuming the session does not ask again.
//
// Only approvals are recorded. A refusal is deliberately not persisted:
// remembering "no" forever would silently block a capability the user
// might well allow on a later run, and being asked twice is the lesser
// harm.
func (s *Store) Grant(ctx context.Context, k sandbox.GrantKey, label string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO call_grants (session_id, func, key, label, granted_at) VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(session_id, func, key) DO UPDATE SET label = excluded.label, granted_at = excluded.granted_at`,
		k.Session, k.Func, k.Key, label, s.now())
	if err != nil {
		return fmt.Errorf("agentloopsql: record grant for %s: %w", k.Session, err)
	}
	return nil
}

// Granted implements sandbox.GrantStore.
func (s *Store) Granted(ctx context.Context, k sandbox.GrantKey) (bool, error) {
	var one int
	err := s.db.QueryRowContext(ctx,
		`SELECT 1 FROM call_grants WHERE session_id = ? AND func = ? AND key = ?`, k.Session, k.Func, k.Key).Scan(&one)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("agentloopsql: read grant for %s: %w", k.Session, err)
	}
	return true, nil
}

// Grants returns every approval this session has given, oldest first.
func (s *Store) Grants(ctx context.Context, sessionID string) ([]GrantRecord, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT func, key, label, granted_at FROM call_grants WHERE session_id = ? ORDER BY granted_at ASC, func ASC, key ASC`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("agentloopsql: list grants for %s: %w", sessionID, err)
	}
	defer rows.Close()

	var out []GrantRecord
	for rows.Next() {
		var (
			g  GrantRecord
			at string
		)
		if err := rows.Scan(&g.Func, &g.Key, &g.Label, &at); err != nil {
			return nil, fmt.Errorf("agentloopsql: scan grant: %w", err)
		}
		g.GrantedAt, _ = time.Parse(timeLayout, at)
		out = append(out, g)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("agentloopsql: list grants for %s: %w", sessionID, err)
	}
	return out, nil
}

// Revoke drops every grant recorded for a session.
func (s *Store) Revoke(ctx context.Context, sessionID string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM call_grants WHERE session_id = ?`, sessionID); err != nil {
		return fmt.Errorf("agentloopsql: revoke grants for %s: %w", sessionID, err)
	}
	return nil
}
