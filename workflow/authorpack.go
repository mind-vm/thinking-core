package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/diagram"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// The assistant of ADR-0034 is two agents, and each holds one pack. They are
// the engine's, not the host's: their handlers call unexported engine methods
// (and the engine's role checks), which a pack built from a callback could not.
// The host chooses only what a proposed workflow may name (Authoring.Packs).
const (
	// PackAuthor is the pack of the agent that writes the workflow.
	PackAuthor = "author"
	// PackAuthorScenarios is the pack of the agent that writes the scenarios
	// that judge it. It is never given code: caseBrief has none.
	PackAuthorScenarios = "author.scenarios"
)

// simulatorRole is the role the assistant holds beside author. It is the same
// string the API guards its simulation routes with; the assistant never
// reaches those routes, but its actor reads like any other principal's.
const simulatorRole = "simulator"

const (
	// maxSimulateScenarios and maxSimulateRuns bound one simulate() call: the
	// assistant's loop is meant to be cheap enough to run often, and the full
	// check is what the engine runs when it proposes.
	maxSimulateScenarios = 20
	maxSimulateRuns      = 3

	// A result is a summary for a model's context window, never a report.
	maxDetailBytes   = 300
	maxResultBlocker = 20
	maxInfoBlockers  = 10
	maxInfoProposals = 3
	maxBaseCodeBytes = 60 << 10

	// What a view of a case may weigh. The engine lets a case grow past both
	// (50 criteria of 500 bytes, 100 names in each of five lists, 100
	// scenarios), so a view is fitted to its cap and says what it left out.
	maxCaseInfoBytes  = 96 << 10
	maxCaseBriefBytes = 32 << 10
)

// authorDeadline is how long simulate() and coverage() may take. A variable so
// a test can make it expire without waiting out the real one.
var authorDeadline = 2 * time.Minute

// checkAuthoringOptions refuses what would make the assistant's packs
// ambiguous or its reach wider than the host chose. The two names are the
// engine's whether or not the host opted in: a host capability that took one
// would be enabled by a definition that names it, and then be taken for the
// assistant.
func checkAuthoringOptions(opts *Options) error {
	for _, name := range []string{PackAuthor, PackAuthorScenarios} {
		if _, ok := opts.Capabilities[name]; ok {
			return fmt.Errorf("workflow: %q is the engine's own pack name (ADR-0034); a host capability needs another", name)
		}
		if _, ok := opts.Effects[name]; ok {
			return fmt.Errorf("workflow: %q is the engine's own pack name (ADR-0034); an effect needs another", name)
		}
	}
	if opts.Authoring == nil {
		return nil
	}
	// A copy: the list is what a proposal is held to, and a host that edits
	// its slice afterwards must not widen a running engine.
	a := Authoring{Packs: slices.Clone(opts.Authoring.Packs), Language: opts.Authoring.Language}
	if _, err := languageOf(opts, Definition{Language: a.Language}); err != nil {
		return fmt.Errorf("workflow: Authoring.Language: %w", err)
	}
	for _, p := range a.Packs {
		if p == PackAuthor || p == PackAuthorScenarios {
			return fmt.Errorf("workflow: Authoring.Packs lists %q; a proposed workflow cannot hold the pen", p)
		}
	}
	opts.Authoring = &a
	return nil
}

// assistantActor is who the engine sees when the assistant calls it: the
// instance's own name, the two roles and nothing else. Never Admin: a role
// the host configured on the assistant is a matter of the host's, and the
// assistant must not be able to confirm, publish or read a shadow run whatever
// it is told.
func assistantActor(sessionID string) Actor {
	return Actor{Name: agentActorPrefix + sessionID, Roles: []string{simulatorRole, AuthorRole}}
}

// authoringCapabilities are the two capabilities the engine adds to its own
// options when the host opted in. They close over the engine and read the
// tenant and the instance from the BuildContext they are built with.
func (e *Engine) authoringCapabilities() map[string]agentloop.Capability {
	return map[string]agentloop.Capability{
		PackAuthor: {
			Name:        PackAuthor,
			Description: "write a workflow for a person to review: open a case, propose a draft, read what the engine's check found",
			Build: func(bc agentloop.BuildContext) ([]sandbox.Pack, error) {
				f := e.facade(bc)
				return []sandbox.Pack{{
					Name:        PackAuthor,
					Description: "open cases, write criteria, simulate and propose workflows",
					Prompt:      authorPromptIn(e.authoringLanguage()),
					Funcs:       f.authorFuncs(),
				}}, nil
			},
		},
		PackAuthorScenarios: {
			Name:        PackAuthorScenarios,
			Description: "write the scenarios that judge a proposed workflow, without seeing its code",
			Build: func(bc agentloop.BuildContext) ([]sandbox.Pack, error) {
				f := e.facade(bc)
				return []sandbox.Pack{{
					Name:        PackAuthorScenarios,
					Description: "read a case's criteria and gaps, write scenarios",
					Prompt:      scenariosPrompt,
					Funcs:       f.scenarioFuncs(),
				}}, nil
			},
		},
	}
}

// authorFacade is everything the assistant can do to the engine, and no more:
// its method set is pinned by a test, so that a publish, a confirmation or a
// shadow run is something this type cannot be made to do by adding a call.
type authorFacade struct {
	// api is the engine's public surface the assistant may use, as an
	// interface so that what it can reach is a list a test reads. e is for
	// the reads that have no public method (the tenant's own rows).
	api     authoringAPI
	e       *Engine
	tenant  string
	session string
	actor   Actor
	// principal is set when a person's token drives the facade (AuthorTools)
	// and not an agent: it then reaches every case of the tenant, as it does
	// over HTTP, since there is no workflow instance whose case could be meant.
	principal bool
}

// authoringAPI is every engine method the assistant calls. It has no
// confirmation, publication, decline, closing or shadow method, and a test
// holds it to that: the assistant proposes, a person decides.
type authoringAPI interface {
	OpenCase(ctx context.Context, tenantID string, actor Actor, spec OpenCaseSpec) (Case, error)
	ReviseCriteria(ctx context.Context, tenantID string, actor Actor, caseID string, criteria []string, iface *Interface, idemKey string) (Case, error)
	AddCriteria(ctx context.Context, tenantID string, actor Actor, caseID string, criteria []string, idemKey string) (Case, error)
	SubmitScenarios(ctx context.Context, tenantID string, actor Actor, caseID string, scenarios []*scenario.Scenario, idemKey string) (Case, error)
	Propose(ctx context.Context, tenantID string, actor Actor, caseID string, draft json.RawMessage, idemKey string) (Proposal, error)
	Case(ctx context.Context, tenantID string, actor Actor, id string) (Case, error)
	// The three below are a person's alone (AuthorTools): the agent's pack
	// binds none of them, and EditDiagram refuses an agent's actor itself.
	CaseDiagram(ctx context.Context, tenantID string, actor Actor, caseID string) (diagram.Envelope, error)
	EditDiagram(ctx context.Context, tenantID string, actor Actor, spec DiagramEditSpec) (DiagramEditResult, error)
	ProposeDiagramDraft(ctx context.Context, tenantID string, actor Actor, caseID, codeHash, idemKey string) (Proposal, error)
	WithdrawScenarios(ctx context.Context, tenantID string, actor Actor, caseID string, names []string) (Case, error)
}

func (e *Engine) facade(bc agentloop.BuildContext) *authorFacade {
	return &authorFacade{api: e, e: e, tenant: bc.Scope.WorkspaceID, session: bc.SessionID, actor: assistantActor(bc.SessionID)}
}

// writeKey is the key a write is made under: the same for every run of one
// call, different for every call. The loop is at-least-once (a script that
// ran before its result was stored runs again), and a criterion added twice
// or a proposal made twice is not what was meant.
func (f *authorFacade) writeKey(c sandbox.Call) (string, error) {
	if c.Session.Seq <= 0 {
		return "", fmt.Errorf("%s: cannot be recorded from a step that was not saved; try again", c.Name)
	}
	return "agent:" + effectKey(f.session, c.Session.Seq, c.Index), nil
}

// caseOf finds the case a call is about: the one named, else the one open case
// of the workflow instance that started this agent. An ambiguous or missing
// answer is an error that says what to do, because a guess here would write to
// someone else's case.
func (f *authorFacade) caseOf(ctx context.Context, id string) (Case, error) {
	if id != "" {
		c, err := f.api.Case(ctx, f.tenant, f.actor, id)
		if err != nil {
			return Case{}, err
		}
		return c, f.ownsCase(ctx, c)
	}
	if err := notFoundIfNotUUID(f.session); err != nil {
		return Case{}, invalidf("pass the case id: this agent has no workflow instance whose case could be meant")
	}
	rows, err := f.e.pool.Query(ctx,
		`SELECT c.id::text FROM authoring_cases c
		 WHERE c.tenant_id = $1 AND c.status <> 'closed'
		   AND c.owner_instance = (SELECT parent_id FROM agents WHERE id = $2 AND tenant_id = $1)
		 ORDER BY c.created_at, c.id`, f.tenant, f.session)
	if err != nil {
		return Case{}, fmt.Errorf("workflow: find case: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return Case{}, fmt.Errorf("workflow: find case: %w", err)
	}
	switch len(ids) {
	case 1:
		return f.api.Case(ctx, f.tenant, f.actor, ids[0])
	case 0:
		return Case{}, invalidf("pass the case id: no open case belongs to the workflow that started you")
	default:
		return Case{}, invalidf("pass the case id: %d open cases belong to the workflow that started you (%s)", len(ids), strings.Join(ids, ", "))
	}
}

// ownsCase refuses a case that belongs to another workflow instance. The
// engine's role check would let this agent write to any case of the tenant,
// and an id is not a secret (a person reads it off the Vorlage); the agent's
// reach is its own instance's case, or one it opened itself that no instance
// owns.
func (f *authorFacade) ownsCase(ctx context.Context, c Case) error {
	if f.principal {
		return nil
	}
	var parent *string
	if notFoundIfNotUUID(f.session) == nil {
		err := f.e.pool.QueryRow(ctx, `SELECT parent_id::text FROM agents WHERE id = $1 AND tenant_id = $2`, f.session, f.tenant).Scan(&parent)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("workflow: read caller: %w", err)
		}
	}
	switch {
	case c.OwnerInstance != "" && parent != nil && c.OwnerInstance == *parent:
		return nil
	case c.OwnerInstance == "" && c.OpenedBy == f.actor.Name:
		return nil
	}
	return invalidf("not your case; leave the case id out or open your own")
}

// confirmedCase is caseOf for what only a confirmed case allows: code and
// scenarios come after a person confirmed the criteria (Fachkonzept §17).
func (f *authorFacade) confirmedCase(ctx context.Context, id string) (Case, error) {
	c, err := f.caseOf(ctx, id)
	if err != nil {
		return Case{}, err
	}
	switch c.Status {
	case CaseConfirmed:
		return c, nil
	case CaseClosed:
		return Case{}, fmt.Errorf("%w: case %s is closed", ErrState, c.ID)
	}
	return Case{}, fmt.Errorf("%w: "+notConfirmedMsg, ErrState, c.ID)
}

// --- arguments ----------------------------------------------------------

// caseArg splits the optional leading case id from the rest of the arguments:
// every function takes it first, and a script that has one case says nothing.
func caseArg(c sandbox.Call) (string, []any) {
	if len(c.Args) > 0 {
		if s, ok := c.Args[0].(string); ok {
			return s, c.Args[1:]
		}
		// An explicit undefined stands for "the case I opened": a script that
		// builds its arguments in a variable passes it that way.
		if c.Args[0] == nil && len(c.Args) > 1 {
			return "", c.Args[1:]
		}
	}
	return "", c.Args
}

func strictJSON(v any, dst any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("not JSON: %v", err)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	return nil
}

type openArgs struct {
	Definition string     `json:"definition"`
	Intent     string     `json:"intent"`
	Criteria   []string   `json:"criteria"`
	Interface  *Interface `json:"interface"`
}

func openSpec(c sandbox.Call) (OpenCaseSpec, error) {
	var a openArgs
	if len(c.Args) != 1 {
		return OpenCaseSpec{}, errors.New("openCase: pass one object {definition, intent, criteria, interface?}")
	}
	if err := strictJSON(c.Arg(0), &a); err != nil {
		return OpenCaseSpec{}, fmt.Errorf("openCase: %v; pass {definition, intent, criteria, interface?}", err)
	}
	spec := OpenCaseSpec{DefinitionID: a.Definition, Intent: a.Intent, Criteria: a.Criteria}
	if a.Interface != nil {
		spec.Interface = *a.Interface
	}
	return spec, nil
}

// criteriaArgs reads (caseId?, criteria: string[]) for addCriteria and
// (caseId?, criteria, interface?) for reviseCriteria.
func criteriaArgs(c sandbox.Call, withInterface bool) (caseID string, texts []string, iface *Interface, err error) {
	caseID, rest := caseArg(c)
	max := 1
	if withInterface {
		max = 2
	}
	if len(rest) < 1 || len(rest) > max {
		return "", nil, nil, fmt.Errorf("%s: pass (caseId?, criteria: string[]%s)", c.Name, map[bool]string{true: ", interface?", false: ""}[withInterface])
	}
	if err := strictJSON(rest[0], &texts); err != nil {
		return "", nil, nil, fmt.Errorf("%s: criteria must be an array of strings: %v", c.Name, err)
	}
	if len(rest) == 2 && rest[1] != nil {
		var in Interface
		if err := strictJSON(rest[1], &in); err != nil {
			return "", nil, nil, fmt.Errorf("%s: interface: %v", c.Name, err)
		}
		iface = &in
	}
	return caseID, texts, iface, nil
}

// draftArg reads (caseId?, draft, ...rest) and gives the draft as the JSON a
// proposal takes. The assistant's Draft has no kind, and a proposal is always
// a workflow, so it is set here instead of being one more thing to get wrong.
func draftArg(c sandbox.Call, maxRest int) (caseID string, draft json.RawMessage, rest []any, err error) {
	caseID, args := caseArg(c)
	if len(args) < 1 || len(args) > 1+maxRest {
		return "", nil, nil, fmt.Errorf("%s: pass (caseId?, draft)", c.Name)
	}
	m, ok := args[0].(map[string]any)
	if !ok {
		return "", nil, nil, fmt.Errorf("%s: the draft is an object {description, code, agents, packs, allow_irreversible?, limits?}", c.Name)
	}
	b, err := workflowDraft(c.Name, m)
	if err != nil {
		return "", nil, nil, err
	}
	return caseID, b, args[1:], nil
}

// workflowDraft gives a draft object as the JSON a proposal takes, with kind
// set and the size bounded; name is the caller in the messages.
func workflowDraft(name string, m map[string]any) (json.RawMessage, error) {
	m = cloneMap(m)
	switch k, _ := m["kind"].(string); k {
	case "":
		m["kind"] = KindWorkflow
	case KindWorkflow:
	default:
		return nil, fmt.Errorf("%s: a draft is a workflow; leave kind out", name)
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("%s: the draft is not JSON: %v", name, err)
	}
	if len(b) > maxDraftBytes {
		return nil, fmt.Errorf("%s: the draft is %d bytes, over the %d a proposal may have", name, len(b), maxDraftBytes)
	}
	return b, nil
}

func cloneMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m)+1)
	for k, v := range m {
		out[k] = v
	}
	return out
}

// scenarioFrom reads one scenario from what a script has: an object, or the
// YAML or JSON text of one. It is the parser the files go through, so the
// message names the field a model must fix.
func scenarioFrom(v any) (*scenario.Scenario, error) {
	switch x := v.(type) {
	case string:
		return scenario.Parse([]byte(x))
	case map[string]any:
		b, err := json.Marshal(x)
		if err != nil {
			return nil, err
		}
		return scenario.Parse(b)
	}
	return nil, errors.New("a scenario is an object, or the YAML text of one")
}

func scenariosArg(c sandbox.Call) (string, []*scenario.Scenario, error) {
	caseID, rest := caseArg(c)
	if len(rest) != 1 {
		return "", nil, errors.New("submitScenarios: pass (caseId?, scenarios: object[])")
	}
	list, ok := rest[0].([]any)
	if !ok || len(list) == 0 {
		return "", nil, errors.New("submitScenarios: scenarios is a non-empty array")
	}
	out := make([]*scenario.Scenario, 0, len(list))
	for i, v := range list {
		sc, err := scenarioFrom(v)
		if err != nil {
			return "", nil, fmt.Errorf("submitScenarios: scenario %d: %v", i+1, err)
		}
		out = append(out, sc)
	}
	return caseID, out, nil
}

// --- results -------------------------------------------------------------

// plain is v as JSON-shaped Go values: what a script reads, and with no nil
// slice that would reach it as null.
func plain(v any) any {
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		return nil
	}
	return out
}

func criteriaView(cs []CaseCriterion) []any {
	out := make([]any, 0, len(cs))
	for _, k := range cs {
		m := map[string]any{"id": k.ID, "text": k.Text}
		if k.AddedAfterFreeze {
			m["added_after_freeze"] = true
		}
		out = append(out, m)
	}
	return out
}

// caseView is what both agents read of a case. Scenarios are named with the
// criteria they cover and nothing else: how they were written is the other
// agent's business.
func caseView(c Case) map[string]any {
	scs := make([]any, 0, len(c.Scenarios))
	for _, s := range c.Scenarios {
		crit := s.Scenario.Criteria
		if crit == nil {
			crit = []string{}
		}
		v := map[string]any{"name": clipText(s.Scenario.Name, maxNameBytes), "criteria": crit}
		if s.Carried {
			v["carried"] = true
		}
		scs = append(scs, v)
	}
	out := map[string]any{
		"id": c.ID, "definition": c.DefinitionID, "status": c.Status, "intent": c.Intent,
		"hash": c.CriteriaHash, "criteria": criteriaView(c.Criteria), "interface": plain(c.Interface), "scenarios": scs,
	}
	if c.Origin == OriginDiagram {
		// Only a diagram case has these, and a code case's view stays as the
		// prompts and their goldens know it. Without them an author could not
		// tell which scenarios are carried (and so withdrawable) or which
		// already went.
		wd := make([]any, 0, len(c.Withdrawn))
		for _, w := range c.Withdrawn {
			wd = append(wd, map[string]any{"name": clipText(w.Name, maxNameBytes), "by": w.By})
		}
		out["origin"], out["withdrawn"] = c.Origin, wd
	}
	return out
}

// writeView is the short answer of a write: where the case stands, by ids
// only. A write that has happened must never fail on the size of its answer
// (the gate would throw after the change was made, and the script would run
// it again), so nothing a person or a model wrote comes back; caseInfo has it.
func writeView(c Case) map[string]any {
	ids := make([]any, 0, len(c.Criteria))
	for _, k := range c.Criteria {
		ids = append(ids, map[string]any{"id": k.ID})
	}
	return map[string]any{"id": c.ID, "status": c.Status, "hash": c.CriteriaHash, "criteria": ids}
}

// fitView makes a view of a case fit its cap by leaving out the least useful
// parts first, and says so: truncated is true and left_out names what went.
// A case that can no longer be read is a case nobody can finish, which is
// worse than one read in part.
func fitView(out map[string]any, max int) map[string]any {
	size := func() int { b, _ := json.Marshal(out); return len(b) }
	// Room for the notes themselves.
	budget := max - 1024
	if size() <= budget {
		return out
	}
	var left []any
	note := func(what string) { left = append(left, what); out["truncated"] = true; out["left_out"] = left }
	steps := []func() bool{
		func() bool {
			base, ok := out["base"].(map[string]any)
			if _, has := base["code"]; !ok || !has {
				return false
			}
			delete(base, "code")
			base["code_note"] = "left out: the result was too large"
			note("base code")
			return true
		},
		func() bool {
			ps, _ := out["proposals"].([]any)
			for _, p := range ps {
				if m, ok := p.(map[string]any); ok {
					if bl, _ := m["blockers"].([]any); len(bl) > 3 {
						m["blockers"] = bl[:3]
					}
				}
			}
			note("blockers beyond the first 3 of each proposal")
			return len(ps) > 0
		},
		func() bool {
			scs, _ := out["scenarios"].([]any)
			for _, s := range scs {
				if m, ok := s.(map[string]any); ok {
					delete(m, "criteria")
				}
			}
			note("the criteria of each scenario")
			return len(scs) > 0
		},
		func() bool {
			cs, _ := out["criteria"].([]any)
			for _, c := range cs {
				if m, ok := c.(map[string]any); ok {
					if t, ok := m["text"].(string); ok {
						m["text"] = clipText(t, 160)
					}
				}
			}
			note("criteria text beyond 160 bytes")
			return len(cs) > 0
		},
		func() bool {
			iface, _ := out["interface"].(map[string]any)
			delete(iface, "input")
			for k, v := range iface {
				if l, ok := v.([]any); ok && len(l) > 20 {
					iface[k] = l[:20]
				}
			}
			note("the interface's input and names beyond 20 of each kind")
			return iface != nil
		},
		func() bool {
			scs, _ := out["scenarios"].([]any)
			if len(scs) > 40 {
				out["scenarios"] = scs[:40]
				out["scenarios_total"] = len(scs)
			}
			note("scenarios beyond the first 40")
			return len(scs) > 40
		},
		func() bool {
			if t, ok := out["intent"].(string); ok {
				out["intent"] = clipText(t, 1000)
			}
			note("intent beyond 1000 bytes")
			return true
		},
		func() bool {
			out["interface"] = map[string]any{}
			if scs, _ := out["scenarios"].([]any); len(scs) > 10 {
				out["scenarios_total"] = len(scs)
				out["scenarios"] = scs[:10]
			}
			note("the interface, and scenarios beyond the first 10")
			return true
		},
	}
	for _, step := range steps {
		if step() && size() <= budget {
			return out
		}
	}
	return out
}

func clipText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && s[cut]&0xC0 == 0x80 {
		cut--
	}
	return s[:cut] + "..."
}

func clipAll(in []string, max, each int) []any {
	out := make([]any, 0, min(len(in), max))
	for i, s := range in {
		if i == max {
			break
		}
		out = append(out, clipText(s, each))
	}
	return out
}

// gapsOf says what a check found missing, as labels a person would say: which
// criterion, which way out of which test, which change nobody noticed. It is
// built from the check's structure and not from its sentences, so that
// nothing a failing run printed (a detail that may quote an error from the
// draft) reaches the agent that must not see the code.
func gapsOf(pc *ProposalCheck) []string {
	gaps := []string{}
	if pc == nil {
		return gaps
	}
	for _, k := range pc.Criteria {
		if !k.Covered {
			gaps = append(gaps, fmt.Sprintf("criterion %s has no passing scenario", k.ID))
		}
	}
	for _, s := range pc.Scenarios {
		if !s.Passed {
			gaps = append(gaps, fmt.Sprintf("scenario %s does not pass against the draft", s.Name))
		}
	}
	for _, ob := range pc.Obligations {
		if ob.Kind == "stage" {
			gaps = append(gaps, fmt.Sprintf("stage '%s' is reached by no scenario", ob.Label))
		} else {
			gaps = append(gaps, fmt.Sprintf("the way %s is taken by no scenario", ob.Label))
		}
	}
	for _, m := range pc.Mutants {
		if m.Outcome == MutantSurvived {
			gaps = append(gaps, m.Label+": kein Szenario merkt es")
		}
	}
	if pc.TimedOut {
		gaps = append(gaps, "the check ran out of time")
	}
	return gaps
}

// --- the functions ---------------------------------------------------------

func readSpec(name, global, why string, validate func(sandbox.Call) error, max int, h func(sandbox.Call) (any, error)) sandbox.FuncSpec {
	return sandbox.FuncSpec{Name: name, Global: global, Class: sandbox.Read, Validate: validate, MaxResultBytes: max, Handler: h, NoSimulation: why}
}

const (
	whyTenantData = "what it returns is this tenant's own cases and definitions, which no pack can make up; a scenario answers it"
	whyRunsEngine = "it runs the engine's own checks against the tenant's pinned agents; a simulation of the assistant has no tenant to read them from"
)

func (f *authorFacade) authorFuncs() []sandbox.FuncSpec {
	return []sandbox.FuncSpec{
		readSpec("author.catalog", "catalog", whyTenantData, noArgs("catalog"), 40<<10, func(c sandbox.Call) (any, error) {
			return f.Catalog(c.Context())
		}),
		{
			Name: "author.openCase", Global: "openCase", Class: sandbox.Write, MaxResultBytes: 8 << 10,
			Validate: func(c sandbox.Call) error { _, err := openSpec(c); return err },
			Handler: func(c sandbox.Call) (any, error) {
				spec, err := openSpec(c)
				if err != nil {
					return nil, err
				}
				if spec.IdempotencyKey, err = f.writeKey(c); err != nil {
					return nil, err
				}
				return f.openCase(c.Context(), spec)
			},
			Simulate: func(c sandbox.Call, st *sandbox.SimState) (any, error) {
				spec, err := openSpec(c)
				if err != nil {
					return nil, err
				}
				return simWrite(st, true, "", spec.Criteria), nil
			},
		},
		{
			Name: "author.reviseCriteria", Global: "reviseCriteria", Class: sandbox.Write, MaxResultBytes: 8 << 10,
			Validate: func(c sandbox.Call) error { _, _, _, err := criteriaArgs(c, true); return err },
			Handler: func(c sandbox.Call) (any, error) {
				id, texts, iface, err := criteriaArgs(c, true)
				if err != nil {
					return nil, err
				}
				key, err := f.writeKey(c)
				if err != nil {
					return nil, err
				}
				kase, err := f.caseOf(c.Context(), id)
				if err != nil {
					return nil, err
				}
				return f.reviseCriteria(c.Context(), kase.ID, texts, iface, key)
			},
			Simulate: func(c sandbox.Call, st *sandbox.SimState) (any, error) {
				id, texts, _, err := criteriaArgs(c, true)
				if err != nil {
					return nil, err
				}
				return simWrite(st, false, id, texts), nil
			},
		},
		{
			Name: "author.addCriteria", Global: "addCriteria", Class: sandbox.Write, MaxResultBytes: 8 << 10,
			Validate: func(c sandbox.Call) error { _, _, _, err := criteriaArgs(c, false); return err },
			Handler: func(c sandbox.Call) (any, error) {
				id, texts, _, err := criteriaArgs(c, false)
				if err != nil {
					return nil, err
				}
				key, err := f.writeKey(c)
				if err != nil {
					return nil, err
				}
				kase, err := f.caseOf(c.Context(), id)
				if err != nil {
					return nil, err
				}
				kase, err = f.api.AddCriteria(c.Context(), f.tenant, f.actor, kase.ID, texts, key)
				if err != nil {
					return nil, err
				}
				return writeView(kase), nil
			},
			Simulate: func(c sandbox.Call, st *sandbox.SimState) (any, error) {
				id, texts, _, err := criteriaArgs(c, false)
				if err != nil {
					return nil, err
				}
				return simWrite(st, false, id, texts), nil
			},
		},
		{
			// Untrusted: the scenario names in it were written by the other
			// agent, and the blockers quote labels the draft's author chose.
			Name: "author.caseInfo", Global: "caseInfo", Class: sandbox.Read, Untrusted: true, MaxResultBytes: maxCaseInfoBytes,
			Validate:     caseIDOnly("caseInfo"),
			NoSimulation: whyTenantData,
			Handler: func(c sandbox.Call) (any, error) {
				id, _ := caseArg(c)
				return f.CaseInfo(c.Context(), id)
			},
		},
		readSpec("author.checkWorkflow", "checkWorkflow", whyRunsEngine, func(c sandbox.Call) error {
			_, _, _, err := draftArg(c, 0)
			return err
		}, 16<<10, func(c sandbox.Call) (any, error) {
			id, draft, _, err := draftArg(c, 0)
			if err != nil {
				return nil, err
			}
			return f.CheckWorkflow(c.Context(), id, draft)
		}),
		untrusted(readSpec("author.simulate", "simulate", whyRunsEngine, func(c sandbox.Call) error {
			_, _, _, _, err := simulateArgs(c)
			return err
		}, 16<<10, func(c sandbox.Call) (any, error) {
			id, draft, names, runs, err := simulateArgs(c)
			if err != nil {
				return nil, err
			}
			return f.Simulate(c.Context(), id, draft, names, runs)
		})),
		untrusted(readSpec("author.coverage", "coverage", whyRunsEngine, func(c sandbox.Call) error {
			_, _, _, err := draftArg(c, 0)
			return err
		}, 16<<10, func(c sandbox.Call) (any, error) {
			id, draft, _, err := draftArg(c, 0)
			if err != nil {
				return nil, err
			}
			return f.Coverage(c.Context(), id, draft)
		})),
		{
			Name: "author.proposeWorkflow", Global: "proposeWorkflow", Class: sandbox.Write, MaxResultBytes: 4 << 10,
			Validate: func(c sandbox.Call) error { _, _, _, err := draftArg(c, 0); return err },
			Handler: func(c sandbox.Call) (any, error) {
				id, draft, _, err := draftArg(c, 0)
				if err != nil {
					return nil, err
				}
				key, err := f.writeKey(c)
				if err != nil {
					return nil, err
				}
				return f.Propose(c.Context(), id, draft, key)
			},
			Simulate: func(c sandbox.Call, st *sandbox.SimState) (any, error) {
				if _, _, _, err := draftArg(c, 0); err != nil {
					return nil, err
				}
				n := st.Next("author.proposal")
				return map[string]any{"id": fmt.Sprintf("sim-proposal-%d", n), "revision": n, "status": ProposalChecking}, nil
			},
		},
	}
}

func (f *authorFacade) scenarioFuncs() []sandbox.FuncSpec {
	return []sandbox.FuncSpec{
		readSpec("author.scenarios.catalog", "catalog", whyTenantData, noArgs("catalog"), 40<<10, func(c sandbox.Call) (any, error) {
			return f.Catalog(c.Context())
		}),
		{
			// Untrusted for the reason caseInfo is: the criteria and the
			// scenario names are text another model wrote.
			Name: "author.scenarios.caseBrief", Global: "caseBrief", Class: sandbox.Read, Untrusted: true, MaxResultBytes: maxCaseBriefBytes,
			Validate:     caseIDOnly("caseBrief"),
			NoSimulation: whyTenantData,
			Handler: func(c sandbox.Call) (any, error) {
				id, _ := caseArg(c)
				return f.Brief(c.Context(), id)
			},
		},
		{
			// Compute: it parses and validates and reads nothing, so it runs
			// for real in a simulation like any pure function.
			Name: "author.scenarios.checkScenario", Global: "checkScenario", Class: sandbox.Compute, MaxResultBytes: 4 << 10,
			Validate: func(c sandbox.Call) error {
				if len(c.Args) != 1 {
					return errors.New("checkScenario: pass one scenario (an object, or its YAML text)")
				}
				return nil
			},
			Handler: func(c sandbox.Call) (any, error) {
				sc, err := scenarioFrom(c.Arg(0))
				if err == nil {
					err = checkScenarioShape(sc, "")
				}
				if err != nil {
					return map[string]any{"ok": false, "problem": clipText(err.Error(), 600)}, nil
				}
				crit := sc.Criteria
				if crit == nil {
					crit = []string{}
				}
				return map[string]any{"ok": true, "name": sc.Name, "criteria": crit}, nil
			},
		},
		{
			Name: "author.scenarios.submitScenarios", Global: "submitScenarios", Class: sandbox.Write, MaxResultBytes: 4 << 10,
			Validate: func(c sandbox.Call) error { _, _, err := scenariosArg(c); return err },
			Handler: func(c sandbox.Call) (any, error) {
				id, scs, err := scenariosArg(c)
				if err != nil {
					return nil, err
				}
				key, err := f.writeKey(c)
				if err != nil {
					return nil, err
				}
				return f.SubmitScenarios(c.Context(), id, scs, key)
			},
			Simulate: func(c sandbox.Call, st *sandbox.SimState) (any, error) {
				_, scs, err := scenariosArg(c)
				if err != nil {
					return nil, err
				}
				return map[string]any{"accepted": len(scs), "total": len(scs)}, nil
			},
		},
	}
}

// untrusted marks a function whose result carries text another model wrote
// (scenario names, expectation details, labels the draft's author chose).
func untrusted(s sandbox.FuncSpec) sandbox.FuncSpec {
	s.Untrusted = true
	return s
}

func noArgs(name string) func(sandbox.Call) error {
	return func(c sandbox.Call) error {
		if len(c.Args) != 0 {
			return fmt.Errorf("%s: takes no arguments", name)
		}
		return nil
	}
}

func caseIDOnly(name string) func(sandbox.Call) error {
	return func(c sandbox.Call) error {
		if len(c.Args) > 1 {
			return fmt.Errorf("%s: pass at most the case id", name)
		}
		if len(c.Args) == 1 && c.Args[0] != nil {
			if _, ok := c.Args[0].(string); !ok {
				return fmt.Errorf("%s: the case id is a string", name)
			}
		}
		return nil
	}
}

func simulateArgs(c sandbox.Call) (caseID string, draft json.RawMessage, names []string, runs int, err error) {
	caseID, draft, rest, err := draftArg(c, 2)
	if err != nil {
		return "", nil, nil, 0, err
	}
	runs = 1
	if len(rest) > 0 && rest[0] != nil {
		if err := strictJSON(rest[0], &names); err != nil {
			return "", nil, nil, 0, errors.New("simulate: scenarios is an array of scenario names of the case")
		}
	}
	if len(names) > maxSimulateScenarios {
		return "", nil, nil, 0, fmt.Errorf("simulate: %d scenarios, over the %d one call runs; name a subset", len(names), maxSimulateScenarios)
	}
	if len(rest) > 1 && rest[1] != nil {
		n, ok := rest[1].(int64)
		if f, isF := rest[1].(float64); isF && f == float64(int64(f)) {
			n, ok = int64(f), true
		}
		if !ok || n < 1 || n > maxSimulateRuns {
			return "", nil, nil, 0, fmt.Errorf("simulate: runs is a number from 1 to %d", maxSimulateRuns)
		}
		runs = int(n)
	}
	return caseID, draft, names, runs, nil
}

// simWrite is a write's answer in a simulated run: a deterministic id from the
// run's own world, shaped like the real one, and no engine row.
//
// opens says whether the call makes a case. One that only changes a case and
// names none changes the last one this run made, as the real call changes the
// one case its instance has.
func simWrite(st *sandbox.SimState, opens bool, id string, texts []string) map[string]any {
	const last = "author.case.last"
	switch {
	case opens:
		id = fmt.Sprintf("sim-case-%d", st.Next("author.case"))
	case id == "":
		if v, ok := st.Get(last); ok {
			id, _ = v.(string)
		}
		if id == "" {
			id = fmt.Sprintf("sim-case-%d", st.Next("author.case"))
		}
	}
	_ = st.Put(last, id)
	crit := make([]any, 0, len(texts))
	for i := range texts {
		crit = append(crit, map[string]any{"id": fmt.Sprintf("K%d", i+1)})
	}
	return map[string]any{"id": id, "status": CaseCriteria, "hash": "sim-" + id, "criteria": crit}
}

// --- the facade -------------------------------------------------------------

// CaseInfo is the author's view of a case: the criteria and interface, the
// scenarios by name, the base code to change, and what the engine's check said
// of the latest proposals. The author may read code; the scenario writer's
// view (Brief) has none.
func (f *authorFacade) CaseInfo(ctx context.Context, id string) (any, error) {
	c, err := f.caseOf(ctx, id)
	if err != nil {
		return nil, err
	}
	out := caseView(c)
	base := map[string]any{"version": c.BaseVersion}
	if c.BaseVersion > 0 {
		d, err := loadDefinition(ctx, f.e.pool, f.tenant, c.DefinitionID, c.BaseVersion)
		if err != nil {
			return nil, err
		}
		base["code_bytes"] = len(d.Code)
		if lang := languageName(d.Language); lang != f.e.authoringLanguage() || lang != LanguageJavaScript {
			base["language"] = lang
		}
		if len(d.Code) <= maxBaseCodeBytes {
			base["code"] = d.Code
		} else {
			base["code_note"] = fmt.Sprintf("the base code is %d bytes, over the %d this result carries", len(d.Code), maxBaseCodeBytes)
		}
	}
	out["base"] = base
	ps, err := f.e.proposalsOf(ctx, f.tenant, c.ID)
	if err != nil {
		return nil, err
	}
	props := make([]any, 0, maxInfoProposals)
	for i, p := range ps {
		if i == maxInfoProposals {
			break
		}
		m := map[string]any{"id": p.ID, "revision": p.Revision, "status": p.Status}
		blockers := []string{}
		switch {
		case p.Failure != "":
			blockers = append(blockers, p.Failure)
		case p.Check != nil:
			blockers = p.Check.Blockers
		}
		m["blockers"] = clipAll(blockers, maxInfoBlockers, maxDetailBytes)
		if p.DeclineReason != "" {
			m["decline_reason"] = clipText(p.DeclineReason, maxDetailBytes)
		}
		props = append(props, m)
	}
	out["proposals"] = props
	return fitView(out, maxCaseInfoBytes), nil
}

// Brief is the scenario writer's view of a case. It is built from the case and
// the latest check's structure and from nothing else: no code, no hash of the
// code, no line, no diff. What the writer learns of the draft is what is
// missing, as labels, so that it writes a scenario and does not patch around a
// test.
func (f *authorFacade) Brief(ctx context.Context, id string) (any, error) {
	c, err := f.caseOf(ctx, id)
	if err != nil {
		return nil, err
	}
	out := caseView(c)
	ps, err := f.e.proposalsOf(ctx, f.tenant, c.ID)
	if err != nil {
		return nil, err
	}
	gaps := []any{}
	if len(ps) > 0 {
		out["proposal"] = map[string]any{"revision": ps[0].Revision, "status": ps[0].Status}
		for _, g := range gapsOf(ps[0].Check) {
			if len(gaps) == maxResultBlocker {
				break
			}
			gaps = append(gaps, clipText(g, maxDetailBytes))
		}
	}
	out["gaps"] = gaps
	return fitView(out, maxCaseBriefBytes), nil
}

// resolved is a draft read the way a proposal reads it: parsed, adopted by the
// case, its packs and script checked, its agents pinned and the tenant's
// policy read. Everything is read in one read-only transaction that is rolled
// back, so a check changes nothing.
type resolved struct {
	def    Definition
	agents map[string]Definition
	policy json.RawMessage
	pins   map[string]int
}

func (f *authorFacade) resolve(ctx context.Context, c Case, draft json.RawMessage) (resolved, error) {
	def, err := f.e.parseDraft(draft)
	if err != nil {
		return resolved{}, err
	}
	if def.Kind != KindWorkflow {
		return resolved{}, invalidf("a proposal is for a workflow; set kind to %q", KindWorkflow)
	}
	if err := adoptCase(&def, c); err != nil {
		return resolved{}, err
	}
	if err := f.checkDraftNames(ctx, def); err != nil {
		return resolved{}, err
	}
	tx, err := f.e.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return resolved{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // read-only: there is nothing to keep
	pins, agents, err := f.e.pinDraft(ctx, tx, f.tenant, &def)
	if err != nil {
		return resolved{}, err
	}
	var policy string
	if err := tx.QueryRow(ctx, `SELECT policy::text FROM tenants WHERE id = $1`, f.tenant).Scan(&policy); err != nil {
		return resolved{}, fmt.Errorf("workflow: read policy: %w", err)
	}
	if _, err := parseTenantPolicy(json.RawMessage(policy)); err != nil {
		return resolved{}, err
	}
	return resolved{def: def, agents: agents, policy: json.RawMessage(policy), pins: pins}, nil
}

// isProblem says whether err is the draft's own fault, which a check reports as
// a finding for the author to fix, as opposed to a state or an engine error.
func isProblem(err error) bool {
	return errors.Is(err, ErrInvalid) || errors.Is(err, ErrInvalidDefinition) || errors.Is(err, ErrUnknownPack)
}

// checkNames refuses a function under another spelling than the engine's:
// send_mail, as a script in Python calls sendMail, or the pack put before it. A
// scenario would never see such a call, and one that says it must not happen
// would hold whatever the workflow does. A name that is like none passes: a
// criterion may well say that something nobody offers is never called.
func (f *authorFacade) checkNames(ctx context.Context, names []string) error {
	if len(names) == 0 {
		return nil
	}
	d, err := f.catalogData(ctx)
	if err != nil {
		return err
	}
	bare := func(name string) string {
		return strings.ToLower(strings.ReplaceAll(name[strings.LastIndexByte(name, '.')+1:], "_", ""))
	}
	known, like := map[string]bool{}, map[string]string{}
	add := func(name string) { known[name], like[bare(name)] = true, name }
	for _, e := range d.Effects {
		add(e.Name)
	}
	for _, p := range d.Packs {
		for _, fn := range p.Funcs {
			name, _, _ := strings.Cut(fn, ": ")
			add(name)
		}
	}
	for _, n := range names {
		if right, ok := like[bare(n)]; ok && !known[n] {
			return invalidf("there is no function %q; the engine calls it %q", n, right)
		}
	}
	return nil
}

// checkDraftNames is checkNames for a draft. Left alone, a wrong name in
// allow_irreversible is no error anywhere: every run waits for an approval that
// no scenario answers.
func (f *authorFacade) checkDraftNames(ctx context.Context, def Definition) error {
	if err := f.checkNames(ctx, def.AllowIrreversible); err != nil {
		return invalidf("allow_irreversible: %v", err)
	}
	if err := f.checkNames(ctx, def.Packs); err != nil {
		return invalidf("packs: %v", err)
	}
	return nil
}

// openCase opens a case, for the assistant and for a person's token.
func (f *authorFacade) openCase(ctx context.Context, spec OpenCaseSpec) (any, error) {
	if err := f.checkNames(ctx, spec.Interface.Effects); err != nil {
		return nil, invalidf("interface.effects: %v", err)
	}
	c, err := f.api.OpenCase(ctx, f.tenant, f.actor, spec)
	if err != nil {
		return nil, err
	}
	return writeView(c), nil
}

// reviseCriteria replaces a case's criteria and, when given, its interface.
func (f *authorFacade) reviseCriteria(ctx context.Context, caseID string, criteria []string, iface *Interface, key string) (any, error) {
	if iface != nil {
		if err := f.checkNames(ctx, iface.Effects); err != nil {
			return nil, invalidf("interface.effects: %v", err)
		}
	}
	c, err := f.api.ReviseCriteria(ctx, f.tenant, f.actor, caseID, criteria, iface, key)
	if err != nil {
		return nil, err
	}
	return writeView(c), nil
}

// CheckWorkflow is what a proposal would refuse about a draft before any
// scenario runs: its shape, its script, its packs and its agents.
func (f *authorFacade) CheckWorkflow(ctx context.Context, id string, draft json.RawMessage) (any, error) {
	c, err := f.confirmedCase(ctx, id)
	if err != nil {
		return nil, err
	}
	r, err := f.resolve(ctx, c, draft)
	if err != nil {
		if isProblem(err) {
			return map[string]any{"ok": false, "problems": []any{clipText(err.Error(), 1000)}, "agents": map[string]any{}}, nil
		}
		return nil, err
	}
	pins := make(map[string]any, len(r.pins))
	for n, v := range r.pins {
		pins[n] = v
	}
	return map[string]any{"ok": true, "problems": []any{}, "agents": pins}, nil
}

// Simulate runs the case's scenarios (or the named ones) against a draft, in
// this process, with the draft's agents pinned as a proposal would pin them.
// It is not StartSimulation: that is a queued job a person's tooling shares
// with the tenant's limit, and an assistant's loop must not wait behind it or
// eat it.
func (f *authorFacade) Simulate(ctx context.Context, id string, draft json.RawMessage, names []string, runs int) (any, error) {
	c, err := f.confirmedCase(ctx, id)
	if err != nil {
		return nil, err
	}
	var picked []*scenario.Scenario
	if len(names) == 0 {
		for _, s := range c.Scenarios {
			picked = append(picked, s.Scenario)
		}
	}
	for _, n := range names {
		i := slices.IndexFunc(c.Scenarios, func(s CaseScenario) bool { return s.Scenario.Name == n })
		if i < 0 {
			return nil, invalidf("the case has no scenario %q", n)
		}
		picked = append(picked, c.Scenarios[i].Scenario)
	}
	if len(picked) == 0 {
		return nil, invalidf("case %s has no scenarios yet; the other writer adds them", c.ID)
	}
	if len(picked) > maxSimulateScenarios {
		return nil, invalidf("the case has %d scenarios, over the %d one call runs; name a subset", len(picked), maxSimulateScenarios)
	}
	r, err := f.resolve(ctx, c, draft)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, authorDeadline)
	defer cancel()
	o := withSimDefaults(f.e.opts)
	results := make([]any, 0, len(picked))
	passed, failed := 0, 0
	timedOut := false
	for _, sc := range picked {
		if ctx.Err() != nil {
			timedOut = true
			break
		}
		rep, err := Simulate(ctx, *o, SimulationInput{Scenario: sc, Definition: r.def, Agents: r.agents, Policy: r.policy, Runs: runs})
		entry := map[string]any{"name": sc.Name}
		switch {
		case err != nil && ctx.Err() != nil:
			timedOut = true
		case err != nil:
			entry["passed"], entry["detail"] = false, clipText(err.Error(), maxDetailBytes)
		case rep.Summary.Passed != rep.Summary.Runs:
			entry["passed"], entry["detail"] = false, clipText(failureOf(rep), maxDetailBytes)
		default:
			entry["passed"] = true
		}
		if timedOut {
			break
		}
		if entry["passed"] == true {
			passed++
		} else {
			failed++
		}
		results = append(results, entry)
	}
	return map[string]any{"ran": passed + failed, "passed": passed, "failed": failed, "timed_out": timedOut, "results": results}, nil
}

// Coverage is the engine's full check, run now against a draft: what the
// proposal's own check will find, so that the author fixes it before proposing.
// It has its own deadline, below the caller's, so that a slow check returns the
// part it did with timed_out set instead of taking the phase with it.
func (f *authorFacade) Coverage(ctx context.Context, id string, draft json.RawMessage) (any, error) {
	c, err := f.confirmedCase(ctx, id)
	if err != nil {
		return nil, err
	}
	if len(c.Scenarios) == 0 {
		return nil, invalidf("case %s has no scenarios yet; the other writer adds them", c.ID)
	}
	r, err := f.resolve(ctx, c, draft)
	if err != nil {
		return nil, err
	}
	scs := make([]*scenario.Scenario, len(c.Scenarios))
	for i, s := range c.Scenarios {
		scs[i] = s.Scenario
	}
	crit := make([]Criterion, len(c.Criteria))
	for i, k := range c.Criteria {
		crit[i] = Criterion{ID: k.ID, Text: k.Text}
	}
	deadline := authorDeadline
	if dl, ok := ctx.Deadline(); ok {
		// Below the caller's, or the caller's expiry would be an error and
		// not the partial answer this promises.
		deadline = min(deadline, max(time.Until(dl)-5*time.Second, time.Millisecond))
	}
	pc, err := CheckProposal(ctx, *withSimDefaults(f.e.opts), CheckInput{
		Definition: r.def, Agents: r.agents, Policy: r.policy, Scenarios: scs, Criteria: crit, Deadline: deadline,
	})
	if err != nil {
		if isProblem(err) {
			return map[string]any{"status": CheckBlocked, "blockers": []any{clipText(err.Error(), 1000)}, "timed_out": false}, nil
		}
		return nil, err
	}
	var killed, survived, invalid int
	for _, m := range pc.Mutants {
		switch m.Outcome {
		case MutantKilled:
			killed++
		case MutantSurvived:
			survived++
		case MutantInvalid:
			invalid++
		}
	}
	covered := make([]any, 0, len(pc.Criteria))
	for _, k := range pc.Criteria {
		covered = append(covered, map[string]any{"id": k.ID, "covered": k.Covered})
	}
	return map[string]any{
		"status": pc.Status, "blockers": clipAll(pc.Blockers, maxResultBlocker, maxDetailBytes),
		"criteria":    covered,
		"obligations": len(pc.Obligations),
		"mutants":     map[string]any{"killed": killed, "survived": survived, "invalid": invalid, "capped": pc.Capped},
		"timed_out":   pc.TimedOut,
	}, nil
}

// Propose stores the draft as the next revision and queues the engine's check.
// The answer is a receipt: the verdict comes later, as the authoring.checked
// signal and in caseInfo.
func (f *authorFacade) Propose(ctx context.Context, id string, draft json.RawMessage, key string) (any, error) {
	c, err := f.caseOf(ctx, id)
	if err != nil {
		return nil, err
	}
	if def, err := f.e.parseDraft(draft); err == nil { // Propose says what is wrong with one that is not
		if err := f.checkDraftNames(ctx, def); err != nil {
			return nil, err
		}
	}
	p, err := f.api.Propose(ctx, f.tenant, f.actor, c.ID, draft, key)
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": p.ID, "revision": p.Revision, "status": p.Status}, nil
}

// SubmitScenarios appends scenarios to the case.
func (f *authorFacade) SubmitScenarios(ctx context.Context, id string, scs []*scenario.Scenario, key string) (any, error) {
	c, err := f.caseOf(ctx, id)
	if err != nil {
		return nil, err
	}
	for _, sc := range scs {
		var names []string
		for n := range sc.Functions {
			names = append(names, n)
		}
		if x := sc.Expect; x != nil {
			names = append(names, x.Never...)
			for _, w := range x.Calls {
				names = append(names, w.Call)
			}
			for _, w := range x.Effects {
				names = append(names, w.Call)
			}
		}
		if err := f.checkNames(ctx, names); err != nil {
			return nil, invalidf("scenario %s: %v", sc.Name, err)
		}
	}
	out, err := f.api.SubmitScenarios(ctx, f.tenant, f.actor, c.ID, scs, key)
	if err != nil {
		return nil, err
	}
	return map[string]any{"accepted": len(scs), "total": len(out.Scenarios)}, nil
}
