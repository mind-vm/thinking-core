package workflow

import (
	"context"
	"errors"
	"math/rand/v2"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
)

// leaseOutcome is what acquiring a tenant slot came to.
type leaseOutcome int

const (
	// leaseHeld: the job holds a slot (or the agent has no tenant to limit).
	leaseHeld leaseOutcome = iota + 1
	// leaseFull: the tenant is running as many phases as it may.
	leaseFull
)

// snoozeFor is how long a job that found its tenant full waits. The jitter
// keeps the jobs that were turned away together from coming back together.
func snoozeFor() time.Duration {
	return time.Second + time.Duration(rand.Int64N(int64(4*time.Second)))
}

// acquire takes one of the tenant's concurrent-phase slots for this job. The
// tenant row is locked for the count, so two jobs cannot both see room for
// the last slot. The lease expires after JobTimeout: a worker that died
// holding one frees it by the clock instead of by a cleanup nobody runs.
//
// An agent that does not exist takes no slot; the phase finds that out itself.
func (e *Engine) acquire(ctx context.Context, agentID string, jobID int64) (leaseOutcome, error) {
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // a committed tx makes this a no-op

	var tenant string
	var max int
	err = tx.QueryRow(ctx,
		`SELECT t.id::text, t.max_concurrent FROM tenants t JOIN agents a ON a.tenant_id = t.id
		 WHERE a.id = $1 FOR UPDATE OF t`, agentID).Scan(&tenant, &max)
	if errors.Is(err, pgx.ErrNoRows) {
		return leaseHeld, nil
	}
	if err != nil {
		return 0, err
	}
	now := e.now()
	if _, err := tx.Exec(ctx, `DELETE FROM tenant_leases WHERE tenant_id = $1 AND expires_at <= $2`, tenant, now); err != nil {
		return 0, err
	}
	// The agent's own lease is not counted against it: a job River handed
	// out twice is one agent working, and it must not turn itself away.
	var others int
	if err := tx.QueryRow(ctx,
		`SELECT count(*) FROM tenant_leases WHERE tenant_id = $1 AND agent_id <> $2`, tenant, agentID).Scan(&others); err != nil {
		return 0, err
	}
	if others >= max {
		return leaseFull, nil
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO tenant_leases (tenant_id, agent_id, job_id, expires_at) VALUES ($1, $2, $3, $4)
		 ON CONFLICT (tenant_id, agent_id) DO UPDATE SET job_id = $3, expires_at = $4`,
		tenant, agentID, jobID, now.Add(e.opts.JobTimeout)); err != nil {
		return 0, err
	}
	return leaseHeld, tx.Commit(ctx)
}

// release gives the slot back. It runs on a context of its own: the job's may
// be the very thing that ended (a kill, a shutdown), and a lease left behind
// would cost the tenant a slot until it expires.
func (e *Engine) release(agentID string, jobID int64) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := e.pool.Exec(ctx, `DELETE FROM tenant_leases WHERE agent_id = $1 AND job_id = $2`, agentID, jobID); err != nil {
		e.log.Warn("workflow: lease not released, it expires on its own", "agent", agentID, "error", err)
		return
	}
	if err := e.wakeNext(ctx, agentID); err != nil {
		e.log.Warn("workflow: a waiting job was not woken, it comes back on its own", "agent", agentID, "error", err)
	}
}

// wakeNext brings back one job that was turned away because the tenant of
// agentID was full. Without it a slot that is free after 30 ms stays empty for
// seconds, and a tenant with much to do gets less done the more workers there
// are to turn its jobs away.
//
// A job that snoozes for less than River's five seconds stays 'available' with
// a time in the future, as no other job does: one that sleeps or waits for its
// deadline is 'scheduled'. A job that failed has errors and keeps its backoff.
// Whatever this misses comes back when its snooze is over.
func (e *Engine) wakeNext(ctx context.Context, agentID string) error {
	// River tells its clients about new jobs, not about old ones that may run
	// now, so the notification is sent here in the form River sends it.
	_, err := e.pool.Exec(ctx,
		`WITH next AS (
			SELECT j.id FROM river_job j JOIN agents a ON a.id = (j.args->>'agent_id')::uuid
			WHERE j.state = 'available' AND j.queue = $2 AND j.kind = 'agent_phase' AND j.scheduled_at > now() AND coalesce(cardinality(j.errors), 0) = 0
			  AND a.tenant_id = (SELECT tenant_id FROM agents WHERE id = $1)
			ORDER BY j.scheduled_at LIMIT 1 FOR UPDATE OF j SKIP LOCKED
		 ), woken AS (
			UPDATE river_job SET scheduled_at = now() WHERE id = (SELECT id FROM next) RETURNING 1
		 )
		 SELECT pg_notify(current_schema() || '.river_insert', json_build_object('queue', $2::text)::text) FROM woken`,
		agentID, QueueAgents)
	return err
}

// snooze is the value a job returns when its tenant is full.
func (e *Engine) snooze() error {
	d := snoozeFor()
	if e.hooks.snooze != nil {
		d = e.hooks.snooze()
	}
	return river.JobSnooze(d)
}
