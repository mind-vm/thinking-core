package pgstore_test

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/internal/pgtest"
	"github.com/mind-vm/thinking-core/workflow/pgstore"
)

const sess = "11111111-1111-1111-1111-111111111111"

func step(content string) agentloop.RunStep {
	return agentloop.RunStep{SessionID: sess, RunID: "r1", StepType: "response", Content: content, ToolArgs: json.RawMessage(`{}`)}
}

func flush(t *testing.T, h *harness, p *pgstore.Phase) {
	t.Helper()
	ctx := context.Background()
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Flush(ctx, tx); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("Flush: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func count(t *testing.T, h *harness, q string) int {
	t.Helper()
	var n int
	if err := h.pool.QueryRow(context.Background(), q).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestPhase_FlushThenStoreMatchesPhase(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	h.ensure(sess)
	if _, err := h.st.Append(ctx, step("committed before")); err != nil {
		t.Fatal(err)
	}
	p := h.st.BeginPhase()
	for _, c := range []string{"a", "b", "c"} {
		if _, err := p.Append(ctx, step(c)); err != nil {
			t.Fatal(err)
		}
	}
	inPhase, err := p.LastN(ctx, sess, 3)
	if err != nil {
		t.Fatal(err)
	}
	flush(t, h, p)
	afterFlush, err := h.st.LastN(ctx, sess, 3)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(inPhase, afterFlush) {
		t.Errorf("phase view %+v\n != store view after Flush %+v", inPhase, afterFlush)
	}
	again, _ := p.LastN(ctx, sess, 10)
	if len(again) != 4 {
		t.Errorf("a Phase read after its own Flush returned %d steps, want 4 with no duplicates", len(again))
	}
	written := p.Written()
	if len(written) != 3 || written[0].Seq != afterFlush[0].Seq {
		t.Errorf("Written = %+v", written)
	}
}

func TestPhase_DiscardedLeavesNothing(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	h.ensure(sess)
	p := h.st.BeginPhase()
	if _, err := p.Append(ctx, step("lost")); err != nil {
		t.Fatal(err)
	}
	_ = p.UpdateData(ctx, sess, json.RawMessage(`{"x":1}`))
	_ = p.Finalize(ctx, sess, agentloop.FinalizeSummary{Status: "failed"})

	if n := count(t, h, "SELECT count(*) FROM steps"); n != 0 {
		t.Errorf("%d step rows from a phase nobody flushed", n)
	}
	got, _ := h.st.Get(ctx, sess)
	if got.Data != nil {
		t.Errorf("committed Data = %s, want none", got.Data)
	}
	if n := count(t, h, "SELECT count(*) FROM sessions WHERE last_summary IS NOT NULL"); n != 0 {
		t.Error("an unflushed Finalize reached the table")
	}
	// But the phase itself reads its own writes.
	if g, _ := p.Get(ctx, sess); string(g.Data) != `{"x":1}` {
		t.Errorf("phase Get = %s, want its own UpdateData", g.Data)
	}

	// A rolled-back flush is as good as no flush.
	tx, _ := h.pool.Begin(ctx)
	if err := p.Flush(ctx, tx); err != nil {
		t.Fatal(err)
	}
	_ = tx.Rollback(ctx)
	if n := count(t, h, "SELECT count(*) FROM steps"); n != 0 {
		t.Errorf("%d step rows after a rolled-back Flush", n)
	}
	// ...and the same phase can be flushed again for real.
	flush(t, h, p)
	if n := count(t, h, "SELECT count(*) FROM steps"); n != 1 {
		t.Errorf("%d step rows after the retried Flush, want 1", n)
	}
}

func TestPhase_FlushWritesSessionState(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	// UpdateData alone brings the session into being, steps may then use it.
	p := h.st.BeginPhase()
	_ = p.UpdateData(ctx, sess, json.RawMessage(`{"n":1}`))
	_ = p.UpdateData(ctx, sess, json.RawMessage(`{"n":2}`))
	if _, err := p.Append(ctx, step("s")); err != nil {
		t.Fatal(err)
	}
	_ = p.Finalize(ctx, sess, agentloop.FinalizeSummary{Status: "completed", StepCount: 1})
	flush(t, h, p)
	got, err := h.st.Get(ctx, sess)
	if err != nil || strings.ReplaceAll(string(got.Data), " ", "") != `{"n":2}` {
		t.Errorf("Get = %+v, %v; want the last UpdateData", got, err)
	}
	if n := count(t, h, "SELECT count(*) FROM sessions WHERE last_summary->>'status' = 'completed'"); n != 1 {
		t.Error("Finalize summary not stored")
	}
	if n := count(t, h, "SELECT count(*) FROM steps"); n != 1 {
		t.Error("step not stored")
	}
}

func TestStore_NULAndEscapedNULRoundTrip(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	h.ensure(sess)
	args := json.RawMessage(`{"s":"a\u0000b"}`)
	s := step("x\x00y")
	s.ToolArgs = args
	for name, st := range map[string]agentloop.StepStore{"store": h.st, "phase": h.st.BeginPhase()} {
		h.reset()
		h.ensure(sess)
		if _, err := st.Append(ctx, s); err != nil {
			t.Fatalf("%s: Append: %v", name, err)
		}
		if p, ok := st.(*pgstore.Phase); ok {
			flush(t, h, p)
		}
		got, err := h.st.LastN(ctx, sess, 1)
		if err != nil || len(got) != 1 {
			t.Fatalf("%s: LastN = %+v, %v", name, got, err)
		}
		if got[0].Content != "x�y" {
			t.Errorf("%s: content %q, want NUL replaced by U+FFFD", name, got[0].Content)
		}
		if string(got[0].ToolArgs) != string(args) {
			t.Errorf("%s: tool_args %s, want it verbatim %s", name, got[0].ToolArgs, args)
		}
	}
}

func TestPhaseCalls_ForgetIsBufferedUntilFlush(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	k := sandbox.CallKey{Session: sess, Seq: 7, Index: 0}
	p := h.st.BeginPhase()
	if err := p.Calls().Put(ctx, k, sandbox.CallRecord{Name: "send", Result: json.RawMessage(`1`)}); err != nil {
		t.Fatal(err)
	}
	// Put is visible to everyone at once: it records a side effect.
	if _, ok, _ := h.st.Calls().Get(ctx, k); !ok {
		t.Fatal("Put was not autocommitted")
	}
	if err := p.Calls().Forget(ctx, sess, 7); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := h.st.Calls().Get(ctx, k); !ok {
		t.Error("another reader lost the record before Flush")
	}
	if _, ok, _ := p.Calls().Get(ctx, k); ok {
		t.Error("the phase still sees a record it forgot")
	}
	flush(t, h, p)
	if _, ok, _ := h.st.Calls().Get(ctx, k); ok {
		t.Error("record survived Flush")
	}
	// Forgetting marks rather than deletes.
	if n := count(t, h, "SELECT count(*) FROM pack_calls WHERE forgotten_at IS NOT NULL"); n != 1 {
		t.Errorf("%d forgotten rows, want 1", n)
	}
}

func TestPhaseCalls_PutAfterForgetSurvivesFlush(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	p := h.st.BeginPhase()
	c := p.Calls()
	old := sandbox.CallKey{Session: sess, Seq: 7, Index: 0}
	fresh := sandbox.CallKey{Session: sess, Seq: 7, Index: 1}
	_ = c.Put(ctx, old, sandbox.CallRecord{Name: "a", Result: json.RawMessage(`1`)})
	_ = c.Forget(ctx, sess, 7)
	_ = c.Put(ctx, fresh, sandbox.CallRecord{Name: "b", Result: json.RawMessage(`2`)})
	flush(t, h, p)
	if _, ok, _ := h.st.Calls().Get(ctx, old); ok {
		t.Error("the forgotten record survived")
	}
	if _, ok, _ := h.st.Calls().Get(ctx, fresh); !ok {
		t.Error("a record written after the Forget was wiped by Flush")
	}
}

func TestStore_SeqGrowsAcrossConnections(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.New(t)
	st := pgstore.New(pool)
	if err := st.CreateSession(ctx, pool, sess, "m", "sys"); err != nil {
		t.Fatal(err)
	}
	last := int64(0)
	// Alternating between independent stores' appends over a pool of several
	// connections: a sequence with CACHE > 1 would hand out per-connection
	// blocks and go backwards here.
	for i := 0; i < 40; i++ {
		seq, err := st.Append(ctx, step("s"))
		if err != nil {
			t.Fatal(err)
		}
		if seq <= last {
			t.Fatalf("Seq %d after %d", seq, last)
		}
		last = seq
	}
}

func TestStore_StepsAfterAndSession(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	if err := h.st.CreateSession(ctx, h.pool, sess, "gpt", "be brief"); err != nil {
		t.Fatal(err)
	}
	var seqs []int64
	for _, c := range []string{"a", "b", "c"} {
		s, err := h.st.Append(ctx, step(c))
		if err != nil {
			t.Fatal(err)
		}
		seqs = append(seqs, s)
	}
	got, err := h.st.StepsAfter(ctx, sess, seqs[0], 10)
	if err != nil || len(got) != 2 || got[0].Content != "b" || got[1].Content != "c" {
		t.Errorf("StepsAfter = %+v, %v", got, err)
	}
	if got, _ := h.st.StepsAfter(ctx, sess, 0, 1); len(got) != 1 || got[0].Content != "a" {
		t.Errorf("limit not honoured: %+v", got)
	}
	s, _ := h.st.Get(ctx, sess)
	if s.Model != "gpt" || s.SystemPrompt != "be brief" || s.ID != sess {
		t.Errorf("Get = %+v", s)
	}
}

func deferAll(string) bool { return true }

// A deferred Put is the outbox's receipt: it must not outlive a phase that
// never committed, or the retry is answered from cache and the intent is lost.
func TestPhaseCalls_DeferredPutWaitsForFlush(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	k := sandbox.CallKey{Session: sess, Seq: 7, Index: 0}
	p := h.st.BeginPhase()
	p.DeferPuts(deferAll)
	want := sandbox.CallRecord{Name: "send", ArgsHash: "h", Result: json.RawMessage(`{"ok":true}`)}
	if err := p.Calls().Put(ctx, k, want); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := h.st.Calls().Get(ctx, k); ok {
		t.Fatal("deferred Put was visible to another reader before Flush")
	}
	got, ok, err := p.Calls().Get(ctx, k)
	if err != nil || !ok || got.Name != "send" || string(got.Result) != `{"ok":true}` {
		t.Fatalf("the phase cannot read its own deferred Put: %+v %v %v", got, ok, err)
	}
	flush(t, h, p)
	got, ok, _ = h.st.Calls().Get(ctx, k)
	if !ok || got.Name != "send" || got.ArgsHash != "h" || string(got.Result) != `{"ok":true}` {
		t.Fatalf("after Flush a fresh reader sees %+v %v", got, ok)
	}
}

func TestPhaseCalls_DiscardedPhaseLeavesNoRow(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	p := h.st.BeginPhase()
	p.DeferPuts(deferAll)
	if err := p.Calls().Put(ctx, sandbox.CallKey{Session: sess, Seq: 7, Index: 0}, sandbox.CallRecord{Name: "send"}); err != nil {
		t.Fatal(err)
	}
	if n := count(t, h, "SELECT count(*) FROM pack_calls"); n != 0 {
		t.Errorf("%d rows after a dropped phase, want 0", n)
	}
}

func TestPhaseCalls_RolledBackFlushLeavesNoRow(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	p := h.st.BeginPhase()
	p.DeferPuts(deferAll)
	_ = p.Calls().Put(ctx, sandbox.CallKey{Session: sess, Seq: 7, Index: 0}, sandbox.CallRecord{Name: "send"})
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Flush(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if n := count(t, h, "SELECT count(*) FROM pack_calls"); n != 0 {
		t.Errorf("%d rows after a rolled-back flush, want 0", n)
	}
	// The retry flushes the same phase again.
	flush(t, h, p)
	if n := count(t, h, "SELECT count(*) FROM pack_calls"); n != 1 {
		t.Errorf("%d rows after the retried flush, want 1", n)
	}
}

func TestPhaseCalls_DeferredPutAndForgetSameSeq(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	p := h.st.BeginPhase()
	p.DeferPuts(deferAll)
	c := p.Calls()
	old := sandbox.CallKey{Session: sess, Seq: 7, Index: 0}
	fresh := sandbox.CallKey{Session: sess, Seq: 7, Index: 1}
	_ = c.Put(ctx, old, sandbox.CallRecord{Name: "a", Result: json.RawMessage(`1`)})
	_ = c.Forget(ctx, sess, 7)
	if _, ok, _ := c.Get(ctx, old); ok {
		t.Error("the phase still reads a deferred record it forgot")
	}
	_ = c.Put(ctx, fresh, sandbox.CallRecord{Name: "b", Result: json.RawMessage(`2`)})
	if _, ok, _ := c.Get(ctx, fresh); !ok {
		t.Error("the phase cannot read a deferred Put made after its Forget")
	}
	flush(t, h, p)
	if _, ok, _ := h.st.Calls().Get(ctx, old); ok {
		t.Error("the record put before the Forget survived")
	}
	if _, ok, _ := h.st.Calls().Get(ctx, fresh); !ok {
		t.Error("the record put after the Forget was forgotten by Flush")
	}
	if n := count(t, h, "SELECT count(*) FROM pack_calls WHERE forgotten_at IS NULL"); n != 1 {
		t.Errorf("%d live rows, want 1", n)
	}
}

func TestPhaseCalls_NonMatchingPutStillAutocommits(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	p := h.st.BeginPhase()
	p.DeferPuts(func(name string) bool { return name == "outbox" })
	c := p.Calls()
	plain := sandbox.CallKey{Session: sess, Seq: 7, Index: 0}
	held := sandbox.CallKey{Session: sess, Seq: 7, Index: 1}
	_ = c.Put(ctx, plain, sandbox.CallRecord{Name: "readFile"})
	_ = c.Put(ctx, held, sandbox.CallRecord{Name: "outbox"})
	if _, ok, _ := h.st.Calls().Get(ctx, plain); !ok {
		t.Error("a non-matching Put was held back")
	}
	if _, ok, _ := h.st.Calls().Get(ctx, held); ok {
		t.Error("a matching Put was not held back")
	}
}
