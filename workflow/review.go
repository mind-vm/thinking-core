package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/mind-vm/thinking-core/workflow/diagram"
	"github.com/mind-vm/thinking-core/workflow/flowstate"
	"github.com/mind-vm/thinking-core/workflow/internal/linediff"
)

// TimelineEvent is one thing that happened to a case, in the order a reader
// would tell it.
type TimelineEvent struct {
	At   time.Time `json:"at"`
	Kind string    `json:"kind"`
	By   string    `json:"by,omitempty"`
	Text string    `json:"text"`
}

// ReviewCriterion is a criterion with what a person needs to weigh it: whether
// a person confirmed it, and which passing scenarios stand for it.
type ReviewCriterion struct {
	ID   string `json:"id"`
	Text string `json:"text"`
	// Confirmed is false for a criterion added after the person confirmed the
	// others: nobody has looked at it.
	Confirmed bool     `json:"confirmed"`
	Covered   bool     `json:"covered"`
	Scenarios []string `json:"scenarios"`
}

// Story is a scenario as a person reads it.
type Story struct {
	Name     string    `json:"name"`
	By       string    `json:"by"`
	At       time.Time `json:"at"`
	Criteria []string  `json:"criteria"`
	Passed   bool      `json:"passed"`
	Story    string    `json:"story"`
	Detail   string    `json:"detail,omitempty"`
}

// FieldChange is one field of the definition that differs from its base.
type FieldChange struct {
	Field string `json:"field"`
	Was   string `json:"was"`
	Now   string `json:"now"`
}

// Review is what a person reads before publishing. It is computed on every
// read from the proposal's snapshots and the base version, never stored: a
// stored review is a second copy that can disagree with the proposal.
type Review struct {
	Proposal Proposal `json:"proposal"`
	// Case is the case without its scenarios, which Stories tells.
	Case          Case                   `json:"case"`
	Timeline      []TimelineEvent        `json:"timeline"`
	Criteria      []ReviewCriterion      `json:"criteria"`
	Stories       []Story                `json:"stories"`
	Blockers      []string               `json:"blockers"`
	Diff          string                 `json:"diff"`
	Fields        []FieldChange          `json:"fields"`
	Widened       []string               `json:"widened"`
	Diagram       diagram.Envelope       `json:"diagram"`
	Changes       diagram.Changes        `json:"changes"`
	Coverage      flowstate.State        `json:"coverage"`
	Obligations   []flowstate.Obligation `json:"obligations"`
	Mutants       []MutantResult         `json:"mutants"`
	MutantsRun    bool                   `json:"mutants_run"`
	LiveInstances int                    `json:"live_instances"`
	// Probes is, for each agent the draft pins, the latest finished model
	// probe of that exact version, or verdict "none". It is information for the
	// publisher: a probe is a frequency measured on some day, so it is never a
	// gate, and the check does not read it.
	Probes []ReviewProbe `json:"probes"`
	// PolicyChanged says the tenant's policy is not the one the check ran
	// under: what it proved is about rules that no longer hold.
	PolicyChanged bool `json:"policy_changed"`
	// Mermaid is the draft's diagram as text, for ?format=mermaid; the JSON
	// carries the same picture as Diagram.
	Mermaid string `json:"-"`
}

// ReviewProbe is the probe a pinned agent version has, as a publisher reads it.
// Verdict "none" says nobody has probed this version, and the other fields are
// then empty.
type ReviewProbe struct {
	Agent      string     `json:"agent"`
	Version    int        `json:"version"`
	Simulation string     `json:"simulation,omitempty"`
	Passed     int        `json:"passed"`
	Runs       int        `json:"runs"`
	Required   int        `json:"required"`
	Verdict    string     `json:"verdict"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

// ProbeNone is the verdict of a pinned agent version no probe has measured.
const ProbeNone = "none"

// Review builds the Vorlage of a proposal. Author, publisher and admin may
// read it; a simulator alone may not, since it shows the case and the code.
func (e *Engine) Review(ctx context.Context, tenantID string, actor Actor, proposalID string) (Review, error) {
	if err := requireRole(actor, "reading a review", AuthorRole, PublisherRole); err != nil {
		return Review{}, err
	}
	if err := notFoundIfNotUUID(tenantID, proposalID); err != nil {
		return Review{}, err
	}
	p, err := scanProposal(e.pool.QueryRow(ctx, `SELECT `+proposalCols+` FROM proposals WHERE id = $1 AND tenant_id = $2`, proposalID, tenantID))
	if err != nil {
		return Review{}, err
	}
	c, err := scanCase(e.pool.QueryRow(ctx, `SELECT `+caseCols+` FROM authoring_cases WHERE id = $1 AND tenant_id = $2`, p.CaseID, tenantID))
	if err != nil {
		return Review{}, err
	}
	doc, agents, err := readSnapshot(p.definition)
	if err != nil {
		return Review{}, fmt.Errorf("workflow: proposal %s is unreadable: %w", p.ID, err)
	}
	draft := doc.definition()

	var base *Definition
	var baseAgents map[string]Definition
	if p.BaseVersion > 0 {
		b, err := loadDefinition(ctx, e.pool, tenantID, draft.ID, p.BaseVersion)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return Review{}, err
		}
		if err == nil {
			base = &b
			baseAgents = map[string]Definition{}
			for name, v := range b.Agents {
				if a, err := loadDefinition(ctx, e.pool, tenantID, name, v); err == nil {
					baseAgents[name] = a
				}
			}
		}
	}

	r := Review{Proposal: p.Proposal, Probes: []ReviewProbe{}, Blockers: []string{}, Obligations: []flowstate.Obligation{}, Mutants: []MutantResult{},
		Criteria: []ReviewCriterion{}, Stories: []Story{}, Widened: []string{}, Fields: []FieldChange{}}
	r.Timeline = timeline(ctx, e, tenantID, c, p)
	c.Scenarios = []CaseScenario{}
	r.Case = c
	if pc := p.Check; pc != nil {
		r.Blockers = append(r.Blockers, pc.Blockers...)
		r.Obligations = append(r.Obligations, pc.Obligations...)
		r.Mutants = append(r.Mutants, pc.Mutants...)
		r.MutantsRun = pc.MutantsRun
		r.Coverage = pc.Coverage
	}
	if p.Failure != "" {
		r.Blockers = append(r.Blockers, p.Failure)
	}
	if r.Coverage.Nodes == nil {
		r.Coverage = flowstate.State{CodeHash: p.CodeHash, Nodes: map[string]flowstate.NodeStatus{}, Edges: map[string]string{}}
	}

	r.Criteria = reviewCriteria(c, p.Check)
	r.Stories = stories(p)

	baseCode := ""
	if base != nil {
		baseCode = base.Code
	}
	r.Diff = linediff.Unified(baseCode, draft.Code, 3)
	r.Fields, r.Widened = compareDefinitions(base, draft, agents)
	var current string
	if err := e.pool.QueryRow(ctx, `SELECT policy::text FROM tenants WHERE id = $1`, tenantID).Scan(&current); err != nil {
		return Review{}, fmt.Errorf("workflow: read policy: %w", err)
	}
	r.PolicyChanged = !sameJSON(current, p.policy)
	if r.PolicyChanged {
		r.Widened = append(r.Widened, "tenant policy changed since the check ran; it judged the old one")
	}

	dg, err := DiagramOf(e.opts, draft, agents)
	if err != nil {
		return Review{}, err
	}
	r.Diagram = dg.Envelope(diagram.Meta{Workflow: draft.ID, CodeHash: p.CodeHash})
	r.Mermaid = dg.Mermaid()
	var bg *diagram.Graph
	if base != nil {
		if bg, err = DiagramOf(e.opts, *base, baseAgents); err != nil {
			// A base that no longer generates is not a reason to hide the
			// proposal: every box then reads as added.
			e.log.Warn("workflow: review: the base diagram could not be drawn", "proposal", p.ID, "err", err)
			bg = nil
		}
	}
	r.Changes = diagram.Compare(bg, dg)

	if base != nil {
		if err := e.pool.QueryRow(ctx,
			`SELECT count(*) FROM agents WHERE tenant_id = $1 AND definition_id = $2 AND definition_version = $3
			   AND status NOT IN ('completed', 'failed', 'killed')`,
			tenantID, base.ID, base.Version).Scan(&r.LiveInstances); err != nil {
			return Review{}, fmt.Errorf("workflow: count live instances: %w", err)
		}
	}
	if r.Probes, err = e.reviewProbes(ctx, tenantID, agents); err != nil {
		return Review{}, err
	}
	return r, nil
}

// reviewProbes looks up the newest finished probe of each pinned agent version
// that is not a draft: a draft's probe measured text nobody published.
func (e *Engine) reviewProbes(ctx context.Context, tenantID string, agents map[string]Definition) ([]ReviewProbe, error) {
	out := []ReviewProbe{}
	for _, name := range slices.Sorted(maps.Keys(agents)) {
		a := agents[name]
		rp := ReviewProbe{Agent: a.ID, Version: a.Version, Verdict: ProbeNone}
		rec, err := scanSimulation(e.pool.QueryRow(ctx,
			`SELECT `+simCols+` FROM simulations s
			 WHERE s.tenant_id = $1 AND s.kind = 'scenario' AND s.pass_required IS NOT NULL AND s.status = 'done'
			   AND s.definition->>'id' = $2 AND (s.definition->>'version')::int = $3 AND (s.definition->>'draft')::boolean = false
			 ORDER BY s.finished_at DESC, s.id LIMIT 1`, tenantID, a.ID, a.Version))
		if err != nil && !errors.Is(err, ErrNotFound) {
			return nil, err
		}
		if err == nil {
			if err := e.probeVerdict(ctx, &rec); err != nil {
				return nil, err
			}
			rp.Simulation, rp.Runs, rp.Required, rp.Verdict, rp.FinishedAt = rec.ID, rec.Runs, rec.Probe.Required, rec.Probe.Verdict, rec.FinishedAt
			if rec.Passed != nil {
				rp.Passed = *rec.Passed
			}
		}
		out = append(out, rp)
	}
	return out, nil
}

func reviewCriteria(c Case, pc *ProposalCheck) []ReviewCriterion {
	out := make([]ReviewCriterion, 0, len(c.Criteria))
	for _, k := range c.Criteria {
		rc := ReviewCriterion{ID: k.ID, Text: k.Text, Confirmed: c.ConfirmedBy != "" && !k.AddedAfterFreeze, Scenarios: []string{}}
		if pc != nil {
			for _, cc := range pc.Criteria {
				if cc.ID == k.ID {
					rc.Covered, rc.Scenarios = cc.Covered, append(rc.Scenarios, cc.Scenarios...)
				}
			}
		}
		out = append(out, rc)
	}
	return out
}

func stories(p proposalRow) []Story {
	out := make([]Story, 0, len(p.scenarios))
	for _, s := range p.scenarios {
		st := Story{Name: s.Scenario.Name, By: s.By, At: s.At, Criteria: append([]string{}, s.Scenario.Criteria...)}
		if p.Check != nil {
			for _, sc := range p.Check.Scenarios {
				if sc.Name == s.Scenario.Name {
					st.Passed, st.Story, st.Detail = sc.Passed, sc.Story, sc.Detail
				}
			}
		}
		out = append(out, st)
	}
	return out
}

func timeline(ctx context.Context, e *Engine, tenantID string, c Case, p proposalRow) []TimelineEvent {
	ev := []TimelineEvent{{At: c.CreatedAt, Kind: "case_opened", By: c.OpenedBy, Text: "case opened"}}
	if c.ConfirmedAt != nil {
		ev = append(ev, TimelineEvent{At: *c.ConfirmedAt, Kind: "criteria_confirmed", By: c.ConfirmedBy, Text: "criteria confirmed"})
	}
	for _, s := range c.Scenarios {
		ev = append(ev, TimelineEvent{At: s.At, Kind: "scenario", By: s.By, Text: "scenario " + s.Scenario.Name})
	}
	props, err := e.proposalsOf(ctx, tenantID, c.ID)
	if err != nil {
		props = []Proposal{p.Proposal}
	}
	for _, q := range props {
		ev = append(ev, TimelineEvent{At: q.CreatedAt, Kind: "proposal", By: q.ProposedBy, Text: fmt.Sprintf("revision %d proposed (%s)", q.Revision, q.Status)})
	}
	sort.SliceStable(ev, func(i, j int) bool { return ev[i].At.Before(ev[j].At) })
	return ev
}

// pricingText makes absent, null and an empty object the same text, and
// ignores spacing: the database hands back {} where a draft has nothing, and
// a Vorlage that reports "pricing: {} ->" on an unchanged definition teaches
// the reader to skip the field list.
func pricingText(raw json.RawMessage) string {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return string(raw)
	}
	if m, ok := v.(map[string]any); ok && len(m) == 0 {
		v = nil
	}
	if v == nil {
		return ""
	}
	b, err := json.Marshal(v)
	if err != nil {
		return string(raw)
	}
	return string(b)
}

// compareDefinitions lists the fields that differ from the base and, apart,
// what the draft widens: reach a person would otherwise have to find by
// reading both definitions side by side. A new definition has no base, so its
// packs and irreversible permissions all count as widened; its limits do not,
// since there is nothing to have raised them from.
func compareDefinitions(base *Definition, d Definition, agents map[string]Definition) (fields []FieldChange, widened []string) {
	fields, widened = []FieldChange{}, []string{}
	var b Definition
	if base != nil {
		b = *base
	}
	str := func(name, was, now string) {
		if was != now {
			fields = append(fields, FieldChange{Field: name, Was: was, Now: now})
		}
	}
	list := func(name string, was, now []string) {
		w, n := slices.Clone(was), slices.Clone(now)
		slices.Sort(w)
		slices.Sort(n)
		str(name, fmt.Sprint(w), fmt.Sprint(n))
	}
	str("description", b.Description, d.Description)
	str("model", b.Model, d.Model)
	str("system_prompt", b.SystemPrompt, d.SystemPrompt)
	list("packs", b.Packs, d.Packs)
	list("allow_irreversible", b.AllowIrreversible, d.AllowIrreversible)
	str("agents", pinText(b.Agents), pinText(d.Agents))
	str("limits", limitsText(b.Limits), limitsText(d.Limits))
	str("pricing", pricingText(b.Pricing), pricingText(d.Pricing))

	for _, p := range d.Packs {
		if !slices.Contains(b.Packs, p) {
			widened = append(widened, fmt.Sprintf("pack %s added", p))
		}
	}
	for _, p := range d.AllowIrreversible {
		if !slices.Contains(b.AllowIrreversible, p) {
			widened = append(widened, fmt.Sprintf("allow_irreversible: %s added", p))
		}
	}
	// An agent is reach too: a pack it holds is one the workflow now uses.
	for _, name := range slices.Sorted(maps.Keys(d.Agents)) {
		was, had := b.Agents[name]
		if had && was == d.Agents[name] {
			continue
		}
		packs := "none"
		if ps := agents[name].Packs; len(ps) > 0 {
			packs = strings.Join(ps, ", ")
		}
		if had {
			widened = append(widened, fmt.Sprintf("agent %s changed from @%d to @%d (packs: %s)", name, was, d.Agents[name], packs))
		} else {
			widened = append(widened, fmt.Sprintf("agent %s@%d added (packs: %s)", name, d.Agents[name], packs))
		}
	}
	if base != nil {
		for _, l := range []struct {
			name     string
			was, now int
		}{
			{"max_iterations", b.Limits.MaxIterations, d.Limits.MaxIterations},
			{"max_calls_per_script", b.Limits.MaxCallsPerScript, d.Limits.MaxCallsPerScript},
			{"max_result_bytes", b.Limits.MaxResultBytes, d.Limits.MaxResultBytes},
			{"phase_timeout_seconds", b.Limits.PhaseTimeoutSeconds, d.Limits.PhaseTimeoutSeconds},
			{"max_children", b.Limits.MaxChildren, d.Limits.MaxChildren},
		} {
			// Zero is "the engine's default", so a limit that was set and is
			// now unset has been lifted.
			if l.was > 0 && (l.now == 0 || l.now > l.was) {
				widened = append(widened, fmt.Sprintf("limit %s raised from %d to %s", l.name, l.was, zeroAsDefault(l.now)))
			}
		}
		if bb := b.Limits.BudgetMicros; bb != nil && (d.Limits.BudgetMicros == nil || *d.Limits.BudgetMicros > *bb) {
			now := "no limit"
			if d.Limits.BudgetMicros != nil {
				now = fmt.Sprint(*d.Limits.BudgetMicros)
			}
			widened = append(widened, fmt.Sprintf("limit budget_micros raised from %d to %s", *bb, now))
		}
	}
	return fields, widened
}

func zeroAsDefault(n int) string {
	if n == 0 {
		return "the default"
	}
	return fmt.Sprint(n)
}

func pinText(m map[string]int) string {
	names := make([]string, 0, len(m))
	for n := range m {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = fmt.Sprintf("%s@%d", n, m[n])
	}
	return fmt.Sprint(out)
}

func limitsText(l Limits) string {
	b, _ := json.Marshal(l)
	return string(b)
}
