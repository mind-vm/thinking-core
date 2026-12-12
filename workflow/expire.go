package workflow

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/mind-vm/thinking-core/agentloop"
)

// ApprovalExpireArgs is the timer of one approval: the job runs at its
// expires_at and denies it if nobody has decided. It is a job and not a
// goroutine so that it survives a restart.
type ApprovalExpireArgs struct {
	ApprovalID string `json:"approval_id"`
}

func (ApprovalExpireArgs) Kind() string { return "approval_expire" }

func (ApprovalExpireArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: QueueAgents, MaxAttempts: maxAttempts}
}

// expiredReason is what the script's catch block reads.
const expiredReason = "approval expired"

// ApprovalExpireWorker ends the wait of an approval nobody answered. It takes
// the same road as a person's denial, so an expiry cannot leave the agent in
// a state a denial could not.
type ApprovalExpireWorker struct {
	river.WorkerDefaults[ApprovalExpireArgs]
	e *Engine
}

func (w *ApprovalExpireWorker) Work(ctx context.Context, job *river.Job[ApprovalExpireArgs]) error {
	var tenantID string
	err := w.e.pool.QueryRow(ctx, `SELECT tenant_id::text FROM approvals WHERE id = $1`, job.Args.ApprovalID).Scan(&tenantID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	err = w.e.settleApproval(ctx, tenantID, job.Args.ApprovalID, "expired", agentloop.ResumeDenied, expiredReason, Actor{Name: "system", Admin: true})
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errParked):
		// A paused agent is not woken by anything, and the approval stays
		// open for whoever resumes it; look again later without costing an
		// attempt.
		return river.JobSnooze(time.Minute)
	case errors.Is(err, ErrState):
		return w.stateRefused(ctx, job.Args.ApprovalID)
	}
	return err
}

// stateRefused decides what a refused expiry means. The timer is done only
// when nothing is left to expire: the approval is settled, or the agent can
// no longer be woken. While the approval is open and the agent still points
// at it, the refusal is a moment between states (a resume that has not yet
// put the agent back in its wait) and the timer must survive it: nothing
// else would ever recreate it, and the agent would wait forever.
func (w *ApprovalExpireWorker) stateRefused(ctx context.Context, approvalID string) error {
	var (
		status, agentID string
		seq             int64
		idx             int
	)
	if err := w.e.pool.QueryRow(ctx, `SELECT status, agent_id::text, script_seq, call_index FROM approvals WHERE id = $1`,
		approvalID).Scan(&status, &agentID, &seq, &idx); err != nil {
		return err
	}
	if status != "pending" {
		return nil
	}
	ag, err := loadAgent(ctx, w.e.pool, agentID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	switch ag.Status {
	case StatusKilled, StatusFailed, StatusCompleted:
		return nil
	}
	if ag.Suspension == nil || ag.Suspension.Call.Seq != seq || ag.Suspension.Call.Index != idx {
		// The agent has moved past this call; nothing waits for the answer.
		return nil
	}
	return river.JobSnooze(time.Minute)
}

// SweepArgs is the periodic safety net: it finds agents that should have a
// job and do not.
type SweepArgs struct{}

func (SweepArgs) Kind() string { return "agent_sweep" }

func (SweepArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: QueueAgents, MaxAttempts: 3}
}

// sweepInterval is how often the safety net runs. A minute is long enough
// to cost nothing and short enough that a stranded agent is a short delay.
const sweepInterval = time.Minute

// sweepSleepGrace is how long past its wake-up time a sleeping agent must be
// before the sweep steps in: its own job is scheduled for that moment, and
// is a few seconds late on a busy queue without being lost.
const sweepSleepGrace = time.Minute

type sweepWorker struct {
	river.WorkerDefaults[SweepArgs]
	e *Engine
}

func (w *sweepWorker) Work(ctx context.Context, _ *river.Job[SweepArgs]) error {
	n, err := w.e.sweep(ctx)
	if n > 0 {
		w.e.log.Warn("workflow: sweep queued agents that had no job", "agents", n)
	}
	if err != nil {
		return err
	}
	m, err := w.e.sweepOutbox(ctx)
	if m > 0 {
		w.e.log.Warn("workflow: sweep re-queued effects that had no job", "effects", m)
	}
	return err
}

// liveJob is the states in which a job for an agent still counts as one:
// the ones PhaseArgs is unique over.
const liveJob = `j.state IN ('available', 'pending', 'running', 'retryable', 'scheduled')`

// sweep queues a phase job for every agent that needs one and has none: a
// running agent (a commit and its enqueue are one transaction, but a job can
// be discarded by River, or deleted by an operator) and a sleeping agent
// well past its wake-up time. It reports how many it queued. The job's own
// uniqueness makes a race with a live job harmless.
//
// It needs no crash limit of its own: re-queueing an agent that killed its
// worker is what the sweep is for, and the phase counts the death
// (agents.unfinished_phases) and fails the agent past Options.MaxCrashes, so
// the loop ends there and not here.
func (e *Engine) sweep(ctx context.Context) (int, error) {
	n := 0
	err := e.withTx(ctx, func(tx pgx.Tx) error {
		n = 0
		rows, err := tx.Query(ctx,
			`SELECT a.id::text FROM agents a
			 WHERE (a.status = 'running' OR (a.status = 'sleeping' AND a.wake_at < $1))
			   AND NOT EXISTS (SELECT 1 FROM river_job j WHERE j.kind = 'agent_phase' AND j.args->>'agent_id' = a.id::text AND `+liveJob+`)
			 ORDER BY a.id LIMIT 500`, e.now().Add(-sweepSleepGrace))
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		for _, id := range ids {
			res, err := e.river.InsertTx(ctx, tx, PhaseArgs{AgentID: id}, nil)
			if err != nil {
				return err
			}
			if !res.UniqueSkippedAsDuplicate {
				n++
			}
		}
		return nil
	})
	return n, err
}
