package pgstore_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/agentlooptest"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/internal/pgtest"
	"github.com/mind-vm/thinking-core/workflow/pgstore"
)

// harness gives one test one database and empties it between the contract's
// NewStore calls, so a contract's dozens of subtests do not each pay for a
// database. The sequence is not reset: Seq only has to grow.
type harness struct {
	t    *testing.T
	pool *pgxpool.Pool
	st   *pgstore.Store
}

func newHarness(t *testing.T) *harness {
	pool := pgtest.New(t)
	return &harness{t: t, pool: pool, st: pgstore.New(pool)}
}

func (h *harness) reset() {
	if _, err := h.pool.Exec(context.Background(), "TRUNCATE sessions, pack_calls CASCADE"); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) ensure(id string) {
	if err := h.st.CreateSession(context.Background(), h.pool, id, "", ""); err != nil {
		h.t.Fatal(err)
	}
}

func TestStore_StepStoreContract(t *testing.T) {
	h := newHarness(t)
	agentlooptest.StepStoreContract(t, agentlooptest.StepStoreHarness{
		NewStore:      func() agentloop.StepStore { h.reset(); return h.st },
		EnsureSession: h.ensure,
	})
}

func TestPhase_StepStoreContract(t *testing.T) {
	h := newHarness(t)
	agentlooptest.StepStoreContract(t, agentlooptest.StepStoreHarness{
		NewStore:      func() agentloop.StepStore { h.reset(); return h.st.BeginPhase() },
		EnsureSession: h.ensure,
	})
}

func TestStore_SessionStoreContract(t *testing.T) {
	h := newHarness(t)
	agentlooptest.SessionStoreContract(t, agentlooptest.SessionStoreHarness{
		NewStore: func() agentloop.SessionStore { h.reset(); return h.st },
	})
}

func TestPhase_SessionStoreContract(t *testing.T) {
	h := newHarness(t)
	agentlooptest.SessionStoreContract(t, agentlooptest.SessionStoreHarness{
		NewStore: func() agentloop.SessionStore { h.reset(); return h.st.BeginPhase() },
	})
}

func TestGrants_GrantStoreContract(t *testing.T) {
	h := newHarness(t)
	agentlooptest.GrantStoreContract(t, agentlooptest.GrantStoreHarness{
		NewStore:      func() sandbox.GrantStore { h.reset(); return h.st.Grants() },
		EnsureSession: h.ensure,
	})
}

func TestCalls_CallCacheContract(t *testing.T) {
	h := newHarness(t)
	agentlooptest.CallCacheContract(t, agentlooptest.CallCacheHarness{
		NewCache: func() sandbox.CallCache { h.reset(); return h.st.Calls() },
	})
}

// A Phase's cache is held to the same contract: inside the phase a buffered
// Forget has to read as a Forget, or the replay would answer from records the
// script already consumed.
func TestPhaseCalls_CallCacheContract(t *testing.T) {
	h := newHarness(t)
	agentlooptest.CallCacheContract(t, agentlooptest.CallCacheHarness{
		NewCache: func() sandbox.CallCache { h.reset(); return h.st.BeginPhase().Calls() },
	})
}

// With every Put deferred the cache must still behave as a cache to the
// phase that holds it.
func TestPhaseCalls_DeferredCallCacheContract(t *testing.T) {
	h := newHarness(t)
	agentlooptest.CallCacheContract(t, agentlooptest.CallCacheHarness{
		NewCache: func() sandbox.CallCache {
			h.reset()
			p := h.st.BeginPhase()
			p.DeferPuts(func(string) bool { return true })
			return p.Calls()
		},
	})
}
