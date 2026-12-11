package workflow

import (
	"context"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/llm"
	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
	"github.com/mind-vm/thinking-core/workflow/internal/pgtest"
)

// rig is one engine on its own database, talking to a scripted model.
type rig struct {
	t      *testing.T
	pool   *pgxpool.Pool
	llm    *fakellm.Server
	eng    *Engine
	tenant Tenant
}

// quietLogger hides the engine's and River's logs unless WORKFLOW_TEST_LOG is
// set, which is how a failing test is looked into.
func quietLogger() *slog.Logger {
	if os.Getenv("WORKFLOW_TEST_LOG") != "" {
		return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func newEngine(t *testing.T, pool *pgxpool.Pool, srv *fakellm.Server, mod func(*Options)) *Engine {
	t.Helper()
	client, err := llm.NewOpenAI(llm.Config{APIKey: "k", BaseURL: srv.URL, ChatModel: "m", MaxRetries: -1})
	if err != nil {
		t.Fatal(err)
	}
	opts := Options{Pool: pool, LLM: client, Workers: 4, Logger: quietLogger()}
	if mod != nil {
		mod(&opts)
	}
	e, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func newRigParts(t *testing.T, replies ...string) (*pgxpool.Pool, *fakellm.Server) {
	t.Helper()
	return pgtest.New(t), fakellm.New(t, replies...)
}

func newRig(t *testing.T, mod func(*Options), replies ...string) *rig {
	t.Helper()
	pool, srv := newRigParts(t, replies...)
	e := newEngine(t, pool, srv, mod)
	tenant, _, err := e.CreateTenant(context.Background(), "acme")
	if err != nil {
		t.Fatal(err)
	}
	return &rig{t: t, pool: pool, llm: srv, eng: e, tenant: tenant}
}

// define publishes a definition with the given packs and limits.
func (r *rig) define(id string, packs []string, limits Limits) Definition {
	r.t.Helper()
	d, err := r.eng.PutDefinition(context.Background(), r.tenant.ID, Definition{ID: id, Model: "m", Packs: packs, Limits: limits})
	if err != nil {
		r.t.Fatal(err)
	}
	return d
}

func (r *rig) start(def, msg string) Agent {
	r.t.Helper()
	a, err := r.eng.Start(context.Background(), r.tenant.ID, StartSpec{Definition: def, Message: msg})
	if err != nil {
		r.t.Fatal(err)
	}
	return a
}

// run starts the worker and stops it when the test ends. Stopping cancels:
// a test that leaves a phase hanging must not hold the suite for minutes.
func (r *rig) run() {
	r.t.Helper()
	runWorker(r.t, r.eng)
}

func runWorker(t *testing.T, e *Engine) {
	t.Helper()
	if err := e.StartWorker(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := e.StopAndCancel(ctx); err != nil {
			t.Errorf("stop engine: %v", err)
		}
	})
}

// eventually polls cond until it holds. Tests wait on database state, never
// on a fixed sleep: the assertion is the state, the timeout only the bound.
func eventually(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", timeout, what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (r *rig) agent(id string) Agent {
	r.t.Helper()
	a, err := r.eng.Get(context.Background(), r.tenant.ID, id)
	if err != nil {
		r.t.Fatal(err)
	}
	return a
}

func (r *rig) waitStatus(id string, want Status, timeout time.Duration) Agent {
	r.t.Helper()
	var a Agent
	eventually(r.t, "agent "+id+" to be "+string(want), timeout, func() bool {
		a = r.agent(id)
		if a.Status != want && (a.Status == StatusFailed || a.Status == StatusKilled) && want != a.Status {
			r.t.Fatalf("agent reached %s (%s) while waiting for %s", a.Status, a.Failure, want)
		}
		return a.Status == want
	})
	return a
}

func (r *rig) stepTypes(id string) []string {
	r.t.Helper()
	steps, err := r.eng.store.StepsAfter(context.Background(), id, 0, 0)
	if err != nil {
		r.t.Fatal(err)
	}
	var out []string
	for _, s := range steps {
		out = append(out, s.StepType)
	}
	return out
}

func (r *rig) steps(id string) []agentloop.RunStep {
	r.t.Helper()
	steps, err := r.eng.store.StepsAfter(context.Background(), id, 0, 0)
	if err != nil {
		r.t.Fatal(err)
	}
	return steps
}

func (r *rig) count(q string, args ...any) int {
	r.t.Helper()
	var n int
	if err := r.pool.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		r.t.Fatal(err)
	}
	return n
}

func (r *rig) jobStates(agentID string) []string {
	r.t.Helper()
	rows, err := r.pool.Query(context.Background(),
		`SELECT state::text FROM river_job WHERE kind = 'agent_phase' AND args->>'agent_id' = $1 ORDER BY id`, agentID)
	if err != nil {
		r.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			r.t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

func equal(a, b []string) bool { return strings.Join(a, ",") == strings.Join(b, ",") }
