package agentloopsql_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/agentloopsql"
	"github.com/mind-vm/thinking-core/agentlooptest"
	"github.com/mind-vm/thinking-core/sandbox"
)

// fresh returns an empty Store backed by a file in the test's temp
// directory. Each call gets its own database.
func fresh(t *testing.T) *agentloopsql.Store {
	t.Helper()
	return open(t, filepath.Join(t.TempDir(), "sessions.db"))
}

func open(t *testing.T, path string) *agentloopsql.Store {
	t.Helper()
	s, err := agentloopsql.Open(path, nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestStepStore_Contract(t *testing.T) {
	agentlooptest.StepStoreContract(t, agentlooptest.StepStoreHarness{
		NewStore: func() agentloop.StepStore { return fresh(t) },
		// Steps carry no foreign key to sessions — the loop has no
		// session-creation call to hang one off — so nothing to seed.
	})
}

func TestSessionStore_Contract(t *testing.T) {
	agentlooptest.SessionStoreContract(t, agentlooptest.SessionStoreHarness{
		NewStore: func() agentloop.SessionStore { return fresh(t) },
	})
}

// A database written before Seq existed has a steps.step_index column,
// NOT NULL with no default, so every insert that no longer names it
// would fail. Open has to drop it and keep the old rows readable, in
// their old order, with new steps after them.
func TestOpenMigratesAStepIndexDatabase(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "old.db")

	old, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	if _, err := old.Exec(`
CREATE TABLE sessions (
    id TEXT PRIMARY KEY, model TEXT NOT NULL DEFAULT '', system_prompt TEXT NOT NULL DEFAULT '',
    data BLOB, message_id TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT '', prompt_tokens INTEGER NOT NULL DEFAULT 0,
    completion_tokens INTEGER NOT NULL DEFAULT 0, step_count INTEGER NOT NULL DEFAULT 0,
    duration_ms INTEGER NOT NULL DEFAULT 0, data_bytes_carried INTEGER NOT NULL DEFAULT 0);
CREATE TABLE steps (
    id INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT NOT NULL, step_index INTEGER NOT NULL,
    step_type TEXT NOT NULL, content TEXT NOT NULL DEFAULT '', tool_args BLOB,
    duration_ms INTEGER NOT NULL DEFAULT 0, prompt_tokens INTEGER NOT NULL DEFAULT 0,
    completion_tokens INTEGER NOT NULL DEFAULT 0, created_at TEXT NOT NULL);
INSERT INTO sessions (id, created_at, updated_at) VALUES ('s1', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z');
INSERT INTO steps (session_id, step_index, step_type, content, tool_args, created_at)
VALUES ('s1', 0, 'user', 'old one', '{}', '2026-01-01T00:00:00Z'),
       ('s1', 0, 'response', 'old two', '{}', '2026-01-01T00:00:01Z');`); err != nil {
		t.Fatalf("seed old schema: %v", err)
	}
	old.Close()

	s, err := agentloopsql.Open(path, nil)
	if err != nil {
		t.Fatalf("Open old database: %v", err)
	}
	t.Cleanup(func() { s.Close() })

	seq, err := s.Append(ctx, agentloop.RunStep{
		SessionID: "s1", StepType: "user", Content: "new", ToolArgs: json.RawMessage(`{}`),
	})
	if err != nil {
		t.Fatalf("Append after migration: %v", err)
	}
	got, err := s.LastN(ctx, "s1", 10)
	if err != nil {
		t.Fatalf("LastN: %v", err)
	}
	want := []string{"old one", "old two", "new"}
	if len(got) != len(want) {
		t.Fatalf("got %d steps, want %d", len(got), len(want))
	}
	for i, w := range want {
		if got[i].Content != w {
			t.Errorf("step %d: %q, want %q", i, got[i].Content, w)
		}
	}
	if got[2].Seq != seq || got[1].Seq >= seq {
		t.Errorf("Seqs %d, %d, %d: the new step must come after the old ones and carry the Seq Append returned (%d)",
			got[0].Seq, got[1].Seq, got[2].Seq, seq)
	}
}

// A database written after Seq but before RunID has no steps.run_id.
// Open has to add it, and what was already there reads back with an empty
// RunID: history, not a run to resume.
func TestOpenAddsRunIDToAnOlderDatabase(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "seq.db")

	old, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	if _, err := old.Exec(`
CREATE TABLE sessions (
    id TEXT PRIMARY KEY, model TEXT NOT NULL DEFAULT '', system_prompt TEXT NOT NULL DEFAULT '',
    data BLOB, message_id TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT '', prompt_tokens INTEGER NOT NULL DEFAULT 0,
    completion_tokens INTEGER NOT NULL DEFAULT 0, step_count INTEGER NOT NULL DEFAULT 0,
    duration_ms INTEGER NOT NULL DEFAULT 0, data_bytes_carried INTEGER NOT NULL DEFAULT 0);
CREATE TABLE steps (
    id INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT NOT NULL,
    step_type TEXT NOT NULL, content TEXT NOT NULL DEFAULT '', tool_args BLOB,
    duration_ms INTEGER NOT NULL DEFAULT 0, prompt_tokens INTEGER NOT NULL DEFAULT 0,
    completion_tokens INTEGER NOT NULL DEFAULT 0, created_at TEXT NOT NULL);
INSERT INTO sessions (id, created_at, updated_at) VALUES ('s1', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z');
INSERT INTO steps (session_id, step_type, content, tool_args, created_at)
VALUES ('s1', 'user', 'old one', '{}', '2026-01-01T00:00:00Z');`); err != nil {
		t.Fatalf("seed old schema: %v", err)
	}
	old.Close()

	s, err := agentloopsql.Open(path, nil)
	if err != nil {
		t.Fatalf("Open old database: %v", err)
	}
	t.Cleanup(func() { s.Close() })

	if _, err := s.Append(ctx, agentloop.RunStep{
		SessionID: "s1", RunID: "r1", StepType: "user", Content: "new", ToolArgs: json.RawMessage(`{}`),
	}); err != nil {
		t.Fatalf("Append after migration: %v", err)
	}
	got, err := s.LastN(ctx, "s1", 10)
	if err != nil {
		t.Fatalf("LastN: %v", err)
	}
	if len(got) != 2 || got[0].RunID != "" || got[1].RunID != "r1" {
		t.Errorf("got %+v, want the old step with an empty RunID and the new one with r1", got)
	}
}

func TestAppendPreservesEveryField(t *testing.T) {
	ctx := context.Background()
	s := fresh(t)
	created := time.Date(2026, 3, 4, 5, 6, 7, 890000000, time.UTC)

	want := agentloop.RunStep{
		SessionID: "s1", StepType: "execute_js_result",
		Content: "the result", ToolArgs: json.RawMessage(`{"k":"v"}`),
		DurationMs: 1234, PromptTokens: 55, CompletionTokens: 6,
		CreatedAt: created,
	}
	seq, err := s.Append(ctx, want)
	if err != nil {
		t.Fatalf("Append: %v", err)
	}

	got, err := s.LastN(ctx, "s1", 1)
	if err != nil {
		t.Fatalf("LastN: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("want 1 step, got %d", len(got))
	}
	g := got[0]
	if g.StepType != want.StepType || g.Content != want.Content || g.Seq != seq ||
		g.DurationMs != want.DurationMs || g.PromptTokens != want.PromptTokens || g.CompletionTokens != want.CompletionTokens {
		t.Errorf("fields not round-tripped:\n got %+v\nwant %+v", g, want)
	}
	if string(g.ToolArgs) != `{"k":"v"}` {
		t.Errorf("ToolArgs = %q, want %q", g.ToolArgs, `{"k":"v"}`)
	}
	if !g.CreatedAt.Equal(created) {
		t.Errorf("CreatedAt = %s, want %s", g.CreatedAt, created)
	}
}

// The whole point of the package: a session read back through a second
// Store over the same file.
func TestSessionSurvivesReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "sessions.db")

	first := open(t, path)
	if _, err := first.Append(ctx, agentloop.RunStep{
		SessionID: "s1", StepType: "user", Content: "remember this",
		ToolArgs: json.RawMessage(`{}`),
	}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := first.UpdateData(ctx, "s1", json.RawMessage(`{"carried":true}`)); err != nil {
		t.Fatalf("UpdateData: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	second := open(t, path)
	steps, err := second.LastN(ctx, "s1", 10)
	if err != nil {
		t.Fatalf("LastN after reopen: %v", err)
	}
	if len(steps) != 1 || steps[0].Content != "remember this" {
		t.Fatalf("trace did not survive reopen: %+v", steps)
	}
	sess, err := second.Get(ctx, "s1")
	if err != nil {
		t.Fatalf("Get after reopen: %v", err)
	}
	if string(sess.Data) != `{"carried":true}` {
		t.Fatalf("data did not survive reopen: %q", sess.Data)
	}
	if sess.ID != "s1" {
		t.Errorf("Session.ID = %q, want %q", sess.ID, "s1")
	}
}

// --- listing --------------------------------------------------------

func TestListOrdersByRecencyAndCarriesTheOpening(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s, err := agentloopsql.Open(filepath.Join(t.TempDir(), "s.db"), func() time.Time {
		now = now.Add(time.Minute)
		return now
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })

	for _, tc := range []struct{ id, opening string }{
		{"older", "the first question"},
		{"newer", "the second question"},
	} {
		if _, err := s.Append(ctx, agentloop.RunStep{
			SessionID: tc.id, StepType: "user", Content: tc.opening, ToolArgs: json.RawMessage(`{}`),
		}); err != nil {
			t.Fatalf("Append %s: %v", tc.id, err)
		}
		// A later, non-user step must not become the listed opening.
		if _, err := s.Append(ctx, agentloop.RunStep{
			SessionID: tc.id, StepType: "response", Content: "an answer", ToolArgs: json.RawMessage(`{}`),
		}); err != nil {
			t.Fatalf("Append response: %v", err)
		}
	}
	if err := s.Finalize(ctx, "newer", agentloop.FinalizeSummary{
		Status: "completed", StepCount: 2, PromptTokens: 10, CompletionTokens: 2,
	}); err != nil {
		t.Fatalf("Finalize: %v", err)
	}

	got, err := s.List(ctx, 0)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("want 2 sessions, got %d", len(got))
	}
	if got[0].ID != "newer" {
		t.Errorf("most recently updated should sort first, got %q", got[0].ID)
	}
	if got[0].Opening != "the second question" {
		t.Errorf("Opening = %q, want the first USER step", got[0].Opening)
	}
	if got[0].Status != "completed" || got[0].Steps != 2 || got[0].Tokens.Prompt != 10 {
		t.Errorf("finalize summary not surfaced: %+v", got[0])
	}
}

func TestListRespectsLimit(t *testing.T) {
	ctx := context.Background()
	s := fresh(t)
	for _, id := range []string{"a", "b", "c"} {
		if err := s.UpdateData(ctx, id, json.RawMessage(`{}`)); err != nil {
			t.Fatalf("UpdateData %s: %v", id, err)
		}
	}
	got, err := s.List(ctx, 2)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("want 2 sessions, got %d", len(got))
	}
}

// A run that answers without ever carrying data still has to leave a
// session behind, or it is invisible to `sessions ls`.
func TestFinalizeAloneCreatesAListableSession(t *testing.T) {
	ctx := context.Background()
	s := fresh(t)
	if err := s.Finalize(ctx, "s1", agentloop.FinalizeSummary{Status: "completed"}); err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	got, err := s.List(ctx, 0)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 1 || got[0].ID != "s1" {
		t.Fatalf("want the finalized session listed, got %+v", got)
	}
}

func TestMostRecent(t *testing.T) {
	ctx := context.Background()
	s := fresh(t)

	if _, err := s.MostRecent(ctx); !errors.Is(err, agentloopsql.ErrNoSession) {
		t.Fatalf("empty database: got %v, want ErrNoSession", err)
	}

	now := time.Now()
	for i, id := range []string{"first", "second"} {
		if _, err := s.Append(ctx, agentloop.RunStep{
			SessionID: id, StepType: "user", Content: "hi",
			ToolArgs: json.RawMessage(`{}`), CreatedAt: now.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}
	got, err := s.MostRecent(ctx)
	if err != nil {
		t.Fatalf("MostRecent: %v", err)
	}
	if got != "second" {
		t.Errorf("MostRecent = %q, want %q", got, "second")
	}
}

func TestDelete(t *testing.T) {
	ctx := context.Background()
	s := fresh(t)

	if _, err := s.Append(ctx, agentloop.RunStep{
		SessionID: "s1", StepType: "user", Content: "hi", ToolArgs: json.RawMessage(`{}`),
	}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := s.Delete(ctx, "s1"); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	exists, err := s.Exists(ctx, "s1")
	if err != nil {
		t.Fatalf("Exists: %v", err)
	}
	if exists {
		t.Error("session should be gone")
	}
	steps, err := s.LastN(ctx, "s1", 10)
	if err != nil {
		t.Fatalf("LastN: %v", err)
	}
	if len(steps) != 0 {
		t.Errorf("the trace should go with the session, got %d steps", len(steps))
	}
}

func TestDeleteUnknownSessionSaysSo(t *testing.T) {
	if err := fresh(t).Delete(context.Background(), "nope"); !errors.Is(err, agentloopsql.ErrNoSession) {
		t.Fatalf("got %v, want ErrNoSession", err)
	}
}

func TestOpenRequiresAPath(t *testing.T) {
	if _, err := agentloopsql.Open("", nil); err == nil {
		t.Fatal("want an error for an empty path")
	}
}

// Two agentloop processes pointed at one database is ordinary usage —
// a second terminal, or a script fanning out runs. Each process has its
// own connection pool, so this opens several Stores over one file and
// writes through all of them at once. WAL plus busy_timeout is what has
// to make that work; without them this deadlocks or returns
// "database is locked".
func TestConcurrentStoresOverOneFile(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "shared.db")

	const writers, perWriter = 6, 12
	errs := make(chan error, writers)

	for w := 0; w < writers; w++ {
		go func(w int) {
			store, err := agentloopsql.Open(path, nil)
			if err != nil {
				errs <- fmt.Errorf("writer %d: open: %w", w, err)
				return
			}
			defer store.Close()

			id := fmt.Sprintf("session-%d", w)
			for i := 0; i < perWriter; i++ {
				if _, err := store.Append(ctx, agentloop.RunStep{
					SessionID: id, StepType: "user",
					Content: "turn", ToolArgs: json.RawMessage(`{}`),
				}); err != nil {
					errs <- fmt.Errorf("writer %d step %d: %w", w, i, err)
					return
				}
			}
			errs <- nil
		}(w)
	}

	for w := 0; w < writers; w++ {
		select {
		case err := <-errs:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("a concurrent writer never finished — the database is locked against itself")
		}
	}

	store := open(t, path)
	for w := 0; w < writers; w++ {
		steps, err := store.LastN(ctx, fmt.Sprintf("session-%d", w), 100)
		if err != nil {
			t.Fatalf("LastN: %v", err)
		}
		if len(steps) != perWriter {
			t.Errorf("session-%d: got %d steps, want %d", w, len(steps), perWriter)
		}
	}
}

// WAL is best-effort, but it should actually happen in the ordinary
// single-opener case — otherwise every reader blocks behind the writer.
func TestOpenEnablesWAL(t *testing.T) {
	s := fresh(t)
	var mode string
	if err := s.DB().QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil {
		t.Fatalf("PRAGMA journal_mode: %v", err)
	}
	if !strings.EqualFold(mode, "wal") {
		t.Errorf("journal_mode = %q, want wal", mode)
	}
}

// busy_timeout is the setting that makes a second process wait rather
// than fail, so it has to reach every connection.
func TestOpenSetsBusyTimeout(t *testing.T) {
	s := fresh(t)
	var timeout int
	if err := s.DB().QueryRow(`PRAGMA busy_timeout`).Scan(&timeout); err != nil {
		t.Fatalf("PRAGMA busy_timeout: %v", err)
	}
	if timeout <= 0 {
		t.Errorf("busy_timeout = %d, want a positive wait", timeout)
	}
}

// --- grants ---------------------------------------------------------

// The store is a sandbox.GrantStore, held to the same contract as any other.
func TestStore_GrantStoreContract(t *testing.T) {
	agentlooptest.GrantStoreContract(t, agentlooptest.GrantStoreHarness{
		NewStore: func() sandbox.GrantStore { return fresh(t) },
	})
}

func TestGrants(t *testing.T) {
	ctx := context.Background()
	s := fresh(t)
	k := sandbox.GrantKey{Session: "s1", Func: "fetch", Key: "example.com"}

	if err := s.Grant(ctx, k, "Allow the agent to access example.com?"); err != nil {
		t.Fatalf("Grant: %v", err)
	}
	// Asking again after a restart records the same approval again.
	if err := s.Grant(ctx, k, "Allow the agent to access example.com?"); err != nil {
		t.Fatalf("Grant again: %v", err)
	}
	if err := s.Grant(ctx, sandbox.GrantKey{Session: "s1", Func: "workspace.write", Key: "a.go"}, "Allow the agent to modify a.go?"); err != nil {
		t.Fatalf("Grant: %v", err)
	}

	list, err := s.Grants(ctx, "s1")
	if err != nil {
		t.Fatalf("Grants: %v", err)
	}
	if len(list) != 2 || list[0].Label != "Allow the agent to access example.com?" || list[0].Func != "fetch" || list[0].Key != "example.com" || list[0].GrantedAt.IsZero() {
		t.Errorf("Grants = %+v, want both approvals with their labels, oldest first", list)
	}
	if other, _ := s.Grants(ctx, "s2"); len(other) != 0 {
		t.Errorf("approvals leaked to another session: %v", other)
	}

	if err := s.Revoke(ctx, "s1"); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if granted, err := s.Granted(ctx, k); err != nil || granted {
		t.Errorf("Granted after revoke = %v, %v; revoking should put the question back", granted, err)
	}
}

// A database written before grants were keyed by function and key still
// opens: the old table is dropped rather than carried over.
func TestOpenDropsTheOldGrantsTable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE session_grants (session_id TEXT NOT NULL, prompt TEXT NOT NULL, granted_at TEXT NOT NULL, PRIMARY KEY (session_id, prompt));
		INSERT INTO session_grants VALUES ('s1', 'Allow example.com?', 'x')`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	s, err := agentloopsql.Open(path, nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	s.Close()
	db, err = sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name = 'session_grants'`).Scan(&n); err != nil || n != 0 {
		t.Errorf("session_grants still exists (n=%d, err=%v)", n, err)
	}
}

// A stale grant is worse than an orphaned row: it would silently
// pre-approve a later session that happened to reuse the id.
func TestDeleteTakesGrantsWithIt(t *testing.T) {
	ctx := context.Background()
	s := fresh(t)

	if _, err := s.Append(ctx, agentloop.RunStep{
		SessionID: "s1", StepType: "user", Content: "hi", ToolArgs: json.RawMessage(`{}`),
	}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	k := sandbox.GrantKey{Session: "s1", Func: "fetch", Key: "example.com"}
	if err := s.Grant(ctx, k, "Allow the agent to access example.com?"); err != nil {
		t.Fatalf("Grant: %v", err)
	}
	if err := s.Delete(ctx, "s1"); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	granted, err := s.Granted(ctx, k)
	if err != nil {
		t.Fatalf("IsGranted: %v", err)
	}
	if granted {
		t.Error("a deleted session must not leave its approvals behind")
	}
}

// Times are compared as text, so one with fewer digits must not sort after a
// later one with more.
func TestSessionOrderHoldsForRoundTimes(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 22, 20, 0, 5, 0, time.UTC)
	for _, ns := range [][2]time.Duration{{0, 1}, {120 * time.Millisecond, 123 * time.Millisecond}, {999 * time.Millisecond, time.Second}} {
		now := base
		s, err := agentloopsql.Open(":memory:", func() time.Time { return now })
		if err != nil {
			t.Fatal(err)
		}
		for i, id := range []string{"z-older", "a-newer"} {
			now = base.Add(ns[i])
			if err := s.UpdateData(ctx, id, json.RawMessage(`{}`)); err != nil {
				t.Fatal(err)
			}
		}
		if got, err := s.MostRecent(ctx); err != nil || got != "a-newer" {
			t.Errorf("after %v and %v the most recent is %q, %v", ns[0], ns[1], got, err)
		}
		list, err := s.List(ctx, 0)
		if err != nil || !list[0].UpdatedAt.Equal(now) {
			t.Errorf("the time read back is %v, %v; want %v", list[0].UpdatedAt, err, now)
		}
		s.Close()
	}
}
