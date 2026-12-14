package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/jackc/pgx/v5"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/pgstore"
)

// Children are agents a workflow instance started with agent(). The instance
// waits for them by suspending (SuspendEvent) and is woken by whichever
// transaction makes the wait true.
//
// Lock order: a parent's row is locked before any of its children's. A
// child's own commit, kill, give-up and crash-failure lock the parent first
// (commitPhaseTx, lockAgent, lockParentOf); a parent's kill and end lock
// themselves, then their children by id. The bulk kills (KillTenant,
// KillVersion) take their rows in one order of their own, because a list
// walked in id order would interleave parents and children of different
// families (bulkKill).
//
// With that order and READ COMMITTED, a child ending while its parent waits
// has two outcomes, both right: the child's transaction sees the parent
// already waiting and wakes it, or the parent's commit sees the child already
// ended and does not wait. Nothing here proves a wake-up cannot be lost by a
// writer that skips the order; the tests that hold a commit between its two
// locks (hooks.afterParentLock) and that interleave two bulk kills fail if the
// order is reversed.

func isEnded(s Status) bool {
	return s == StatusCompleted || s == StatusFailed || s == StatusKilled
}

// lockParentOf locks the row of the agent's parent, if it has one, so that the
// caller's own lock on the agent comes second. It must come before the caller
// locks the agent itself.
func lockParentOf(ctx context.Context, tx pgx.Tx, agentID string) error {
	var locked string
	err := tx.QueryRow(ctx,
		`SELECT p.id::text FROM agents c JOIN agents p ON p.id = c.parent_id WHERE c.id = $1 FOR UPDATE OF p`, agentID).Scan(&locked)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("workflow: lock parent: %w", err)
	}
	return nil
}

// countChildren is how many agents the run whose script is step seq has
// started and committed.
func (e *Engine) countChildren(ctx context.Context, parentID string, seq int64) (int, error) {
	return countChildrenOn(ctx, e.pool, parentID, seq)
}

// countChildrenOn is countChildren on the connection the caller holds.
func countChildrenOn(ctx context.Context, q pgstore.Querier, parentID string, seq int64) (int, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT count(*) FROM agents WHERE parent_id = $1 AND parent_seq = $2`, parentID, seq).Scan(&n)
	return n, err
}

// startChildren starts the agents a phase staged, in the phase's commit. A
// child whose row already exists is left alone: the commit is repeated, not
// the call.
func (e *Engine) startChildren(ctx context.Context, tx pgx.Tx, parent Agent, spawns []stagedSpawn) error {
	for _, sp := range spawns {
		_, created, err := e.startTx(ctx, tx, parent.TenantID, StartSpec{
			Definition: sp.Name, Version: sp.Version, Input: sp.Input, BudgetMicros: sp.BudgetMicros,
			// started_by is inherited so a subtree is attributable to whoever started its root.
			Origin: OriginChild, OriginRef: parent.ID, StartedBy: parent.StartedBy,
		}, &childOf{ParentID: parent.ID, Seq: sp.Seq, Index: sp.Index, ID: sp.ID, Sources: sp.Sources})
		if err != nil {
			return fmt.Errorf("workflow: start agent %s for %s: %w", sp.Name, parent.ID, err)
		}
		if !created {
			continue
		}
		seq := sp.Seq
		if err := addEvent(ctx, tx, parent.TenantID, parent.ID, &seq, "agent_started", map[string]any{
			"child_id": sp.ID, "name": sp.Name, "stage": sp.Stage, "index": sp.Index,
		}); err != nil {
			return err
		}
	}
	return nil
}

// childAnswer is what a parent receives of a child that ended well: its
// answer as text, or, when its definition declares an output schema, the JSON
// value that text parses to. An answer that does not fit the schema is an
// error here, so the script's agent() throws instead of receiving something
// the author's code was not written for (core accepted it with a warning only
// after the corrections ran out).
func childAnswer(def Definition, output *string) (json.RawMessage, error) {
	text := ""
	if output != nil {
		text = *output
	}
	v, err := ParseOutput(def, text)
	if err != nil {
		return nil, fmt.Errorf("the answer does not match the output schema: %w", err)
	}
	return json.Marshal(v)
}

// waitVerdict is what evaluateWait decided. Kill lists the children the wait
// leaves running that nobody will read any more: the losers of a race and, at
// a deadline, whatever had not ended. The caller kills them after it has
// written the wake-up (see killSiblings for why that order).
type waitVerdict struct {
	Done  bool
	Value json.RawMessage
	Kill  []string
}

// evaluateWait reads the children a wait lists and says whether the wait is
// over, with the value to hand the script if it is. The caller holds the
// parent's row lock; that, not anything here, is what makes the answer safe to
// act on.
//
// Only rows that are children of this parent count. An id that is not one (a
// script that called wf.wait by hand) is delivered as a failure instead of
// reading some other agent's output.
//
// all is over when every child has ended. race is over at the first child
// that has ended, first in the order the script listed them when several have
// (a child that ended while the parent was still running its script is no
// later than one that ends now, and "the first listed" is the only answer a
// rerun, a test and a simulation can all agree on). timedOut ends either at
// once, for the deadline job: whatever had not ended is reported killed.
func (e *Engine) evaluateWait(ctx context.Context, tx pgx.Tx, tenantID, parentID string, p waitPayload, timedOut bool) (waitVerdict, error) {
	if p.Mode != waitModeAll && p.Mode != waitModeRace && p.Mode != waitModeCancel {
		return waitVerdict{}, fmt.Errorf("workflow: agent %s waits in mode %q, which this engine does not know", parentID, p.Mode)
	}
	rows, err := tx.Query(ctx,
		`SELECT id::text, definition_id, definition_version, status, coalesce(failure, ''), output FROM agents WHERE parent_id = $1 AND id::text = ANY($2)`,
		parentID, p.Children)
	if err != nil {
		return waitVerdict{}, fmt.Errorf("workflow: read children of %s: %w", parentID, err)
	}
	type row struct {
		name, status, failure string
		version               int
		output                *string
	}
	byID := map[string]row{}
	for rows.Next() {
		var id string
		var r row
		if err := rows.Scan(&id, &r.name, &r.version, &r.status, &r.failure, &r.output); err != nil {
			rows.Close()
			return waitVerdict{}, err
		}
		byID[id] = r
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return waitVerdict{}, err
	}
	// An id that is no child of this parent counts as ended (and failed), so
	// a wait on it cannot hang.
	ended := make([]bool, len(p.Children))
	for i, id := range p.Children {
		r, ok := byID[id]
		ended[i] = !ok || isEnded(Status(r.status))
	}
	done, winner := waitDecision(p.Mode, ended, timedOut)
	if !done {
		return waitVerdict{}, nil
	}
	var kill []string
	results := make([]map[string]any, 0, len(p.Children))
	for i, id := range p.Children {
		r, ok := byID[id]
		if !ok {
			results = append(results, unknownChildResult(id))
			continue
		}
		if !ended[i] {
			// Reported as the kill the caller is about to make, so the
			// script never sees a child "running" that no longer will.
			kill = append(kill, id)
			results = append(results, unfinishedChildResult(id, r.name, p.Mode, timedOut))
			continue
		}
		end := childEnd{ID: id, Name: r.name, Status: Status(r.status), Failure: r.failure, Output: r.output}
		if end.Status == StatusCompleted {
			end.Def, end.DefErr = loadDefinition(ctx, tx, tenantID, r.name, r.version)
		}
		results = append(results, end.result())
	}
	value, err := deliveredValue(p.Mode, results, winner, timedOut)
	if err != nil {
		return waitVerdict{}, err
	}
	return waitVerdict{Done: true, Value: value, Kill: kill}, nil
}

// killSiblings kills children a wait no longer needs, in the transaction that
// ended the wait. They are locked after the parent (the caller holds it) and
// in id order; a writer that locks one of them first goes through its own
// parent, which this transaction holds, so it waits for us rather than for the
// child. It runs after the parent's row says running: killing a child tells
// the parent, and a parent that still looked waiting would be woken a second
// time, with a value that no longer matches the wait.
func (e *Engine) killSiblings(ctx context.Context, tx pgx.Tx, ids []string) error {
	// The end these kills write on the parent's feed says the engine did it
	// (a race lost, a timeout), so a diagram does not show it as a failure.
	ctx = context.WithValue(ctx, endCause{}, "cancelled")
	ids = append([]string(nil), ids...)
	sort.Strings(ids)
	for _, id := range ids {
		child, err := scanAgent(tx.QueryRow(ctx, `SELECT `+agentCols+` FROM agents WHERE id = $1 FOR UPDATE`, id))
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if err := e.killTx(ctx, tx, child, false); err != nil && !errors.Is(err, ErrState) {
			return err
		}
	}
	return nil
}

// childEnd is how one child ended, as a wait reads it. The engine fills it
// from the child's row and a simulation from the run it made, and both build
// what the script receives with result and deliveredValue: a simulated
// delivery that had its own copy of this shape could drift from the real one
// and a workflow would pass in a simulation and break in production.
type childEnd struct {
	ID, Name string
	Status   Status
	Failure  string
	Output   *string
	// Def is the child's definition, for the output schema; DefErr is why it
	// could not be read.
	Def    Definition
	DefErr error
}

// unknownChildResult is what a wait delivers for an id that is not a child of
// the instance.
func unknownChildResult(id string) map[string]any {
	return map[string]any{"id": id, "name": "", "status": string(StatusFailed), "ok": false,
		"error": "this id is not an agent that this instance started"}
}

func (c childEnd) result() map[string]any {
	res := map[string]any{"id": c.ID, "name": c.Name, "status": string(c.Status)}
	switch c.Status {
	case StatusCompleted:
		err := c.DefErr
		var v json.RawMessage
		if err == nil {
			v, err = childAnswer(c.Def, c.Output)
		}
		if err != nil {
			res["ok"], res["error"] = false, err.Error()
		} else {
			res["ok"], res["value"] = true, v
		}
	case StatusFailed:
		res["ok"], res["error"] = false, c.Failure
	default:
		res["ok"], res["error"] = false, "the agent was killed"
	}
	return res
}

// waitDecision says whether a wait is over, given which of its children have
// ended, and for a race which one won: the first listed of those that ended
// (a child that ended while the parent was still running its script is no
// later than one that ends now, and "the first listed" is the only answer a
// rerun, a test and a simulation can all agree on). The engine and the
// simulator both ask it, so a wait ends the same way in both. winner is -1
// when none has ended.
func waitDecision(mode string, ended []bool, timedOut bool) (done bool, winner int) {
	winner, pending := -1, 0
	for i, e := range ended {
		if e && winner < 0 {
			winner = i
		}
		if !e {
			pending++
		}
	}
	switch {
	case timedOut || mode == waitModeCancel:
		return true, winner
	case mode == waitModeRace:
		return winner >= 0, winner
	}
	return pending == 0, winner
}

// unfinishedChildResult is what a wait delivers for a child it ends the wait
// without: reported as the kill that follows, so the script never sees a child
// "running" that no longer will.
func unfinishedChildResult(id, name, mode string, timedOut bool) map[string]any {
	why := "the agent lost the race and was killed"
	switch {
	case timedOut:
		why = "the agent was killed when the wait timed out"
	case mode == waitModeCancel:
		why = "the agent was cancelled because the script gave up on the group it belonged to"
	}
	return map[string]any{"id": id, "name": name, "status": string(StatusKilled), "ok": false, "error": why}
}

// deliveredValue is the value a finished wait hands the script. winner is
// the index of a race's winner, and is left out for any other mode.
func deliveredValue(mode string, results []map[string]any, winner int, timedOut bool) (json.RawMessage, error) {
	out := map[string]any{"results": results, "timedOut": timedOut}
	if mode == waitModeRace {
		out["winner"] = winner
	}
	return json.Marshal(out)
}

// waitOf is the wait an agent is suspended in, if it is an event wait.
func waitOf(ag Agent) (waitPayload, bool) {
	if ag.Suspension == nil || ag.Suspension.Reason != sandbox.SuspendEvent {
		return waitPayload{}, false
	}
	var p waitPayload
	if err := json.Unmarshal(ag.Suspension.Payload, &p); err != nil {
		return waitPayload{}, false
	}
	return p, true
}

// deliveredResume is the answer that ends an event wait.
func (e *Engine) deliveredResume(call sandbox.CallRef, value json.RawMessage) pendingResume {
	// Redacted like every stored answer: the script sees the redacted value on
	// its re-run, never what the child's row holds.
	return pendingResume{Call: call, Kind: agentloop.ResumeDelivered, Value: e.redactJSON(value)}
}

// wakeParent runs in the transaction that ended a child (its commit, its kill,
// the giving up of its job). It writes the child's end on the parent's feed
// and, if the parent waits for this child and the wait is now over, delivers
// it. The caller holds the parent's lock (see the order above); this reads the
// parent's row only after that.
func (e *Engine) wakeParent(ctx context.Context, tx pgx.Tx, childID string) error {
	var parentID *string
	var status, name string
	var pseq *int64
	var pidx *int
	err := tx.QueryRow(ctx, `SELECT parent_id::text, status, definition_id, parent_seq, parent_index FROM agents WHERE id = $1`, childID).Scan(&parentID, &status, &name, &pseq, &pidx)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && parentID == nil) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("workflow: read child %s: %w", childID, err)
	}
	parent, err := loadAgent(ctx, tx, *parentID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if isEnded(parent.Status) {
		// What the parent's end did to its children is not news to it.
		return nil
	}
	fin := map[string]any{"child_id": childID, "name": name, "status": status}
	if c, ok := ctx.Value(endCause{}).(string); ok {
		fin["cause"] = c
	}
	if pseq != nil && pidx != nil {
		// Where in the parent's script the child was started, so a diagram can
		// put the child's end on the spawn node.
		fin["seq"], fin["index"] = *pseq, *pidx
	}
	if err := addEvent(ctx, tx, parent.TenantID, parent.ID, nil, "agent_finished", fin); err != nil {
		return err
	}

	// In a savepoint: a database error in here would abort the child's own
	// transaction, and the child's end must not depend on what its parent's
	// wait looks like. The parent is left as it was; the sweep and a person
	// can still see it waiting.
	sub, err := tx.Begin(ctx)
	if err != nil {
		return fmt.Errorf("workflow: savepoint: %w", err)
	}
	if err := e.deliverToParent(ctx, sub, parent, childID); err != nil {
		e.log.Error("workflow: could not deliver a child's end to its parent; the parent was left waiting",
			"parent", parent.ID, "child", childID, "error", err)
		if rerr := sub.Rollback(ctx); rerr != nil {
			return fmt.Errorf("workflow: roll back savepoint: %w", rerr)
		}
		return nil
	}
	return sub.Commit(ctx)
}

// deliverToParent ends the parent's wait if this child was the last thing it
// waited for.
func (e *Engine) deliverToParent(ctx context.Context, tx pgx.Tx, parent Agent, childID string) error {
	waiting := parent.Status == StatusWaiting && parent.WaitingReason == ReasonAgents
	// A paused parent is not woken, but the answer is kept for its resume.
	paused := parent.Status == StatusPaused
	if !waiting && !paused {
		return nil
	}
	p, ok := waitOf(parent)
	if !ok || !p.lists(childID) || len(parent.PendingResume) > 0 {
		return nil
	}
	wv, err := e.evaluateWait(ctx, tx, parent.TenantID, parent.ID, p, false)
	if err != nil || !wv.Done {
		return err
	}
	resume := e.deliveredResume(parent.Suspension.Call, wv.Value)
	if waiting {
		if err := e.wake(ctx, tx, parent, resume, "agent "+childID); err != nil {
			return err
		}
	} else if _, err := tx.Exec(ctx,
		`UPDATE agents SET pending_resume = $2::json, version = version + 1, updated_at = now() WHERE id = $1`,
		parent.ID, jsonText(resume)); err != nil {
		return fmt.Errorf("workflow: keep delivery for paused agent: %w", err)
	}
	// Also for a paused parent: the race is decided, and its losers would
	// otherwise run on until the parent resumes.
	return e.killSiblings(ctx, tx, wv.Kill)
}

// killChildren ends the parent's agents that have not ended. A parent that
// ends or is killed leaves nobody to read what they would return, and they
// would keep spending its tenant's budget. Their running phases are fenced by
// the kill's epoch bump and dropped at their commit.
func (e *Engine) killChildren(ctx context.Context, tx pgx.Tx, parentID string, hard bool) error {
	rows, err := tx.Query(ctx,
		`SELECT id::text FROM agents WHERE parent_id = $1 AND status NOT IN ('completed', 'failed', 'killed') ORDER BY id`, parentID)
	if err != nil {
		return fmt.Errorf("workflow: find children of %s: %w", parentID, err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, id := range ids {
		child, err := scanAgent(tx.QueryRow(ctx, `SELECT `+agentCols+` FROM agents WHERE id = $1 FOR UPDATE`, id))
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if err := e.killTx(ctx, tx, child, hard); err != nil && !errors.Is(err, ErrState) {
			return err
		}
	}
	return nil
}

// onEnded is what an agent's end means to the agents around it: its own
// children are stopped and its parent is told. It runs in the transaction
// that wrote the end, after the row says so.
func (e *Engine) onEnded(ctx context.Context, tx pgx.Tx, agentID string, hard bool) error {
	if err := e.killChildren(ctx, tx, agentID, hard); err != nil {
		return err
	}
	return e.wakeParent(ctx, tx, agentID)
}

// Children lists the agents a workflow instance started, oldest first. An
// instance of another tenant is ErrNotFound.
func (e *Engine) Children(ctx context.Context, tenantID, parentID string) ([]Agent, error) {
	if err := notFoundIfNotUUID(tenantID, parentID); err != nil {
		return nil, err
	}
	if _, err := e.Get(ctx, tenantID, parentID); err != nil {
		return nil, err
	}
	rows, err := e.pool.Query(ctx,
		`SELECT `+agentCols+` FROM agents WHERE tenant_id = $1 AND parent_id = $2 ORDER BY created_at, id LIMIT $3`,
		tenantID, parentID, maxPage)
	if err != nil {
		return nil, fmt.Errorf("workflow: list children: %w", err)
	}
	defer rows.Close()
	out := []Agent{}
	for rows.Next() {
		a, err := scanAgent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// agentVersionOpen is nil when the version may be started and otherwise says
// in the words a script reads why it may not.
func (e *Engine) agentVersionOpen(ctx context.Context, tenantID, name string, version int) error {
	return agentVersionOpenOn(ctx, e.pool, tenantID, name, version)
}

// agentVersionOpenOn is agentVersionOpen on the connection the caller holds.
func agentVersionOpenOn(ctx context.Context, q pgstore.Querier, tenantID, name string, version int) error {
	var retired bool
	err := q.QueryRow(ctx,
		`SELECT retired_at IS NOT NULL FROM definitions WHERE tenant_id = $1 AND id = $2 AND version = $3`,
		tenantID, name, version).Scan(&retired)
	if err != nil {
		return fmt.Errorf("agent: cannot read %s@%d: %w", name, version, err)
	}
	if retired {
		return fmt.Errorf("agent: %s@%d was killed and starts no more agents; publish a new version of the agent and of this workflow", name, version)
	}
	return nil
}

// bulkKill kills the agents in ids, which one transaction has listed from a
// tenant or a version. Its locks are taken in one order that every bulk kill
// shares, because lockAgent alone is not enough: it pulls an agent's parent
// forward, so two lists that each walk their own id order take parents and
// children in interleaved orders and wait for each other (a kill of a version
// that lists children, a kill of a tenant that lists parents).
//
// The order is: first every agent that is a root or the parent of a target,
// by id, then the targets that are children and the children of the targets,
// by id. Children are expanded only after their parents are held, so none can
// be added behind our back, and a cascade finds every row it needs already
// locked.
func (e *Engine) bulkKill(ctx context.Context, tx pgx.Tx, ids []string, hard bool) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	rows, err := tx.Query(ctx, `SELECT id::text, coalesce(parent_id::text, '') FROM agents WHERE id::text = ANY($1)`, ids)
	if err != nil {
		return 0, fmt.Errorf("workflow: find parents: %w", err)
	}
	level0 := map[string]bool{}
	for rows.Next() {
		var id, parent string
		if err := rows.Scan(&id, &parent); err != nil {
			rows.Close()
			return 0, err
		}
		if parent == "" {
			level0[id] = true
		} else {
			level0[parent] = true
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	first := make([]string, 0, len(level0))
	for id := range level0 {
		first = append(first, id)
	}
	sort.Strings(first)
	lock := func(id string) error {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM agents WHERE id = $1 FOR UPDATE`, id); err != nil {
			return fmt.Errorf("workflow: lock %s: %w", id, err)
		}
		if e.hooks.afterBulkLock != nil {
			e.hooks.afterBulkLock(id)
		}
		return nil
	}
	for _, id := range first {
		if err := lock(id); err != nil {
			return 0, err
		}
	}
	crows, err := tx.Query(ctx,
		`SELECT id::text FROM agents
		 WHERE (id::text = ANY($1) AND parent_id IS NOT NULL)
		    OR (parent_id::text = ANY($1) AND status NOT IN ('completed', 'failed', 'killed'))
		 ORDER BY id`, ids)
	if err != nil {
		return 0, fmt.Errorf("workflow: find children: %w", err)
	}
	second, err := pgx.CollectRows(crows, pgx.RowTo[string])
	if err != nil {
		return 0, err
	}
	for _, id := range second {
		if err := lock(id); err != nil {
			return 0, err
		}
	}
	sorted := append([]string(nil), ids...)
	sort.Strings(sorted)
	n := 0
	for _, id := range sorted {
		ag, err := scanAgent(tx.QueryRow(ctx, `SELECT `+agentCols+` FROM agents WHERE id = $1 FOR UPDATE`, id))
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return 0, err
		}
		if err := e.killTx(ctx, tx, ag, hard); err != nil {
			// Another writer finished it between the list and the lock.
			if errors.Is(err, ErrState) {
				continue
			}
			return 0, err
		}
		n++
	}
	return n, nil
}

// endCause carries, through the kill paths, why a child was ended when it was
// not a person: the parent's feed then says "cancelled" next to "killed".
type endCause struct{}
