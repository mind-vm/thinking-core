// Package pgstore keeps an agent's log, session state, grants and call cache
// in Postgres, behind the core's own seams: agentloop.StepStore and
// SessionStore, sandbox.GrantStore and sandbox.CallCache.
//
// Store writes each call in its own transaction, which is all a single
// process needs. The workflow engine instead runs one phase of an agent
// through a Phase: nothing the loop writes reaches the database until the
// engine decides, in a transaction of its own, that the phase counts. A
// phase that failed, was fenced or was cancelled is then simply dropped, and
// River's retry runs it again against a log that never saw it.
package pgstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mind-vm/thinking-core/agentloop"
)

// Querier is what both a *pgxpool.Pool and a pgx.Tx offer, so one helper
// serves autocommit callers and the engine's commit transaction.
type Querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Store is an agentloop.StepStore and SessionStore that commits every call on
// its own.
type Store struct {
	q Querier
}

var (
	_ agentloop.StepStore    = (*Store)(nil)
	_ agentloop.SessionStore = (*Store)(nil)
)

// New returns a Store on pool. The schema is applied by the migrate package.
func New(pool *pgxpool.Pool) *Store { return &Store{q: pool} }

// On is the store reading and writing through q, a transaction usually. A
// caller that holds a row lock and needs more reads must make them on the
// connection that holds it: a read through the pool waits for a second
// connection, and with the pool full of writers queued on that very lock
// nobody ever gets one.
func (s *Store) On(q Querier) *Store { return &Store{q: q} }

// CreateSession makes the session row steps and grants refer to. It is an
// upsert so a session that UpdateData already created gets its model and
// prompt rather than losing them to a silent no-op.
func (s *Store) CreateSession(ctx context.Context, q Querier, id, model, systemPrompt string) error {
	_, err := q.Exec(ctx,
		`INSERT INTO sessions (id, model, system_prompt) VALUES ($1, $2, $3)
		 ON CONFLICT (id) DO UPDATE SET model = EXCLUDED.model, system_prompt = EXCLUDED.system_prompt, updated_at = now()`,
		id, clean(model), clean(systemPrompt))
	if err != nil {
		return fmt.Errorf("pgstore: create session %s: %w", id, err)
	}
	return nil
}

// Get implements agentloop.SessionStore. An unknown id is a zero Session, not
// an error and not a new row.
func (s *Store) Get(ctx context.Context, id string) (agentloop.Session, error) {
	return getSession(ctx, s.q, id)
}

// Exists implements agentloop.SessionStore.
func (s *Store) Exists(ctx context.Context, id string) (bool, error) {
	return sessionExists(ctx, s.q, id)
}

// UpdateData implements agentloop.SessionStore, creating the session on first
// write.
func (s *Store) UpdateData(ctx context.Context, id string, snapshot json.RawMessage) error {
	return upsertData(ctx, s.q, id, snapshot)
}

// Finalize implements agentloop.SessionStore. It only updates: a run that
// finalizes a session nobody created has nothing to attach the summary to,
// and inventing the row would give the engine's agents a session it never
// asked for.
func (s *Store) Finalize(ctx context.Context, id string, sum agentloop.FinalizeSummary) error {
	return finalize(ctx, s.q, id, sum)
}

// Append implements agentloop.StepStore. The session must exist: the steps
// table references it, and a step for a session nobody created is a bug the
// caller should hear about.
func (s *Store) Append(ctx context.Context, step agentloop.RunStep) (int64, error) {
	step.CreatedAt = stamp(step.CreatedAt)
	var seq int64
	if err := s.q.QueryRow(ctx, "SELECT nextval('step_seq')").Scan(&seq); err != nil {
		return 0, fmt.Errorf("pgstore: allocate seq: %w", err)
	}
	step.Seq = seq
	if err := insertStep(ctx, s.q, step); err != nil {
		return 0, err
	}
	return seq, nil
}

// LastN implements agentloop.StepStore. The loop replays the result straight
// into the context window, so it is oldest-first.
func (s *Store) LastN(ctx context.Context, sessionID string, n int) ([]agentloop.RunStep, error) {
	return lastN(ctx, s.q, sessionID, n)
}

// StepsAfter returns a session's steps with Seq > after, oldest first, for a
// reader paging through the log (n <= 0 means no cap).
func (s *Store) StepsAfter(ctx context.Context, session string, after int64, limit int) ([]agentloop.RunStep, error) {
	if limit <= 0 {
		limit = 1 << 30
	}
	rows, err := s.q.Query(ctx, stepCols+` FROM steps WHERE session_id = $1 AND seq > $2 ORDER BY seq ASC LIMIT $3`, session, after, limit)
	if err != nil {
		return nil, fmt.Errorf("pgstore: steps after %d for %s: %w", after, session, err)
	}
	return scanSteps(rows)
}

// RunSteps returns the steps of one run of a session, oldest first: the part
// of the log a script that waits is replayed from, without the history of the
// runs before it.
func (s *Store) RunSteps(ctx context.Context, session, runID string) ([]agentloop.RunStep, error) {
	rows, err := s.q.Query(ctx, stepCols+` FROM steps WHERE session_id = $1 AND run_id = $2 ORDER BY seq ASC`, session, runID)
	if err != nil {
		return nil, fmt.Errorf("pgstore: steps of run %s of %s: %w", runID, session, err)
	}
	return scanSteps(rows)
}

const stepCols = `SELECT session_id::text, run_id, seq, step_type, content, tool_args::text, duration_ms, prompt_tokens, completion_tokens, created_at`

func lastN(ctx context.Context, q Querier, id string, n int) ([]agentloop.RunStep, error) {
	if n <= 0 {
		// Same as the other stores: a non-positive window is "no cap".
		n = 1 << 30
	}
	rows, err := q.Query(ctx, stepCols+` FROM steps WHERE session_id = $1 ORDER BY seq DESC LIMIT $2`, id, n)
	if err != nil {
		return nil, fmt.Errorf("pgstore: last steps for %s: %w", id, err)
	}
	out, err := scanSteps(rows)
	if err != nil {
		return nil, err
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

func scanSteps(rows pgx.Rows) ([]agentloop.RunStep, error) {
	defer rows.Close()
	// Non-nil so a caller ranging or measuring it never meets null.
	out := []agentloop.RunStep{}
	for rows.Next() {
		var (
			st   agentloop.RunStep
			args string
		)
		if err := rows.Scan(&st.SessionID, &st.RunID, &st.Seq, &st.StepType, &st.Content, &args,
			&st.DurationMs, &st.PromptTokens, &st.CompletionTokens, &st.CreatedAt); err != nil {
			return nil, fmt.Errorf("pgstore: scan step: %w", err)
		}
		st.ToolArgs = json.RawMessage(args)
		st.CreatedAt = st.CreatedAt.UTC()
		out = append(out, st)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("pgstore: read steps: %w", err)
	}
	return out, nil
}

const insertStepSQL = `INSERT INTO steps (seq, session_id, run_id, step_type, content, tool_args, duration_ms, prompt_tokens, completion_tokens, created_at)
	 VALUES ($1, $2, $3, $4, $5, $6::json, $7, $8, $9, $10)`

func stepArgs(st agentloop.RunStep) []any {
	return []any{st.Seq, st.SessionID, clean(st.RunID), clean(st.StepType), clean(st.Content), toolArgs(st.ToolArgs),
		st.DurationMs, st.PromptTokens, st.CompletionTokens, st.CreatedAt}
}

func insertStep(ctx context.Context, q Querier, st agentloop.RunStep) error {
	if _, err := q.Exec(ctx, insertStepSQL, stepArgs(st)...); err != nil {
		return fmt.Errorf("pgstore: insert step for session %s (does the session exist?): %w", st.SessionID, err)
	}
	return nil
}

// stamp gives a step the time it will read back with. Postgres keeps
// microseconds and the driver returns UTC, so a buffered step that kept its
// nanoseconds and monotonic clock would differ from the same step after Flush.
func stamp(t time.Time) time.Time {
	if t.IsZero() {
		t = time.Now()
	}
	return t.UTC().Round(time.Microsecond)
}

// toolArgs is the JSON text for the column. An empty value is "{}", which is
// what the loop writes when it has nothing to say, so a nil never fails the
// NOT NULL. It is bound as text and cast, so the bytes reach the json column
// verbatim: a \u0000 escape inside survives, where jsonb would refuse it.
func toolArgs(b json.RawMessage) string {
	if len(b) == 0 {
		return "{}"
	}
	return string(b)
}

// clean replaces NUL with U+FFFD. Postgres text cannot hold a NUL byte at
// all, and a model or a tool can produce one in its output; failing the whole
// phase over it would cost the run a turn it did nothing wrong in.
func clean(s string) string {
	if strings.IndexByte(s, 0) < 0 {
		return s
	}
	return strings.ReplaceAll(s, "\x00", "�")
}

func getSession(ctx context.Context, q Querier, id string) (agentloop.Session, error) {
	var (
		sess agentloop.Session
		data []byte
	)
	err := q.QueryRow(ctx, `SELECT model, system_prompt, data::text FROM sessions WHERE id = $1`, id).
		Scan(&sess.Model, &sess.SystemPrompt, &data)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return agentloop.Session{}, nil
	case err != nil:
		return agentloop.Session{}, fmt.Errorf("pgstore: get session %s: %w", id, err)
	}
	sess.ID = id
	if data != nil {
		sess.Data = json.RawMessage(data)
	}
	return sess, nil
}

func sessionExists(ctx context.Context, q Querier, id string) (bool, error) {
	var ok bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM sessions WHERE id = $1)`, id).Scan(&ok); err != nil {
		return false, fmt.Errorf("pgstore: session exists %s: %w", id, err)
	}
	return ok, nil
}

func upsertData(ctx context.Context, q Querier, id string, snapshot json.RawMessage) error {
	// A nil snapshot is SQL NULL, not the text "null": Get then hands back
	// no Data at all, as the loop expects for a session with none.
	var data any
	if len(snapshot) > 0 {
		data = string(snapshot)
	}
	_, err := q.Exec(ctx,
		`INSERT INTO sessions (id, data) VALUES ($1, $2::json)
		 ON CONFLICT (id) DO UPDATE SET data = EXCLUDED.data, updated_at = now()`, id, data)
	if err != nil {
		return fmt.Errorf("pgstore: update session data %s: %w", id, err)
	}
	return nil
}

func finalize(ctx context.Context, q Querier, id string, sum agentloop.FinalizeSummary) error {
	// Spelled out rather than marshalling the struct: the column is read by
	// people and by SQL, and field names without json tags would leak Go's
	// spelling into it.
	b, err := json.Marshal(map[string]any{
		"status":             sum.Status,
		"prompt_tokens":      sum.PromptTokens,
		"completion_tokens":  sum.CompletionTokens,
		"step_count":         sum.StepCount,
		"duration_ms":        sum.DurationMs,
		"data_bytes_carried": sum.DataBytesCarried,
	})
	if err != nil {
		return fmt.Errorf("pgstore: finalize session %s: %w", id, err)
	}
	if _, err := q.Exec(ctx, `UPDATE sessions SET last_summary = $2::json, updated_at = now() WHERE id = $1`, id, string(b)); err != nil {
		return fmt.Errorf("pgstore: finalize session %s: %w", id, err)
	}
	return nil
}
