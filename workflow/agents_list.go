package workflow

import (
	"context"
	"fmt"
)

// OriginUnknown filters for instances started before origin was kept (NULL).
const OriginUnknown = "unknown"

// AgentFilter narrows ListAgents; every empty field matches all.
type AgentFilter struct {
	Status Status
	// Origin is one of the Origin constants, or OriginUnknown for rows with none.
	Origin     string
	Definition string
}

// ValidOrigin says whether o is a value AgentFilter.Origin accepts.
func ValidOrigin(o string) bool {
	switch o {
	case "", OriginAPI, OriginCron, OriginWebhook, OriginChild, OriginMCP, OriginUnknown:
		return true
	}
	return false
}

// Agents lists the tenant's agents, newest first; status "" lists all. It is
// capped at one page: an API that returned every agent a long-lived tenant
// ever started would be a slow query waiting for its first big customer.
func (e *Engine) Agents(ctx context.Context, tenantID string, status Status) ([]Agent, error) {
	return e.ListAgents(ctx, tenantID, AgentFilter{Status: status})
}

// ListAgents is Agents with a filter.
func (e *Engine) ListAgents(ctx context.Context, tenantID string, f AgentFilter) ([]Agent, error) {
	if err := notFoundIfNotUUID(tenantID); err != nil {
		return nil, err
	}
	if !ValidOrigin(f.Origin) {
		return nil, invalidf("unknown origin %q", f.Origin)
	}
	rows, err := e.pool.Query(ctx,
		`SELECT `+agentCols+` FROM agents WHERE tenant_id = $1 AND ($2 = '' OR status = $2)
		   AND ($3 = '' OR ($3 = 'unknown' AND origin IS NULL) OR origin = $3)
		   AND ($4 = '' OR definition_id = $4)
		 ORDER BY created_at DESC, id LIMIT $5`, tenantID, string(f.Status), f.Origin, f.Definition, maxPage)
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

// AgentCounts is how many instances there are by status and by origin; an
// instance without an origin counts under OriginUnknown.
type AgentCounts struct {
	ByStatus map[string]int
	ByOrigin map[string]int
}

// AgentCounts counts the tenant's instances, of one definition when it is
// given. It is a GROUP BY, so it is not capped at a page.
func (e *Engine) AgentCounts(ctx context.Context, tenantID, definition string) (AgentCounts, error) {
	if err := notFoundIfNotUUID(tenantID); err != nil {
		return AgentCounts{}, err
	}
	out := AgentCounts{ByStatus: map[string]int{}, ByOrigin: map[string]int{}}
	rows, err := e.pool.Query(ctx,
		`SELECT status, coalesce(origin, 'unknown'), count(*) FROM agents
		 WHERE tenant_id = $1 AND ($2 = '' OR definition_id = $2) GROUP BY 1, 2`, tenantID, definition)
	if err != nil {
		return out, fmt.Errorf("workflow: count agents: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var st, or string
		var n int
		if err := rows.Scan(&st, &or, &n); err != nil {
			return out, err
		}
		out.ByStatus[st] += n
		out.ByOrigin[or] += n
	}
	return out, rows.Err()
}
