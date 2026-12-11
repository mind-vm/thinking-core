package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mind-vm/thinking-core/llm"
)

// Pricing is the shape the engine reads from Definition.Pricing: what a
// million tokens cost, in millionths of the tenant's currency. A definition
// without prices is free to the meter, which is also how a self-hosted model
// is configured.
type Pricing struct {
	InputMicrosPerMTok  int64 `json:"input_micros_per_mtok"`
	OutputMicrosPerMTok int64 `json:"output_micros_per_mtok"`
}

// cost rounds up: a call that used a token must never be free, or a cheap
// model called in a loop would never meet its budget.
// parsePricing reads a definition's pricing. Empty (or {}) is a deliberate
// "free" definition, such as a local model, and costs nothing; anything that
// is not an object of known, non-negative fields is an error, because a
// typo'd price silently read as zero would let an agent spend without limit.
func parsePricing(raw []byte) (Pricing, error) {
	var p Pricing
	if len(bytes.TrimSpace(raw)) == 0 {
		return p, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return Pricing{}, fmt.Errorf("pricing must be an object with input_micros_per_mtok and output_micros_per_mtok: %w", err)
	}
	if p.InputMicrosPerMTok < 0 || p.OutputMicrosPerMTok < 0 {
		return Pricing{}, errors.New("pricing must not be negative")
	}
	return p, nil
}

// ErrPricingUnreadable is what a call is refused with when a definition's
// stored pricing cannot be read (a row from before validation, or edited by
// hand). It is a budget refusal that says why: failing open would let a
// broken definition spend without limit.
var ErrPricingUnreadable = fmt.Errorf("%w: the definition's pricing is unreadable", ErrBudgetExhausted)

func (p Pricing) cost(in, out int) int64 {
	n := int64(in)*p.InputMicrosPerMTok + int64(out)*p.OutputMicrosPerMTok
	return (n + 999_999) / 1_000_000
}

// meter is the model client of one phase of one agent. It refuses a call
// once the agent or its tenant has spent what it may, and records what a
// call cost once it has been paid for. The ai() capability is built on the
// same client, so a script cannot spend around the loop.
//
// The check is before the call and the record after it, so concurrent phases
// of one tenant can overshoot by the calls in flight. A hard cap would need
// reservation, which a per-call price that is only known afterwards rules out.
type meter struct {
	llm.Client
	pool    *pgxpool.Pool
	log     *slog.Logger
	now     func() time.Time
	agentID string
	tenant  string
	// limit is the definition's default for an agent that has no budget of its own.
	limit      *int64
	pricing    Pricing
	pricingErr error
}

func (e *Engine) newMeter(ag Agent, def Definition, inner llm.Client) *meter {
	m := &meter{
		Client: inner, pool: e.pool, log: e.log, now: e.now,
		agentID: ag.ID, tenant: ag.TenantID, limit: def.Limits.BudgetMicros,
	}
	// No pricing at all is a free definition and stays unmetered for cost;
	// pricing that is present but unreadable refuses the call (see check).
	m.pricing, m.pricingErr = parsePricing(def.Pricing)
	return m
}

func periodStart(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// check returns ErrBudgetExhausted, with which budget it was, when no call
// may be made.
func (m *meter) check(ctx context.Context) error {
	if m.pricingErr != nil {
		return fmt.Errorf("%w: %v", ErrPricingUnreadable, m.pricingErr)
	}
	var (
		used, tenantUsed int64
		budget, monthly  *int64
	)
	err := m.pool.QueryRow(ctx,
		`SELECT a.budget_used_micros, a.budget_micros, t.budget_micros_month,
		        coalesce((SELECT u.used_micros FROM tenant_usage u WHERE u.tenant_id = a.tenant_id AND u.period_start = $2), 0)
		 FROM agents a JOIN tenants t ON t.id = a.tenant_id WHERE a.id = $1`,
		m.agentID, periodStart(m.now())).Scan(&used, &budget, &monthly, &tenantUsed)
	if err != nil {
		return fmt.Errorf("workflow: read budget: %w", err)
	}
	if budget == nil {
		budget = m.limit
	}
	if budget != nil && used >= *budget {
		return fmt.Errorf("%w: the agent has spent %d of %d micros", ErrBudgetExhausted, used, *budget)
	}
	if monthly != nil && tenantUsed >= *monthly {
		return fmt.Errorf("%w: the tenant has spent %d of %d micros this month", ErrBudgetExhausted, tenantUsed, *monthly)
	}
	return nil
}

// record adds a paid call to the agent and the tenant's month. It commits on
// its own, outside the phase: the provider bills a call whether or not the
// phase around it is kept, and a context that was cancelled (a kill) does not
// un-bill one that finished.
func (m *meter) record(ctx context.Context, r llm.CompletionResponse) {
	c := m.pricing.cost(r.InputTokens, r.OutputTokens)
	if c == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	tx, err := m.pool.Begin(ctx)
	if err != nil {
		m.log.Error("workflow: spend not recorded", "agent", m.agentID, "micros", c, "error", err)
		return
	}
	defer tx.Rollback(ctx) //nolint:errcheck // a committed tx makes this a no-op
	if _, err := tx.Exec(ctx, `UPDATE agents SET budget_used_micros = budget_used_micros + $2 WHERE id = $1`, m.agentID, c); err != nil {
		m.log.Error("workflow: spend not recorded", "agent", m.agentID, "micros", c, "error", err)
		return
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO tenant_usage (tenant_id, period_start, used_micros) VALUES ($1, $2, $3)
		 ON CONFLICT (tenant_id, period_start) DO UPDATE SET used_micros = tenant_usage.used_micros + $3, updated_at = now()`,
		m.tenant, periodStart(m.now()), c); err != nil {
		m.log.Error("workflow: spend not recorded", "agent", m.agentID, "micros", c, "error", err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		m.log.Error("workflow: spend not recorded", "agent", m.agentID, "micros", c, "error", err)
	}
}

func (m *meter) Complete(ctx context.Context, req llm.CompletionRequest) (llm.CompletionResponse, error) {
	if err := m.check(ctx); err != nil {
		return llm.CompletionResponse{}, m.refusal(ctx, err)
	}
	r, err := m.Client.Complete(ctx, req)
	if err == nil {
		m.record(ctx, r)
	}
	return r, err
}

func (m *meter) Stream(ctx context.Context, req llm.CompletionRequest, onChunk func(string)) (llm.CompletionResponse, error) {
	if err := m.check(ctx); err != nil {
		return llm.CompletionResponse{}, m.refusal(ctx, err)
	}
	r, err := m.Client.Stream(ctx, req, onChunk)
	if err == nil {
		m.record(ctx, r)
	}
	return r, err
}

// refusal keeps a spent budget unwrapped, and treats a failure to read the
// budget like any other infrastructure failure: transient, so the phase is
// retried instead of run unmetered.
func (m *meter) refusal(ctx context.Context, err error) error {
	if errors.Is(err, ErrBudgetExhausted) || ctx.Err() != nil {
		return err
	}
	return &TransientLLMError{Err: err}
}
