package workflow

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// WorkflowSummary is one workflow of a tenant as the editor's start page lists
// it: the latest version and what identifies its code, not the code itself.
type WorkflowSummary struct {
	ID          string
	Description string
	Version     int
	CodeHash    string
	// PublishedAt is when the latest version was published, in UTC.
	PublishedAt time.Time
	// OpenCase says an authoring case for it is not closed yet, so the editor
	// can show that someone is already working on a change.
	OpenCase bool
}

// TenantName is the display name of a tenant, for the editor's "who am I".
func (e *Engine) TenantName(ctx context.Context, tenantID string) (string, error) {
	if err := notFoundIfNotUUID(tenantID); err != nil {
		return "", err
	}
	var name string
	err := e.pool.QueryRow(ctx, `SELECT name FROM tenants WHERE id = $1`, tenantID).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("workflow: tenant name: %w", err)
	}
	return name, nil
}

// Workflows lists the tenant's workflow definitions, latest version each,
// ordered by id so a page does not reshuffle between loads. Agents are left
// out: they have no diagram and the editor has nothing to show for them. It is
// capped at one page like the other lists.
func (e *Engine) Workflows(ctx context.Context, tenantID string) ([]WorkflowSummary, error) {
	if err := notFoundIfNotUUID(tenantID); err != nil {
		return nil, err
	}
	// A workflow's kind is fixed by its first version, so the latest row alone
	// decides whether it is listed.
	rows, err := e.pool.Query(ctx,
		`SELECT d.id, d.description, d.version, d.code_hash, d.created_at,
		        EXISTS (SELECT 1 FROM authoring_cases c
		                WHERE c.tenant_id = d.tenant_id AND c.definition_id = d.id AND c.status <> 'closed')
		 FROM (SELECT DISTINCT ON (id) * FROM definitions WHERE tenant_id = $1 ORDER BY id, version DESC) d
		 WHERE d.kind = $2
		 ORDER BY d.id LIMIT $3`, tenantID, KindWorkflow, maxPage)
	if err != nil {
		return nil, fmt.Errorf("workflow: list workflows: %w", err)
	}
	defer rows.Close()
	out := []WorkflowSummary{}
	for rows.Next() {
		var w WorkflowSummary
		if err := rows.Scan(&w.ID, &w.Description, &w.Version, &w.CodeHash, &w.PublishedAt, &w.OpenCase); err != nil {
			return nil, fmt.Errorf("workflow: list workflows: %w", err)
		}
		// pgx hands back local times; every other time the API sends is UTC.
		w.PublishedAt = w.PublishedAt.UTC()
		out = append(out, w)
	}
	return out, rows.Err()
}
