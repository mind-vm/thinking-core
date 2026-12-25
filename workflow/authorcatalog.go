package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/pgstore"
)

// What the two assistant agents are shown of their functions. These are the
// whole interface: TypeScript declare lines because a model recognises the
// shape, and every sentence is a promise the handlers keep (a golden holds the
// text still; a test of each function holds the promise).

const authorPrompt = `// You write a workflow for a person to review. You cannot confirm criteria or publish: you propose, the engine checks your proposal itself, a person decides.
// Order: openCase (criteria first, no code) -> a person confirms the criteria -> another writer adds scenarios -> proposeWorkflow.
// Every function that takes a case id takes it first and optionally; leave it out and the case your workflow instance opened is used.
type Draft = {
  description: string;
  code: string;                  // the workflow script; catalog() lists its vocabulary
  agents: string[];              // agents the script calls with agent(), by name as catalog() lists them
  packs: string[];               // only packs catalog() lists
  allow_irreversible?: string[]; // irreversible functions the script may call without asking
  limits?: { max_calls_per_script?: number; max_children?: number; phase_timeout_seconds?: number };
};
type Criterion = { id: string; text: string; added_after_freeze?: boolean };
type CaseState = { id: string; status: "criteria" | "confirmed" | "closed"; hash: string; criteria: Criterion[] };
type Iface = { input?: any; agents?: string[]; signals?: string[]; stages?: string[]; roles?: string[]; effects?: string[]; edits?: string[] }; // edits: the fields of a review() the person may change

// What you may use: agents, packs with their classes, effects, roles and the workflow builtins, as declarations.
declare function catalog(): string;
// Starts a case for the workflow definition. criteria: what must hold, one sentence each; the engine numbers them K1, K2, ...
declare function openCase(spec: { definition: string; intent: string; criteria: string[]; interface?: Iface }): CaseState;
// Replaces the criteria while no person has confirmed them. After the confirmation they can only grow.
declare function reviseCriteria(criteria: string[], interface?: Iface): CaseState;
declare function reviseCriteria(caseId: string, criteria: string[], interface?: Iface): CaseState;
// Appends criteria. After the confirmation each is marked added_after_freeze: no person has looked at it.
declare function addCriteria(criteria: string[]): CaseState;
declare function addCriteria(caseId: string, criteria: string[]): CaseState;
// The case: criteria, scenarios (names and criteria), the base version's code and the engine's findings on your latest proposals.
declare function caseInfo(caseId?: string): { id: string; status: string; hash: string; intent: string; criteria: Criterion[]; interface: Iface; scenarios: { name: string; criteria: string[] }[]; base: { version: number; code?: string }; proposals: { id: string; revision: number; status: "checking" | "ready" | "blocked" | "published" | "declined" | "stale"; blockers: string[]; decline_reason?: string }[] };
// What a proposal would refuse before any scenario runs: the shape, the script, the packs, the agents. Needs confirmed criteria.
declare function checkWorkflow(draft: Draft): { ok: boolean; problems: string[]; agents: { [name: string]: number } };
declare function checkWorkflow(caseId: string, draft: Draft): { ok: boolean; problems: string[]; agents: { [name: string]: number } };
// Runs the case's scenarios (or the named ones; at most 20) against the draft here and now, runs times each (1 to 3). Needs confirmed criteria.
type SimResult = { ran: number; passed: number; failed: number; timed_out: boolean; results: { name: string; passed: boolean; detail?: string }[] };
declare function simulate(draft: Draft, scenarios?: string[], runs?: number): SimResult;
declare function simulate(caseId: string, draft: Draft, scenarios?: string[], runs?: number): SimResult;
// The engine's full check run now: scenarios, criteria, every stage and way out of a branch, every deliberate change of your code. timed_out is true when it stopped early.
type Coverage = { status: "ready" | "blocked"; blockers: string[]; criteria: { id: string; covered: boolean }[]; obligations: number; mutants: { killed: number; survived: number; invalid: number; capped: boolean }; timed_out: boolean };
declare function coverage(draft: Draft): Coverage;
declare function coverage(caseId: string, draft: Draft): Coverage;
// Stores the draft as the next revision and queues the engine's check. The verdict comes as the signal authoring.checked and in caseInfo.
// The scenarios must be another writer's; your own cannot judge your code.
declare function proposeWorkflow(draft: Draft): { id: string; revision: number; status: "checking" };
declare function proposeWorkflow(caseId: string, draft: Draft): { id: string; revision: number; status: "checking" };`

// authorPromptIn is authorPrompt for drafts in another language than
// JavaScript. The assistant's own scripts may be in a third one: only the
// code of the draft is meant.
func authorPromptIn(language string) string {
	if language == LanguageJavaScript {
		return authorPrompt
	}
	return authorPrompt + fmt.Sprintf(`
// Draft.code is written in %[1]s, not in the language of the script you write now: catalog() shows how. It is a string, so mind its escapes; in JavaScript use String.raw.
// If caseInfo().base.language is not %[1]s, your draft translates the base: keep its stages, labels, names and order.`, language)
}

const scenariosPrompt = `// You write the scenarios that judge a workflow you never see. You see the intent, the criteria and the names the workflow uses, and what the engine's check found missing.
// You cannot confirm criteria, propose or publish. Scenarios come after a person confirmed the criteria, and they are only added, never changed.
// Every function that takes a case id takes it first and optionally; leave it out and the case your workflow instance opened is used.
type Decision = "approve" | "deny" | "expire" | "withdraw" | { decision: "approve" | "deny"; role?: string; edits?: object };
type Scenario = {
  name: string;                  // unique in the case
  workflow: string;              // the case's definition
  criteria?: string[];           // ids of the criteria it is evidence for, "K1", "K2", ...
  input: any;                    // what the workflow is started with

  // What the world answers. Time is virtual: a wait of days takes no time.
  agents?: { [name: string]: { returns: any } | { error: string } | { sequence: ({ returns: any } | { error: string })[] } }; // every agent the way needs; sequence: one entry per call
  answers?: { approvals: { [call: string]: Decision | Decision[] } }; // key "approve:" and the role, or "review:" and the role if the person may change the draft: { "approve:finance": "deny" }. expire: nobody answers in time. withdraw: the question is taken back. A list has one answer per role if the question goes on to another, under the first role: { "approve:finance": ["expire", { decision: "approve", role: "lead" }] }. edits: only for review, the changed fields by the names in interface.edits
  signals?: { name: string; payload?: object; at?: string }[];  // at: how long after the start, "5d"; a signal that is not listed never comes
  functions?: { [name: string]: { returns: any } | { error: string } }; // only for functions that read the outside world; the others are simulated

  // What must hold. Everything given is checked, so give what the criteria say and no more.
  expect: {
    status?: "completed" | "failed" | "waiting";
    output?: any;                // a part of what the workflow returns; leave out what no criterion names
    approvals?: { call: string; roles?: string[] }[];  // exactly the approvals asked for, [{ call: "approve:finance" }]; [] for none
    effects?: { call: string; target?: string; contains?: string; count?: number }[]; // functions that changed something outside; target is the receiver of a mail, contains a text in one of the arguments; [] for none at all
    calls?: { call: string; contains?: string; count?: number }[]; // any function; without count at least once
    never?: string[];            // functions that must not be called
    stages?: string[];           // exactly the stages reached, in order; only if a criterion is about them
  };
};
// Functions have the name the engine knows, which catalog() gives with each. For example:
// { name: "over_limit_denied", workflow: "invoice", criteria: ["K2"], input: { text: "12500 EUR" },
//   agents: { classify: { returns: { customer: "Ada", amount: 12500 } } }, answers: { approvals: { "approve:finance": "deny" } },
//   expect: { status: "completed", approvals: [{ call: "approve:finance" }], never: ["createInvoice", "sendMail"] } }
// The check also runs wrong copies of the workflow: a limit off by one, a condition turned round, a yes without asking, a missing
// effect. So write a scenario at each limit itself, one for every answer a person can give, one where
// the person changes the draft if they may, and count what is sent. Where the draft is changed, expect the new text in what is
// sent, or nobody notices that the old one went out. Here the person may change text, and the answer goes to the sender:
// { name: "answer_changed", workflow: "requests", criteria: ["K1", "K3"], input: { from: "ada@example.org", text: "What does it cost?" },
//   agents: { read_request: { returns: { request: true, answer: "We will look." } } },
//   answers: { approvals: { "review:sales": { decision: "approve", edits: { text: "It costs 20 EUR." } } } },
//   expect: { status: "completed", output: { result: "answered" }, approvals: [{ call: "review:sales" }],
//     effects: [{ call: "createTask", contains: "ada@example.org", count: 1 }, { call: "sendMail", target: "ada@example.org", contains: "It costs 20 EUR.", count: 1 }] } }
// With it belong: the answer denied, nobody answers in time ("expire"), and a mail that is no request (never: ["createTask", "sendMail"]).
// Agents belong in agents only, never in calls, effects or never. Expect the exact words of a text only if a criterion names them,
// an agent of your scenario returns them or the person of your scenario writes them. Answer a function that reads in functions, or it has nothing to read.
type Criterion = { id: string; text: string; added_after_freeze?: boolean };

// What exists to write scenarios about: agents, effects, roles and the workflow builtins, as declarations.
declare function catalog(): string;
// The case: intent, criteria, the names the workflow uses (interface), the scenarios already there (names and criteria) and gaps, the labels of what the engine's latest check found no scenario for.
declare function caseBrief(caseId?: string): { id: string; status: string; hash: string; intent: string; criteria: Criterion[]; interface: { input?: any; agents: string[]; signals: string[]; stages: string[]; roles: string[]; effects: string[]; edits?: string[] }; scenarios: { name: string; criteria: string[] }[]; proposal?: { revision: number; status: string }; gaps: string[] };
// Checks one scenario's shape (an object, or its YAML text) without storing it; submitting also checks the workflow name, the criteria ids, the names of functions and that the name is new. ok is false with the problem to fix.
declare function checkScenario(s: Scenario | string): { ok: boolean; problem?: string; name?: string; criteria?: string[] };
// Appends scenarios, all or none. Each needs an expect that checks something, scripted models only, no shadow or replay.
declare function submitScenarios(scenarios: (Scenario | string)[]): { accepted: number; total: number };
declare function submitScenarios(caseId: string, scenarios: (Scenario | string)[]): { accepted: number; total: number };`

// maxCatalogBytes keeps catalog() a summary: a tenant with hundreds of agents
// would otherwise spend the assistant's context on names it does not need.
const maxCatalogBytes = 32 << 10

// reservedRoles are roles of the engine itself. They are not a role a
// workflow's approve() may name, so the catalog does not offer them.
var reservedRoles = []string{simulatorRole, ShadowRole, "signaler", ReplayRole, AuthorRole, PublisherRole, MCPContentsRole, MCPOpsRole}

const catalogBuiltins = `// The workflow vocabulary. There is no await; every call is synchronous.
declare function agent(name: string, input: any): any;       // runs a child agent and returns its answer; name must be in "agents"
declare function approve(role: string, data?: any, opts?: { ttl?: number } & Unanswered): boolean; // asks a person with that role; false for a no
// What happens to a question nobody answers: remind once before ttl, then ask the next role (or a list of them) with its own ttl, and how long the person may put it off (0: not at all).
type Unanswered = { remind?: number; then?: { role: string; ttl: number; remind?: number } | { role: string; ttl: number; remind?: number }[]; postpone?: number };
declare function review(role: string, data: object, opts?: { edit?: string[]; confirm?: string[]; ttl?: number } & Unanswered): { approved: boolean; data: any; edited: string[]; expired: boolean; withdrawn: boolean; reason: string }; // like approve, but the person may change the fields named in edit; go on with .data. confirm: fields, such as a mail address, a yes also confirms as receiver
declare function all(branches: (() => any)[], opts?: { timeout?: number }): any[];  // each branch is () => agent(name, input)
declare function race(branches: (() => any)[], opts?: { timeout?: number }): { index: number; value: any };
declare function signal(name: string, opts?: { timeout?: number }): any;  // waits for a message sent to this instance; null on timeout
declare function stage(name: string): void;                  // a named section; only as a top-level statement
declare function when(label: string, condition: boolean): boolean;  // wraps the test of every if, switch and ?:
declare function sleep(ms: number): void;
declare function ms(duration: string): number;               // ms("2d")
declare function continueAsNew(input: any): never;           // return continueAsNew(x)`

// CatalogAgent, CatalogPack and CatalogEffect are what a Catalog is made of.
type CatalogAgent struct {
	Name        string
	Version     int
	Description string
	Schema      json.RawMessage
}

type CatalogPack struct {
	Name   string
	Prompt string
	// Funcs are "name: class", in the order the pack binds them.
	Funcs []string
}

type CatalogEffect struct {
	Name   string
	Class  string
	Prompt string
}

// Catalog is what a tenant has that a proposed workflow may use. Prompts are
// the declarations its packs and effects have for JavaScript.
type Catalog struct {
	Agents  []CatalogAgent
	Packs   []CatalogPack
	Effects []CatalogEffect
	Roles   []string
}

// renderCatalog writes the catalog as declarations. It is what the assistant
// reads instead of the engine's documentation, so every line is one it can use
// as written.
func renderCatalog(d Catalog) string {
	var b strings.Builder
	b.WriteString("// Agents: agent(name, input) runs one and returns its answer. List the names you call in the draft's agents.\n")
	if len(d.Agents) == 0 {
		b.WriteString("// (this tenant has no agents yet)\n")
	}
	for _, a := range d.Agents {
		fmt.Fprintf(&b, "// %s@%d", a.Name, a.Version)
		if desc := strings.TrimSpace(strings.SplitN(a.Description, "\n", 2)[0]); desc != "" {
			b.WriteString(": " + clipText(desc, 200))
		}
		b.WriteString("\n")
		fmt.Fprintf(&b, "declare function agent(name: %q, input: any): %s;\n", a.Name, schemaTS(a.Schema))
	}
	b.WriteString("\n// Packs a draft may name in packs (each function's class in brackets):\n")
	if len(d.Packs) == 0 && len(d.Effects) == 0 {
		b.WriteString("// (none: the host allows a draft no pack)\n")
	}
	for _, p := range d.Packs {
		fmt.Fprintf(&b, "// pack %q [%s]\n", p.Name, strings.Join(p.Funcs, ", "))
		if p.Prompt != "" {
			b.WriteString(strings.TrimSpace(p.Prompt) + "\n")
		}
	}
	for _, e := range d.Effects {
		fmt.Fprintf(&b, "// pack %q [%s], an effect: delivered after the step commits, the script gets only a receipt\n", e.Name, e.Class)
		if e.Prompt != "" {
			b.WriteString(strings.TrimSpace(e.Prompt) + "\n")
		}
	}
	b.WriteString("\n")
	if len(d.Roles) > 0 {
		fmt.Fprintf(&b, "// Roles approve(role) may name: %s\n\n", strings.Join(d.Roles, ", "))
	} else {
		b.WriteString("// Roles approve(role) may name: none are configured yet; name the role the criteria call for\n\n")
	}
	b.WriteString(catalogBuiltins)
	return b.String()
}

// schemaTS is an agent's output schema as the TypeScript type its answer has.
// The schema is the documented subset (schema.go); an agent without one
// answers in text.
func schemaTS(raw json.RawMessage) string {
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return "string"
	}
	var n map[string]any
	if err := json.Unmarshal(raw, &n); err != nil {
		return "any"
	}
	return nodeTS(n)
}

func nodeTS(n map[string]any) string {
	if enum, ok := n["enum"].([]any); ok && len(enum) > 0 {
		parts := make([]string, 0, len(enum))
		for _, v := range enum {
			b, _ := json.Marshal(v)
			parts = append(parts, string(b))
		}
		return strings.Join(parts, " | ")
	}
	switch n["type"] {
	case "string":
		return "string"
	case "number", "integer":
		return "number"
	case "boolean":
		return "boolean"
	case "array":
		if it, ok := n["items"].(map[string]any); ok {
			t := nodeTS(it)
			if strings.Contains(t, " | ") && !strings.HasPrefix(t, "{") {
				t = "(" + t + ")"
			}
			return t + "[]"
		}
		return "any[]"
	case "object":
		props, _ := n["properties"].(map[string]any)
		if len(props) == 0 {
			return "{ [key: string]: any }"
		}
		required := map[string]bool{}
		if rs, ok := n["required"].([]any); ok {
			for _, r := range rs {
				if s, ok := r.(string); ok {
					required[s] = true
				}
			}
		}
		keys := make([]string, 0, len(props))
		for k := range props {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			sub, _ := props[k].(map[string]any)
			opt := "?"
			if required[k] {
				opt = ""
			}
			parts = append(parts, fmt.Sprintf("%s%s: %s", k, opt, nodeTS(sub)))
		}
		return "{ " + strings.Join(parts, "; ") + " }"
	}
	return "any"
}

// Catalog reads what the tenant has that a workflow may use and renders it.
// It builds only the packs the host listed for authoring: building a
// capability can have side effects (a browser starts), and the host agreed to
// those for exactly that list.
func (f *authorFacade) Catalog(ctx context.Context) (any, error) {
	d, err := f.catalogData(ctx)
	if err != nil {
		return nil, err
	}
	lang, err := languageOf(&f.e.opts, Definition{Language: f.e.authoringLanguage()})
	if err != nil {
		return nil, err
	}
	out := lang.Catalog(d)
	if len(out) > maxCatalogBytes {
		out = clipText(out, maxCatalogBytes) + "\n(the catalog is cut here; ask for less)"
	}
	return out, nil
}

func (f *authorFacade) catalogData(ctx context.Context) (Catalog, error) {
	var d Catalog
	rows, err := f.e.pool.Query(ctx,
		`SELECT DISTINCT ON (id) id, version, description, output_schema::text, packs
		 FROM definitions WHERE tenant_id = $1 AND kind = 'agent'
		 ORDER BY id, version DESC LIMIT 200`, f.tenant)
	if err != nil {
		return d, fmt.Errorf("workflow: list agents: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var a CatalogAgent
		var schema *string
		var packs []string
		if err := rows.Scan(&a.Name, &a.Version, &a.Description, &schema, &packs); err != nil {
			return d, err
		}
		// The assistants are agents of the tenant too, and a draft that called
		// one would start a second assistant from inside a workflow.
		if slices.Contains(packs, PackAuthor) || slices.Contains(packs, PackAuthorScenarios) {
			continue
		}
		if schema != nil {
			a.Schema = json.RawMessage(*schema)
		}
		d.Agents = append(d.Agents, a)
	}
	if err := rows.Err(); err != nil {
		return d, err
	}
	rows.Close()

	allowed := f.e.opts.Authoring.Packs
	caps := map[string]agentloop.Capability{}
	for _, c := range agentloop.DefaultCapabilities(nil, "") {
		caps[c.Name] = c
	}
	for name, c := range f.e.opts.Capabilities {
		if c.Name == "" {
			c.Name = name
		}
		caps[name] = c
	}
	for _, name := range allowed {
		if ef, ok := f.e.opts.Effects[name]; ok {
			d.Effects = append(d.Effects, CatalogEffect{Name: name, Class: ef.Class.String(), Prompt: ef.Prompt})
			continue
		}
		c, ok := caps[name]
		if !ok {
			continue
		}
		packs, err := c.Build(agentloop.BuildContext{Ctx: ctx, Scope: agentloop.Scope{WorkspaceID: f.tenant}, SessionID: f.session})
		if err != nil {
			return d, fmt.Errorf("workflow: build pack %s for the catalog: %w", name, err)
		}
		for _, p := range packs {
			cp := CatalogPack{Name: name, Prompt: p.Prompt}
			for _, fn := range p.Funcs {
				cp.Funcs = append(cp.Funcs, fn.Name+": "+fn.Class.String())
			}
			d.Packs = append(d.Packs, cp)
		}
	}

	roles, err := f.roles(ctx)
	if err != nil {
		return d, err
	}
	d.Roles = roles
	return d, nil
}

// roles are the roles a person in this tenant holds or the policy names: the
// ones an approve() can reach. The engine's own roles are left out, because
// naming one would route a question to a principal that cannot answer it.
func (f *authorFacade) roles(ctx context.Context) ([]string, error) {
	return tenantRoles(ctx, f.e.pool, f.tenant)
}

// tenantRoles is the one list of roles an approve() can reach, shared by the
// assistant's catalog and by diagram edits: an edit that adds an approval for
// a role nobody holds would route the question to no one.
func tenantRoles(ctx context.Context, q pgstore.Querier, tenant string) ([]string, error) {
	set := map[string]bool{}
	var policy string
	if err := q.QueryRow(ctx, `SELECT policy::text FROM tenants WHERE id = $1`, tenant).Scan(&policy); err != nil {
		return nil, fmt.Errorf("workflow: read policy: %w", err)
	}
	tp, err := parseTenantPolicy(json.RawMessage(policy))
	if err != nil {
		return nil, err
	}
	for _, r := range tp.Approvers {
		for _, role := range r.Roles {
			set[role] = true
		}
	}
	rows, err := q.Query(ctx, `SELECT DISTINCT unnest(roles) FROM principals WHERE tenant_id = $1`, tenant)
	if err != nil {
		return nil, fmt.Errorf("workflow: list roles: %w", err)
	}
	found, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("workflow: list roles: %w", err)
	}
	for _, role := range found {
		set[role] = true
	}
	out := []string{}
	for role := range set {
		if !slices.Contains(reservedRoles, role) && roleName.MatchString(role) {
			out = append(out, role)
		}
	}
	slices.Sort(out)
	return out, nil
}

// packFuncStances lists a pack's functions with class and stance, for the
// golden that documents what the assistant's functions are to the gate.
func packFuncStances(specs []sandbox.FuncSpec) []string {
	out := make([]string, 0, len(specs))
	for _, s := range specs {
		stance := "compute: real in a simulation"
		switch {
		case s.Simulate != nil:
			stance = "simulated"
		case s.NoSimulation != "":
			stance = "no simulation"
		}
		extra := ""
		if s.Untrusted {
			extra = ", untrusted"
		}
		out = append(out, fmt.Sprintf("%s (%s%s, max %d bytes): %s", s.Name, s.Class, extra, s.MaxResultBytes, stance))
	}
	return out
}
