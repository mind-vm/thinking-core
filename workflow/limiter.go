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
		e.lookAgain(tenant, agentID)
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
	if _, _, err := e.wakeNext(ctx, agentID); err != nil {
		e.log.Warn("workflow: a waiting job was not woken, it comes back on its own", "agent", agentID, "error", err)
	}
}

// wakeNext brings back jobs that were turned away because the tenant of
// agentID was full, as many as there are free slots. Without it a slot that is
// free after 30 ms stays empty for seconds, and a tenant with much to do gets
// less done the more workers there are to turn its jobs away.
//
// A job that snoozes for less than River's five seconds stays 'available' with
// a time in the future, as no other job does: one that sleeps or waits for its
// deadline is 'scheduled'. A job that failed has errors and keeps its backoff.
// Whatever this misses comes back when its snooze is over.
func (e *Engine) wakeNext(ctx context.Context, agentID string) (free, woken int, err error) {
	// River tells its clients about new jobs, not about old ones that may run
	// now, so the notification is sent here in the form River sends it.
	err = e.pool.QueryRow(ctx,
		`WITH tenant AS (
			SELECT t.id, greatest(t.max_concurrent - (SELECT count(*) FROM tenant_leases l WHERE l.tenant_id = t.id AND l.expires_at > $3), 0) AS free
			FROM tenants t JOIN agents a ON a.tenant_id = t.id WHERE a.id = $1
		 ), next AS (
			SELECT j.id FROM river_job j JOIN agents a ON a.id = (j.args->>'agent_id')::uuid
			WHERE j.state = 'available' AND j.queue = $2 AND j.kind = 'agent_phase' AND j.scheduled_at > now() AND coalesce(cardinality(j.errors), 0) = 0
			  AND a.tenant_id = (SELECT id FROM tenant)
			ORDER BY j.scheduled_at LIMIT (SELECT free FROM tenant) FOR UPDATE OF j SKIP LOCKED
		 ), woken AS (
			UPDATE river_job SET scheduled_at = now() WHERE id IN (SELECT id FROM next) RETURNING 1
		 ), told AS (
			SELECT pg_notify(current_schema() || '.river_insert', json_build_object('queue', $2::text)::text) FROM woken LIMIT 1
		 )
		 SELECT coalesce((SELECT free FROM tenant), 0), (SELECT count(*) FROM woken) + 0 * (SELECT count(*) FROM told)`,
		agentID, QueueAgents, e.now()).Scan(&free, &woken)
	return free, woken, err
}

// River writes a snooze down with others, up to a quarter of a second later. A
// slot that becomes free in between finds nobody to wake, and if it was the
// last one in use, nobody else would look. So whoever turns a job away looks
// again, until there is no free slot or a job was woken.
const (
	lookAgainAfter = 300 * time.Millisecond
	lookAgainTimes = 5
)

// lookAgain does that for a tenant that turned a job of agentID away. There is
// one loop for a tenant; a job turned away meanwhile starts it over, because
// the look under way may come too early for its snooze.
func (e *Engine) lookAgain(tenantID, agentID string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	ctx := e.working
	if ctx == nil {
		return
	}
	if _, running := e.looking[tenantID]; running {
		e.looking[tenantID] = true
		return
	}
	e.looking[tenantID] = false
	e.looks.Go(func() {
		for n := 0; ; n++ {
			select {
			case <-ctx.Done():
				return // the map ends with ctx
			case <-time.After(lookAgainAfter):
			}
			// Not under ctx: a query that is cancelled costs its connection, and
			// closing the pool would wait seconds for it. stop waits for this one.
			qctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			free, woken, err := e.wakeNext(qctx, agentID)
			cancel()
			done := err != nil || free == 0 || woken > 0 || n >= lookAgainTimes
			e.mu.Lock()
			switch {
			case ctx.Err() != nil:
				e.mu.Unlock()
				return
			case done && !e.looking[tenantID]:
				delete(e.looking, tenantID)
				e.mu.Unlock()
				return
			case e.looking[tenantID]:
				e.looking[tenantID], n = false, 0
			}
			e.mu.Unlock()
		}
	})
}

// snooze is the value a job returns when its tenant is full.
func (e *Engine) snooze() error {
	d := snoozeFor()
	if e.hooks.snooze != nil {
		d = e.hooks.snooze()
	}
	return river.JobSnooze(d)
}
