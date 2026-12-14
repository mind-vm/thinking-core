package pgstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/mind-vm/thinking-core/sandbox"
)

// Calls is a sandbox.CallCache whose Forget takes effect at once. Inside a
// Phase use Phase.Calls instead, which defers Forget.
type Calls struct{ s *Store }

var _ sandbox.CallCache = (*Calls)(nil)

// Calls returns the store's call cache.
func (s *Store) Calls() *Calls { return &Calls{s} }

// Get implements sandbox.CallCache.
func (c *Calls) Get(ctx context.Context, k sandbox.CallKey) (sandbox.CallRecord, bool, error) {
	return getCall(ctx, c.s.q, k)
}

// Put implements sandbox.CallCache.
func (c *Calls) Put(ctx context.Context, k sandbox.CallKey, r sandbox.CallRecord) error {
	return putCall(ctx, c.s.q, k, r)
}

// Forget implements sandbox.CallCache.
func (c *Calls) Forget(ctx context.Context, session string, seq int64) error {
	return forgetCalls(ctx, c.s.q, session, seq, nil)
}

// ForScript returns every live record of one script run by call index: what a
// replay of that script is answered from. A host that wants to ask "would
// another script be answered the same way" reads them all at once rather than
// call by call.
func (c *Calls) ForScript(ctx context.Context, session string, seq int64) (map[int]sandbox.CallRecord, error) {
	return c.script(ctx, session, seq, ` AND forgotten_at IS NULL`)
}

func (c *Calls) script(ctx context.Context, session string, seq int64, filter string) (map[int]sandbox.CallRecord, error) {
	rows, err := c.s.q.Query(ctx,
		`SELECT call_index, name, args_hash, result::text, err FROM pack_calls
		 WHERE session_id = $1 AND script_seq = $2`+filter, session, seq)
	if err != nil {
		return nil, fmt.Errorf("pgstore: calls of %s/%d: %w", session, seq, err)
	}
	defer rows.Close()
	out := map[int]sandbox.CallRecord{}
	for rows.Next() {
		var (
			idx    int
			r      sandbox.CallRecord
			result string
		)
		if err := rows.Scan(&idx, &r.Name, &r.ArgsHash, &result, &r.Err); err != nil {
			return nil, fmt.Errorf("pgstore: scan call of %s/%d: %w", session, seq, err)
		}
		r.Result = json.RawMessage(result)
		out[idx] = r
	}
	return out, rows.Err()
}

// RecordOf returns every record of one script run by call index, forgotten
// ones included: what that script did, as evidence. A record is forgotten when
// its script ends (act.go), not when something replaces it, because a
// replacement overwrites the row under the same key. So for an ended instance
// every row is forgotten, and a reader that wants what ran (a replay, a
// diff) must not take ForScript's live-only view of it.
func (c *Calls) RecordOf(ctx context.Context, session string, seq int64) (map[int]sandbox.CallRecord, error) {
	return c.script(ctx, session, seq, ``)
}

func getCall(ctx context.Context, q Querier, k sandbox.CallKey) (sandbox.CallRecord, bool, error) {
	var (
		r      sandbox.CallRecord
		result string
	)
	err := q.QueryRow(ctx,
		`SELECT name, args_hash, result::text, err FROM pack_calls
		 WHERE session_id = $1 AND script_seq = $2 AND call_index = $3 AND forgotten_at IS NULL`,
		k.Session, k.Seq, k.Index).Scan(&r.Name, &r.ArgsHash, &result, &r.Err)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return sandbox.CallRecord{}, false, nil
	case err != nil:
		return sandbox.CallRecord{}, false, fmt.Errorf("pgstore: get call %+v: %w", k, err)
	}
	r.Result = json.RawMessage(result)
	return r, true, nil
}

func putCall(ctx context.Context, q Querier, k sandbox.CallKey, r sandbox.CallRecord) error {
	// The contract says Result is JSON, null for none; the column is NOT
	// NULL, so an empty one is stored as null rather than refused.
	result := "null"
	if len(r.Result) > 0 {
		result = string(r.Result)
	}
	_, err := q.Exec(ctx,
		`INSERT INTO pack_calls (session_id, script_seq, call_index, name, args_hash, result, err)
		 VALUES ($1, $2, $3, $4, $5, $6::json, $7)
		 ON CONFLICT (session_id, script_seq, call_index) DO UPDATE SET
		   name = EXCLUDED.name, args_hash = EXCLUDED.args_hash, result = EXCLUDED.result,
		   err = EXCLUDED.err, created_at = now(), forgotten_at = NULL`,
		k.Session, k.Seq, k.Index, clean(r.Name), clean(r.ArgsHash), result, clean(r.Err))
	if err != nil {
		return fmt.Errorf("pgstore: put call %+v: %w", k, err)
	}
	return nil
}

// forgetCalls marks a script run's records forgotten, except the indexes in
// keep: records written after a buffered Forget was asked for, which belong
// to a later use of the same key and must outlive the flush.
func forgetCalls(ctx context.Context, q Querier, session string, seq int64, keep []int32) error {
	if keep == nil {
		keep = []int32{}
	}
	_, err := q.Exec(ctx,
		`UPDATE pack_calls SET forgotten_at = now()
		 WHERE session_id = $1 AND script_seq = $2 AND forgotten_at IS NULL AND call_index <> ALL($3::int[])`,
		session, seq, keep)
	if err != nil {
		return fmt.Errorf("pgstore: forget calls %s/%d: %w", session, seq, err)
	}
	return nil
}
