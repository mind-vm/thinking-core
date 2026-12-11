package workflow

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"

	"github.com/mind-vm/thinking-core/workflow/internal/pgtest"
)

// probeWorker is a stand-in for the phase worker that does only what the
// design depends on River allowing: complete the running job and insert the
// agent's next one in the same transaction.
type probeWorker struct {
	river.WorkerDefaults[PhaseArgs]
	client *river.Client[pgx.Tx]
	pool   interface {
		Begin(context.Context) (pgx.Tx, error)
	}
	running chan struct{} // closed when the first run has started
	release chan struct{} // the first run waits for it
	skipped chan bool     // whether the insert after JobCompleteTx was refused
	runs    atomic.Int32
}

func (w *probeWorker) Work(ctx context.Context, job *river.Job[PhaseArgs]) error {
	if w.runs.Add(1) > 1 {
		return nil // the successor: nothing more to prove
	}
	close(w.running)
	<-w.release
	tx, err := w.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // a committed tx makes this a no-op
	if _, err := river.JobCompleteTx[*riverpgxv5.Driver](ctx, tx, job); err != nil {
		return err
	}
	res, err := w.client.InsertTx(ctx, tx, PhaseArgs{AgentID: job.Args.AgentID}, phaseInsertOpts(time.Time{}))
	if err != nil {
		return err
	}
	w.skipped <- res.UniqueSkippedAsDuplicate
	return tx.Commit(ctx)
}

// The whole hand-over between phase jobs rests on one claim about River: a
// job completed in a transaction does not block, in that same transaction,
// the insert of its successor, although both are the same kind with the same
// args and the first was running a moment ago. The control half proves the
// uniqueness is real, so the claim is not satisfied by a missing constraint.
func TestRiverUnique_CompleteThenInsertInOneTx(t *testing.T) {
	pool := pgtest.New(t)
	w := &probeWorker{pool: pool, running: make(chan struct{}), release: make(chan struct{}), skipped: make(chan bool, 1)}
	ws := river.NewWorkers()
	river.AddWorker(ws, w)
	client, err := river.NewClient(riverpgxv5.New(pool), &river.Config{
		Workers: ws, Queues: map[string]river.QueueConfig{QueueAgents: {MaxWorkers: 2}}, Logger: quietLogger(),
	})
	if err != nil {
		t.Fatal(err)
	}
	w.client = client
	ctx := context.Background()
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.StopAndCancel(context.Background()) })

	const agent = "11111111-1111-1111-1111-111111111111"
	first, err := client.Insert(ctx, PhaseArgs{AgentID: agent}, nil)
	if err != nil || first.UniqueSkippedAsDuplicate {
		t.Fatalf("first insert: %+v, %v", first, err)
	}
	select {
	case <-w.running:
	case <-time.After(15 * time.Second):
		t.Fatal("the job never started")
	}

	// Control: while it runs, a second job for the same agent is refused.
	dup, err := client.Insert(ctx, PhaseArgs{AgentID: agent}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !dup.UniqueSkippedAsDuplicate {
		t.Fatal("control failed: a job for an agent whose job is running was accepted, so the uniqueness this test relies on is not in force")
	}
	// ...and another agent is not affected.
	other, err := client.Insert(ctx, PhaseArgs{AgentID: "22222222-2222-2222-2222-222222222222"}, nil)
	if err != nil || other.UniqueSkippedAsDuplicate {
		t.Fatalf("a job for another agent was refused: %+v, %v", other, err)
	}

	close(w.release)
	select {
	case skipped := <-w.skipped:
		if skipped {
			t.Fatal("the successor inserted right after JobCompleteTx was refused as a duplicate of the job it completed")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the worker never reached the insert")
	}

	// The successor really exists and runs.
	eventually(t, "the successor to run", 15*time.Second, func() bool { return w.runs.Load() >= 3 })
	var completed int
	eventually(t, "both jobs of the agent to complete", 15*time.Second, func() bool {
		if err := pool.QueryRow(ctx,
			`SELECT count(*) FROM river_job WHERE kind = 'agent_phase' AND args->>'agent_id' = $1 AND state = 'completed'`, agent).Scan(&completed); err != nil {
			t.Fatal(err)
		}
		return completed == 2
	})
}
