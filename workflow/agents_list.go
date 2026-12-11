package workflow

import (
	"context"
	"fmt"
)

// Agents lists the tenant's agents, newest first; status "" lists all. It is
// capped at one page: an API that returned every agent a long-lived tenant
// ever started would be a slow query waiting for its first big customer.
func (e *Engine) Agents(ctx context.Context, tenantID string, status Status) ([]Agent, error) {
	if err := notFoundIfNotUUID(tenantID); err != nil {
		return nil, err
	}
	rows, err := e.pool.Query(ctx,
		`SELECT `+agentCols+` FROM agents WHERE tenant_id = $1 AND ($2 = '' OR status = $2)
		 ORDER BY created_at DESC, id LIMIT $3`, tenantID, string(status), maxPage)
	if err != nil {
		return nil, fmt.Errorf("workflow: list agents: %w", err)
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
