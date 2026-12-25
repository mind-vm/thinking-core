package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	// MigrationMigrated is the outcome of an instance whose script was rewritten.
	MigrationMigrated = "migrated"
	// MigrationFailed is an instance whose apply went wrong (a database error,
	// a lock that was not free in time). Nothing of it was written, and the
	// others of the same request went on.
	MigrationFailed = "failed"
)

// migrationApplyTimeout bounds one instance's apply, the proof included. The
// apply holds the instance's row lock for as long as the new code takes to
// reach its wait, and every writer of the instance queues behind it; a bound
// is what turns a stuck proof into a failed result and not a stalled engine.
const migrationApplyTimeout = 2 * time.Minute

// migrationLockTimeout is how long the apply waits for the row lock (and the
// target version's), as lock_timeout for its transaction. An instance whose
// lock is held for long is busy; waiting in line behind it while holding a
// pool connection is how a fleet stalls.
const migrationLockTimeout = "10s"

// MigrateInstances moves waiting instances from one version of a workflow to
// another, for the ones whose dry run proves it safe, and says what became of
// each. With DryRun it is PlanMigration.
//
// This is the one place the engine rewrites a stored step (ADR-0031). An
// instance runs the script its log holds, so the version number alone is not
// the instance's code; the script step and the user step that keeps a copy
// are rewritten to the new version's, which is safe only because of what
// applyMigration checks under the instance's row lock.
//
// One instance is one transaction, so a failure of one is its result and the
// others still go: a fleet is not held hostage by its slowest member.
func (e *Engine) MigrateInstances(ctx context.Context, tenant string, spec MigrationSpec) ([]MigrationResult, error) {
	if !spec.By.Admin {
		// Rewriting what a run will execute is the tenant's own decision,
		// not a role a delegated principal can be given by accident.
		return nil, fmt.Errorf("%w: migrating instances needs the tenant token", ErrForbidden)
	}
	plans, to, err := e.planFor(ctx, tenant, spec)
	if err != nil || spec.DryRun {
		return plans, err
	}
	out := make([]MigrationResult, 0, len(plans))
	for _, p := range plans {
		if p.Outcome != MigrationMigratable {
			out = append(out, p)
			continue
		}
		if err := ctx.Err(); err != nil {
			return out, err
		}
		res, err := e.applyBounded(ctx, tenant, p, spec, to)
		if err != nil {
			// One instance's error is its own result: the ones before it are
			// already committed and must be reported, and the ones after it
			// are independent.
			e.log.Error("workflow: migrate instance", "instance", p.InstanceID, "error", err)
			res = MigrationResult{InstanceID: p.InstanceID, Outcome: MigrationFailed,
				Reason: "nothing of it was changed: " + clip(e.opts.Redactor.Apply(err.Error()), 300)}
		}
		out = append(out, res)
	}
	return out, nil
}

func (e *Engine) applyBounded(ctx context.Context, tenant string, plan MigrationResult, spec MigrationSpec, to Definition) (MigrationResult, error) {
	ctx, cancel := context.WithTimeout(ctx, migrationApplyTimeout)
	defer cancel()
	return e.applyMigration(ctx, tenant, plan, spec, to)
}

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}

// applyMigration rewrites one instance, or says why it did not.
//
// The plan is a hint, never a licence. Under the row lock (every writer of the
// instance takes it first, so nothing moves while this holds it):
//   - the row must still be at the version the plan read, or the instance
//     went on after the proof (it took a signal, was paused, ...);
//   - the proof runs again, on the locked state. The row version moves with
//     status changes, not with what a world outside the row can change (a
//     killed agent version a call spawns, a cached record removed), and a
//     proof from before the lock would be about a past instance.
//
// The row's version then moves too, so a phase that began before this
// transaction (and would commit against the old script) is fenced out.
func (e *Engine) applyMigration(ctx context.Context, tenant string, plan MigrationResult, spec MigrationSpec, to Definition) (MigrationResult, error) {
	if h := e.hooks.beforeMigrate; h != nil {
		h(ctx, plan.InstanceID)
	}
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		return MigrationResult{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // a committed tx makes this a no-op

	if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '`+migrationLockTimeout+`'`); err != nil {
		return MigrationResult{}, err
	}
	ag, err := lockAgent(ctx, tx, tenant, plan.InstanceID)
	if errors.Is(err, ErrNotFound) {
		return skipped(plan.InstanceID, "no such instance"), nil
	}
	if err != nil {
		return MigrationResult{}, err
	}
	if ag.Version != plan.Version {
		return skipped(ag.ID, "it moved on since the dry run (its row went from version "+
			fmt.Sprint(plan.Version)+" to "+fmt.Sprint(ag.Version)+"); the proof was about an instance that is no more, so ask again"), nil
	}
	// The target's row is read again, locked FOR SHARE after the agent's (the
	// order a commit and a start take them): `to` was read once, before the
	// plan, and a KillVersion since then must not be undone by moving an
	// instance onto the version it retired. KillVersion's retiring waits for
	// this share, so it cannot slip in between this read and the commit.
	var retiredAt *time.Time
	if err := tx.QueryRow(ctx,
		`SELECT retired_at FROM definitions WHERE tenant_id = $1 AND id = $2 AND version = $3 FOR SHARE`,
		tenant, to.ID, to.Version).Scan(&retiredAt); err != nil {
		return MigrationResult{}, fmt.Errorf("workflow: read version %d of %s: %w", to.Version, to.ID, err)
	}
	to.RetiredAt = retiredAt
	if res := judgeable(ag, spec, to); res != nil {
		return *res, nil
	}
	proof, err := e.planMigration(ctx, tx, ag, to)
	if err != nil {
		return MigrationResult{}, err
	}
	if proof.Outcome != MigrationMigratable {
		// Not migrated, and the reason is the new proof's: what the plan said
		// is no longer true.
		if proof.Outcome == MigrationDivergent {
			proof.Reason = "it no longer holds when checked under the lock: " + proof.Reason
		}
		return proof, nil
	}

	if err := e.rewriteScript(ctx, tx, ag, to); err != nil {
		return MigrationResult{}, err
	}
	if _, err := tx.Exec(ctx,
		// run_version stays: version() answers what the run began with, and the
		// script that is run again after this must see the same number as
		// before. Only a new run takes the new version's.
		`UPDATE agents SET definition_version = $2, version = version + 1, updated_at = now() WHERE id = $1`,
		ag.ID, to.Version); err != nil {
		return MigrationResult{}, fmt.Errorf("workflow: move instance to version %d: %w", to.Version, err)
	}
	var fromHash string
	if err := tx.QueryRow(ctx,
		`SELECT code_hash FROM definitions WHERE tenant_id = $1 AND id = $2 AND version = $3`,
		tenant, ag.DefinitionID, ag.DefinitionVersion).Scan(&fromHash); err != nil {
		return MigrationResult{}, fmt.Errorf("workflow: read code hash of version %d: %w", ag.DefinitionVersion, err)
	}
	by := spec.By.Name
	if err := addEvent(ctx, tx, tenant, ag.ID, nil, "migrated", map[string]any{
		"run_id": ag.RunID, "from": ag.DefinitionVersion, "to": to.Version,
		"from_code_hash": fromHash, "code_hash": to.CodeHash, "by": by,
	}); err != nil {
		return MigrationResult{}, err
	}
	if err := e.replaceAccounts(ctx, tx, ag, proof.replay); err != nil {
		return MigrationResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return MigrationResult{}, err
	}
	proof.Outcome = MigrationMigrated
	proof.Reason = fmt.Sprintf("moved from version %d to %d; the script it waits in is now version %d's", ag.DefinitionVersion, to.Version, to.Version)
	proof.Version = ag.Version + 1
	return proof, nil
}

// rewriteScript replaces the script in the two places the run keeps it: the
// execute_js step the suspended script is named by, and the user step that
// holds a copy so a run whose script step was never stored can be completed
// from the log. Both are written by dryRunSteps from the same text the proof
// ran, and only the steps it changed are updated.
func (e *Engine) rewriteScript(ctx context.Context, tx pgx.Tx, ag Agent, to Definition) error {
	run, err := e.store.On(tx).RunSteps(ctx, ag.ID, ag.RunID)
	if err != nil {
		return err
	}
	lang, err := languageOf(&e.opts, to)
	if err != nil {
		return invalidf("definition %s: %v", to.ID, err)
	}
	steps, why := dryRunSteps(run, ag.Suspension, e.storedScript(lang, to))
	if why != "" {
		// The proof just read this very log, so this is a race with something
		// that does not take the row lock.
		return fmt.Errorf("workflow: migrate %s: %s", ag.ID, why)
	}
	changed := 0
	for i, s := range steps {
		if run[i].Seq != s.Seq {
			return fmt.Errorf("workflow: migrate %s: the log is not the one that was proven", ag.ID)
		}
		if s.Content == run[i].Content && bytes.Equal(s.ToolArgs, run[i].ToolArgs) {
			continue
		}
		tag, err := tx.Exec(ctx,
			`UPDATE steps SET content = $3, tool_args = $4::json WHERE session_id = $1 AND seq = $2`,
			ag.ID, s.Seq, strings.ReplaceAll(s.Content, "\x00", "�"), string(s.ToolArgs))
		if err != nil {
			return fmt.Errorf("workflow: rewrite step %d of %s: %w", s.Seq, ag.ID, err)
		}
		if tag.RowsAffected() != 1 {
			return fmt.Errorf("workflow: rewrite step %d of %s: %d rows", s.Seq, ag.ID, tag.RowsAffected())
		}
		changed++
	}
	if changed > 2 {
		// The user step and the script step are the most there is: anything
		// more means the log is not what dryRunSteps understood. Fewer is
		// right for a version whose code is the same text (only its packs,
		// limits or triggers changed): there is nothing to rewrite, and the
		// instance still has to move.
		return fmt.Errorf("workflow: migrate %s: rewrote %d steps, want at most the script step and the user step", ag.ID, changed)
	}
	return nil
}

// replaceAccounts writes the instance's diagram state again in the new code's
// positions.
//
// What the feed says about the run is placed on a diagram by call site, and the
// sites are positions in the code the instance ran then. The migration proved
// each call before the wait is the same call; where it stands in the new code
// can still have moved (a line was added above it). The fold takes the latest
// account of a call, so each call's last event is written again after the
// `migrated` event with the sites the proof saw in the new code, and the
// diagram of the new version is placed by them at once, not at the next
// commit (the replay does not report a call twice: call_accounts holds it).
//
// when() outcomes are different: branch_accounts is keyed by position, so the
// run's rows are replaced by the proof's evaluation, and the events written
// again; the fold ignores the branch events from before the migration.
func (e *Engine) replaceAccounts(ctx context.Context, tx pgx.Tx, ag Agent, rp *migrationReplay) error {
	if rp == nil {
		return fmt.Errorf("workflow: migrate %s: the proof left no replay", ag.ID)
	}
	rows, err := tx.Query(ctx,
		`SELECT payload::text FROM events WHERE agent_id = $1 AND type = 'call' AND (payload->>'seq')::bigint = $2
		   AND (run_id = $3 OR payload->>'run_id' = $3) ORDER BY id`, ag.ID, ag.Suspension.Call.Seq, ag.RunID)
	if err != nil {
		return fmt.Errorf("workflow: read call events of %s: %w", ag.ID, err)
	}
	last := map[int]map[string]any{}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			rows.Close()
			return err
		}
		p := map[string]any{}
		if json.Unmarshal([]byte(raw), &p) != nil {
			continue
		}
		idx := int(asInt64(p["index"]))
		// The fold's own rule: a final account is not replaced by a suspended one.
		if old, ok := last[idx]; ok && asString(old["verdict"]) != "suspended" && asString(p["verdict"]) == "suspended" {
			continue
		}
		last[idx] = p
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for idx := 0; idx <= ag.Suspension.Call.Index; idx++ {
		p, ok := last[idx]
		sites := rp.calls[idx]
		if !ok || len(sites) == 0 {
			continue
		}
		p["line"], p["col"], p["sites"] = sites[0][0], sites[0][1], sites
		if err := addEvent(ctx, tx, ag.TenantID, ag.ID, nil, "call", p); err != nil {
			return err
		}
	}

	if _, err := tx.Exec(ctx, `DELETE FROM branch_accounts WHERE agent_id = $1 AND run_id = $2`, ag.ID, ag.RunID); err != nil {
		return fmt.Errorf("workflow: reset branches of %s: %w", ag.ID, err)
	}
	for _, b := range rp.branches {
		tag, err := tx.Exec(ctx,
			`INSERT INTO branch_accounts (agent_id, run_id, line, col, value, label) VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT DO NOTHING`,
			ag.ID, ag.RunID, b.Line, b.Col, b.Value, b.Label)
		if err != nil {
			return fmt.Errorf("workflow: record branches: %w", err)
		}
		if tag.RowsAffected() == 0 {
			continue
		}
		if err := addEvent(ctx, tx, ag.TenantID, ag.ID, nil, "branch", map[string]any{
			"run_id": ag.RunID, "line": b.Line, "col": b.Col, "label": b.Label, "value": b.Value,
		}); err != nil {
			return err
		}
	}
	return nil
}
