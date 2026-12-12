package pgstore

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"

	"github.com/jackc/pgx/v5"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
)

// Phase is one phase of an agent's run as the loop sees it: a StepStore and
// SessionStore that remember what was written and a CallCache that defers
// what can wait. Flush writes the lot inside a transaction the caller owns;
// a Phase that is dropped instead leaves no step, no session update and no
// forgotten call behind.
//
// That is what lets a phase fail (a transient model error, a fenced epoch, a
// kill) and be retried without a core change: the loop believes it wrote its
// error step, and the engine decides it did not.
//
// A call-cache Put is not buffered by default. The record says a side effect
// happened, and it has to survive a rollback, or the retried phase would send
// the mail again. DeferPuts is the exception for a record that says the
// opposite: that an effect is only promised, as an outbox intent is until the
// phase commits. That record must not outlive an effect that never happened,
// or the retry is answered from the cache and the promise is lost.
type Phase struct {
	s *Store

	mu      sync.Mutex
	steps   []agentloop.RunStep
	data    map[string]json.RawMessage // buffered UpdateData, last wins
	final   map[string]agentloop.FinalizeSummary
	forgets []forget
	kept    map[forget]map[int]bool // indexes Put after a buffered Forget

	deferPut func(name string) bool
	puts     []sandbox.CallKey // deferred Puts in arrival order, for Flush
	putRecs  map[sandbox.CallKey]sandbox.CallRecord
}

var (
	_ agentloop.StepStore    = (*Phase)(nil)
	_ agentloop.SessionStore = (*Phase)(nil)
)

type forget struct {
	session string
	seq     int64
}

// DeferPuts holds back every call-cache Put whose function name match accepts
// until Flush, which writes them in the caller's transaction. Others still
// commit at once. Call it before the script runs.
func (p *Phase) DeferPuts(match func(name string) bool) {
	p.mu.Lock()
	p.deferPut = match
	p.mu.Unlock()
}

// DropPuts discards the deferred Puts whose function name match accepts, so
// that Flush does not write them. It is for a record that is only true if the
// phase ends a certain way: a phase that does not end that way must leave no
// record, or its re-run is answered from the cache and never does the call.
func (p *Phase) DropPuts(match func(name string) bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	kept := p.puts[:0]
	for _, k := range p.puts {
		if match(p.putRecs[k].Name) {
			delete(p.putRecs, k)
			continue
		}
		kept = append(kept, k)
	}
	p.puts = kept
}

// BeginPhase starts a buffered view of the store.
func (s *Store) BeginPhase() *Phase {
	return &Phase{s: s, data: map[string]json.RawMessage{}, final: map[string]agentloop.FinalizeSummary{}, kept: map[forget]map[int]bool{}, putRecs: map[sandbox.CallKey]sandbox.CallRecord{}}
}

// Append implements agentloop.StepStore. The Seq is taken from the shared
// sequence now, not at flush: the loop needs it straight away, because a
// suspended script is named by the Seq of the step that holds it. A phase
// that is dropped leaves a gap, which the contract allows.
func (p *Phase) Append(ctx context.Context, step agentloop.RunStep) (int64, error) {
	var seq int64
	if err := p.s.pool.QueryRow(ctx, "SELECT nextval('step_seq')").Scan(&seq); err != nil {
		return 0, fmt.Errorf("pgstore: allocate seq: %w", err)
	}
	step.Seq = seq
	step.CreatedAt = stamp(step.CreatedAt)
	step.Content = clean(step.Content)
	step.ToolArgs = append(json.RawMessage(nil), step.ToolArgs...)
	p.mu.Lock()
	p.steps = append(p.steps, step)
	p.mu.Unlock()
	return seq, nil
}

// LastN implements agentloop.StepStore: the committed rows and this phase's
// own, so the loop reads back what it just wrote. Rows are merged by Seq, and
// a Seq present on both sides counts once, which is what a Phase read after
// its Flush looks like.
func (p *Phase) LastN(ctx context.Context, id string, n int) ([]agentloop.RunStep, error) {
	committed, err := lastN(ctx, p.s.pool, id, n)
	if err != nil {
		return nil, err
	}
	seen := make(map[int64]bool, len(committed))
	for _, st := range committed {
		seen[st.Seq] = true
	}
	p.mu.Lock()
	for _, st := range p.steps {
		if st.SessionID == id && !seen[st.Seq] {
			committed = append(committed, st)
		}
	}
	p.mu.Unlock()
	sort.Slice(committed, func(i, j int) bool { return committed[i].Seq < committed[j].Seq })
	if n > 0 && len(committed) > n {
		committed = committed[len(committed)-n:]
	}
	return committed, nil
}

// Get implements agentloop.SessionStore with the phase's own UpdateData laid
// over the stored session.
func (p *Phase) Get(ctx context.Context, id string) (agentloop.Session, error) {
	sess, err := getSession(ctx, p.s.pool, id)
	if err != nil {
		return sess, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if d, ok := p.data[id]; ok {
		sess.ID = id
		sess.Data = d
	}
	return sess, nil
}

// Exists implements agentloop.SessionStore. A session UpdateData has been
// called for exists, as it will once the phase is flushed.
func (p *Phase) Exists(ctx context.Context, id string) (bool, error) {
	p.mu.Lock()
	_, buffered := p.data[id]
	p.mu.Unlock()
	if buffered {
		return true, nil
	}
	return sessionExists(ctx, p.s.pool, id)
}

// UpdateData implements agentloop.SessionStore. The last call wins, as it
// would have written.
func (p *Phase) UpdateData(_ context.Context, id string, snapshot json.RawMessage) error {
	p.mu.Lock()
	p.data[id] = append(json.RawMessage(nil), snapshot...)
	p.mu.Unlock()
	return nil
}

// Finalize implements agentloop.SessionStore.
func (p *Phase) Finalize(_ context.Context, id string, sum agentloop.FinalizeSummary) error {
	p.mu.Lock()
	p.final[id] = sum
	p.mu.Unlock()
	return nil
}

// Written returns the steps this phase appended, in order, with their Seq.
// The engine turns them into events once the phase has committed.
func (p *Phase) Written() []agentloop.RunStep {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]agentloop.RunStep(nil), p.steps...)
}

// Flush writes everything the phase buffered through tx. The caller commits.
// Flushing again after a rollback is fine; after a commit it fails on the
// duplicate Seq, which is the loud outcome that wants.
func (p *Phase) Flush(ctx context.Context, tx pgx.Tx) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	// Sessions first: UpdateData may be what brings the session a step
	// belongs to into being.
	for id, d := range p.data {
		if err := upsertData(ctx, tx, id, d); err != nil {
			return err
		}
	}
	if len(p.steps) > 0 {
		var b pgx.Batch
		for _, st := range p.steps {
			b.Queue(insertStepSQL, stepArgs(st)...)
		}
		res := tx.SendBatch(ctx, &b)
		for _, st := range p.steps {
			if _, err := res.Exec(); err != nil {
				_ = res.Close()
				return fmt.Errorf("pgstore: flush step %d of session %s: %w", st.Seq, st.SessionID, err)
			}
		}
		if err := res.Close(); err != nil {
			return fmt.Errorf("pgstore: flush steps: %w", err)
		}
		touched := map[string]bool{}
		for _, st := range p.steps {
			if !touched[st.SessionID] {
				touched[st.SessionID] = true
				if _, err := tx.Exec(ctx, `UPDATE sessions SET updated_at = now() WHERE id = $1`, st.SessionID); err != nil {
					return fmt.Errorf("pgstore: touch session %s: %w", st.SessionID, err)
				}
			}
		}
	}
	for id, sum := range p.final {
		if err := finalize(ctx, tx, id, sum); err != nil {
			return err
		}
	}
	// Puts before forgets: a record put before a Forget is then forgotten, one
	// put after it is in kept and survives, as when both ran at once.
	for _, k := range p.puts {
		if err := putCall(ctx, tx, k, p.putRecs[k]); err != nil {
			return err
		}
	}
	for _, f := range p.forgets {
		var keep []int32
		for idx := range p.kept[f] {
			keep = append(keep, int32(idx))
		}
		if err := forgetCalls(ctx, tx, f.session, f.seq, keep); err != nil {
			return err
		}
	}
	return nil
}

// Calls returns the phase's call cache: Get and Put go to the database at
// once, Forget waits for Flush.
func (p *Phase) Calls() sandbox.CallCache { return phaseCalls{p} }

type phaseCalls struct{ p *Phase }

// Get implements sandbox.CallCache. A record the phase has asked to forget
// reads as gone, so the loop sees its own Forget even though no other reader
// does yet.
func (c phaseCalls) Get(ctx context.Context, k sandbox.CallKey) (sandbox.CallRecord, bool, error) {
	f := forget{k.Session, k.Seq}
	c.p.mu.Lock()
	hidden := c.p.hasForget(f) && !c.p.kept[f][k.Index]
	if hidden {
		c.p.mu.Unlock()
		return sandbox.CallRecord{}, false, nil
	}
	if r, ok := c.p.putRecs[k]; ok {
		c.p.mu.Unlock()
		return r, true, nil
	}
	c.p.mu.Unlock()
	return getCall(ctx, c.p.s.pool, k)
}

// Put implements sandbox.CallCache. Unless DeferPuts claimed the name it is
// NOT deferred: the record says a side effect happened, and a rolled-back
// phase did not undo the effect. Held back, the retried phase would find no
// record and run a Write or Irreversible call a second time.
func (c phaseCalls) Put(ctx context.Context, k sandbox.CallKey, r sandbox.CallRecord) error {
	c.p.mu.Lock()
	deferred := c.p.deferPut != nil && c.p.deferPut(r.Name)
	c.p.mu.Unlock()
	if !deferred {
		if err := putCall(ctx, c.p.s.pool, k, r); err != nil {
			return err
		}
	}
	f := forget{k.Session, k.Seq}
	c.p.mu.Lock()
	if deferred {
		if _, ok := c.p.putRecs[k]; !ok {
			c.p.puts = append(c.p.puts, k)
		}
		c.p.putRecs[k] = r
	} else if _, ok := c.p.putRecs[k]; ok {
		// The autocommitted record supersedes a held one for the same key;
		// Flush must not write the older one over it.
		delete(c.p.putRecs, k)
		for i, pk := range c.p.puts {
			if pk == k {
				c.p.puts = append(c.p.puts[:i], c.p.puts[i+1:]...)
				break
			}
		}
	}
	if c.p.hasForget(f) {
		if c.p.kept[f] == nil {
			c.p.kept[f] = map[int]bool{}
		}
		c.p.kept[f][k.Index] = true
	}
	c.p.mu.Unlock()
	return nil
}

// Forget implements sandbox.CallCache. It IS deferred: forgetting at once and
// then rolling back would leave a retried or fenced phase with no record of
// what its script already did, and its replay would do it again.
func (c phaseCalls) Forget(_ context.Context, session string, seq int64) error {
	f := forget{session, seq}
	c.p.mu.Lock()
	if !c.p.hasForget(f) {
		c.p.forgets = append(c.p.forgets, f)
	}
	c.p.mu.Unlock()
	return nil
}

func (p *Phase) hasForget(f forget) bool {
	for _, g := range p.forgets {
		if g == f {
			return true
		}
	}
	return false
}
