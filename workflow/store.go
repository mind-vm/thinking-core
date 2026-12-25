package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/pgstore"
)

// The kind falls back to an agent's when the definition is gone: an agent
// whose definition cannot be read must still be readable, or it could not be
// failed with the reason.
const agentCols = `id::text, tenant_id::text, definition_id, definition_version, status, epoch, version, run_id,
	coalesce(waiting_reason, ''), wake_at, suspension::text, pending_resume::text, coalesce(failure, ''),
	budget_micros, budget_used_micros, created_at, updated_at,
	coalesce((SELECT d.kind FROM definitions d WHERE d.tenant_id = agents.tenant_id AND d.id = agents.definition_id AND d.version = agents.definition_version), 'agent'),
	coalesce(stage, ''), output, watched, coalesce(parent_id::text, ''), parent_sources, coalesce(correlation_key, ''), run_version,
	coalesce(origin, ''), coalesce(origin_ref, ''), coalesce(started_by, ''), erased_at`

func scanAgent(row pgx.Row) (Agent, error) {
	var (
		a          Agent
		status     string
		susp, resm *string
	)
	err := row.Scan(&a.ID, &a.TenantID, &a.DefinitionID, &a.DefinitionVersion, &status, &a.Epoch, &a.Version, &a.RunID,
		&a.WaitingReason, &a.WakeAt, &susp, &resm, &a.Failure, &a.BudgetMicros, &a.BudgetUsedMicros, &a.CreatedAt, &a.UpdatedAt, &a.Kind, &a.Stage, &a.Output, &a.Watched, &a.ParentID, &a.ParentSources, &a.CorrelationKey, &a.RunVersion, &a.Origin, &a.OriginRef, &a.StartedBy, &a.ErasedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Agent{}, ErrNotFound
	}
	if err != nil {
		return Agent{}, fmt.Errorf("workflow: read agent: %w", err)
	}
	a.Status = Status(status)
	if susp != nil {
		a.Suspension = &sandbox.Suspension{}
		if err := json.Unmarshal([]byte(*susp), a.Suspension); err != nil {
			return Agent{}, fmt.Errorf("workflow: agent %s has an unreadable suspension: %w", a.ID, err)
		}
	}
	if resm != nil {
		a.PendingResume = json.RawMessage(*resm)
	}
	return a, nil
}

func loadAgent(ctx context.Context, q pgstore.Querier, id string) (Agent, error) {
	return scanAgent(q.QueryRow(ctx, `SELECT `+agentCols+` FROM agents WHERE id = $1`, id))
}

// loadDefinition reads one version of a definition, the latest for version 0.
func loadDefinition(ctx context.Context, q pgstore.Querier, tenantID, id string, version int) (Definition, error) {
	var (
		d                       Definition
		limits, pricng, pinning string
		schema                  *string
		triggers                string
	)
	err := q.QueryRow(ctx,
		`SELECT id, version, kind, description, code, code_hash, agents::text, model, system_prompt, packs, allow_irreversible,
		        limits::text, pricing::text, created_at,
		        watch_count, watch_completed, watch_ended_at, retired_at, output_schema::text, signals, triggers::text, language
		 FROM definitions WHERE tenant_id = $1 AND id = $2 AND ($3 = 0 OR version = $3)
		 ORDER BY version DESC LIMIT 1`, tenantID, id, version).
		Scan(&d.ID, &d.Version, &d.Kind, &d.Description, &d.Code, &d.CodeHash, &pinning, &d.Model, &d.SystemPrompt, &d.Packs,
			&d.AllowIrreversible, &limits, &pricng, &d.CreatedAt,
			&d.WatchCount, &d.WatchCompleted, &d.WatchEndedAt, &d.RetiredAt, &schema, &d.Signals, &triggers, &d.Language)
	if errors.Is(err, pgx.ErrNoRows) {
		return Definition{}, fmt.Errorf("%w: definition %q", ErrNotFound, id)
	}
	if err != nil {
		return Definition{}, fmt.Errorf("workflow: read definition: %w", err)
	}
	if err := json.Unmarshal([]byte(limits), &d.Limits); err != nil {
		return Definition{}, fmt.Errorf("workflow: definition %s has unreadable limits: %w", id, err)
	}
	if err := json.Unmarshal([]byte(pinning), &d.Agents); err != nil {
		return Definition{}, fmt.Errorf("workflow: definition %s has unreadable agents: %w", id, err)
	}
	if err := json.Unmarshal([]byte(triggers), &d.Triggers); err != nil {
		return Definition{}, fmt.Errorf("workflow: definition %s has unreadable triggers: %w", id, err)
	}
	if inJavaScript(d) {
		d.Language = ""
	}
	d.Pricing = json.RawMessage(pricng)
	if d.Signals == nil {
		d.Signals = []string{}
	}
	if schema != nil {
		d.OutputSchema = json.RawMessage(*schema)
	}
	return d, nil
}

// addEvent appends to the feed readers follow and wakes them. NOTIFY inside
// the transaction is delivered only if it commits, so a reader is never woken
// for something that did not happen.
func addEvent(ctx context.Context, q pgstore.Querier, tenantID, agentID string, seq *int64, typ string, payload any) error {
	b, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("workflow: event payload: %w", err)
	}
	var eventID int64
	if err := q.QueryRow(ctx,
		// The run is read from the agent row in the same statement, so an
		// event is never stamped with a run it was not written in. A caller
		// that starts a run must have written agents.run_id before its first
		// event (see commitPhaseTx).
		`INSERT INTO events (tenant_id, agent_id, seq, type, payload, run_id)
		 SELECT $1, $2, $3, $4, $5::json, (SELECT nullif(run_id, '') FROM agents WHERE id = $2) RETURNING id`,
		tenantID, agentID, seq, typ, string(b)).Scan(&eventID); err != nil {
		return fmt.Errorf("workflow: add event: %w", err)
	}
	if err := queueWebhooks(ctx, q, tenantID, eventID, typ); err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `SELECT pg_notify('workflow_events', $1)`, agentID); err != nil {
		return fmt.Errorf("workflow: notify: %w", err)
	}
	return nil
}

// now is the engine's clock, truncated to what Postgres keeps.
func (e *Engine) now() time.Time { return e.opts.Now().UTC() }
