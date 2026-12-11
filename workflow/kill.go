package workflow

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// killChannel carries the id of an agent whose in-flight phase must stop now.
const killChannel = "workflow_kill"

// errKilled is the cause of a work context cancelled because its agent was
// killed. It is how the worker tells a kill, whose phase is simply dropped,
// from a shutdown, whose job must go back to the queue.
var errKilled = errors.New("workflow: agent killed")

// runs knows which agents this process is working on, so a kill notification
// can reach the phase it concerns. A hard kill without it would wait for the
// phase to end by itself, which can be minutes.
type runs struct {
	mu sync.Mutex
	m  map[string]*registration
}

// registration is one job's claim on an agent. A job's deferred cleanup can
// run after its successor for the same agent has registered; comparing
// registrations is what keeps it from unregistering the successor.
type registration struct{ cancel context.CancelCauseFunc }

func newRuns() *runs { return &runs{m: map[string]*registration{}} }

// begin registers an agent's phase and returns the context to run it in and
// the function that unregisters it.
func (r *runs) begin(ctx context.Context, agentID string) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	reg := &registration{cancel}
	r.mu.Lock()
	r.m[agentID] = reg
	r.mu.Unlock()
	return ctx, func() {
		r.mu.Lock()
		if r.m[agentID] == reg {
			delete(r.m, agentID)
		}
		r.mu.Unlock()
		cancel(nil)
	}
}

func (r *runs) kill(agentID string) {
	r.mu.Lock()
	reg := r.m[agentID]
	r.mu.Unlock()
	if reg != nil {
		reg.cancel(errKilled)
	}
}

// listenKills delivers kill notifications to the registry until ctx ends. It
// owns a connection outside the pool: LISTEN is per connection, and a pooled
// one would be handed back to someone else with the subscription on it.
// Notifications are not queued for a listener that is away, which is why a
// kill also bumps the epoch: the fence at commit is what makes a missed
// notification only a slower kill.
func listenKills(ctx context.Context, pool *pgxpool.Pool, r *runs, log *slog.Logger, listening func()) {
	for ctx.Err() == nil {
		if err := listenOnce(ctx, pool, r, listening); err != nil && ctx.Err() == nil {
			log.Warn("workflow: kill listener lost its connection", "error", err)
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
		}
	}
}

func listenOnce(ctx context.Context, pool *pgxpool.Pool, r *runs, listening func()) error {
	conn, err := pgx.ConnectConfig(ctx, pool.Config().ConnConfig)
	if err != nil {
		return err
	}
	defer conn.Close(context.WithoutCancel(ctx))
	if _, err := conn.Exec(ctx, "LISTEN "+killChannel); err != nil {
		return err
	}
	// Workers start only once a kill sent from here on can be heard.
	listening()
	for {
		n, err := conn.WaitForNotification(ctx)
		if err != nil {
			return err
		}
		r.kill(n.Payload)
	}
}
