package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/mind-vm/goja"
	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

var updateAuthorGolden = flag.Bool("update-author-golden", false, "rewrite testdata/author_prompts.golden.txt from the current packs")

const authorGoldenPath = "testdata/author_prompts.golden.txt"

// packRig is a confirmed case with a workflow instance behind it: the author
// and the scenario writer are children of that instance, as the engine runs
// them, so the engine's own checks on a caller named agent:<id> have rows to
// read.
type packRig struct {
	*rig
	inst     Agent
	author   string // the author agent's id, which is its session
	writer   string
	kase     Case
	seq      int64
	scenario []*scenario.Scenario
}

// newPackRig has the classifier at version 1, the base workflow, and a case a
// person confirmed. scs are the scenarios the case holds, written by bob.
func newPackRig(t *testing.T, scs []*scenario.Scenario, mod ...func(*Options)) *packRig {
	t.Helper()
	r := newRig(t, func(o *Options) {
		o.Authoring = &Authoring{Packs: []string{"markdown"}}
		for _, m := range mod {
			m(o)
		}
	})
	ctx := context.Background()
	if _, err := r.eng.PutDefinition(ctx, r.tenant.ID, Definition{ID: "klassifizieren", Model: "m", Description: "Classifies a number", OutputSchema: json.RawMessage(classifierSchema)}); err != nil {
		t.Fatal(err)
	}
	r.defineWF("wf", baseCode, func(d *Definition) {
		d.Agents = map[string]int{"klassifizieren": 1}
		d.WatchCount = 7
		d.Triggers = Triggers{Cron: []CronTrigger{{Name: "nightly", Schedule: "30 3 * * *", Input: json.RawMessage(`{"n":1}`)}}}
	})
	owner := r.defineWF("autorenlauf", `return 1;`)
	inst := r.startInstance(owner.ID, `null`)
	authorDef := r.defineAgent("autor", "m", PackAuthor)
	writerDef := r.defineAgent("szenarien", "m", PackAuthorScenarios)
	pr := &packRig{rig: r, inst: inst, author: r.childOf(inst, authorDef), writer: r.childOf(inst, writerDef)}
	pr.kase = r.confirmedCase()
	// Opened by the author agent, as the engine runs it: the instance owns the
	// case, which is what lets a call leave the case id out.
	if _, err := r.pool.Exec(ctx, `UPDATE authoring_cases SET owner_instance = $2 WHERE id = $1`, pr.kase.ID, inst.ID); err != nil {
		t.Fatal(err)
	}
	if len(scs) > 0 {
		c, err := r.eng.SubmitScenarios(ctx, r.tenant.ID, bobActor, pr.kase.ID, scs, "")
		if err != nil {
			t.Fatal(err)
		}
		pr.kase = c
	}
	return pr
}

// sandboxOf builds a pack the way the engine's loop does and puts a sandbox
// around it: with no policy, so that what is tested is the pack and the
// engine's own checks, not the gate that is tested elsewhere.
func (pr *packRig) sandboxOf(pack, session string) *sandbox.Sandbox {
	pr.t.Helper()
	packs, err := pr.eng.opts.Capabilities[pack].Build(agentloop.BuildContext{
		Ctx: context.Background(), Scope: agentloop.Scope{WorkspaceID: pr.tenant.ID}, SessionID: session,
	})
	if err != nil {
		pr.t.Fatal(err)
	}
	return sandbox.New(packs...)
}

// run executes a script as the step with the given Seq and returns state.out.
func (pr *packRig) run(sb *sandbox.Sandbox, session string, seq int64, code string) (map[string]any, error) {
	pr.t.Helper()
	sb.SetSession(sandbox.Session{ID: session, Seq: seq})
	_, ret, err := sb.ExecuteTurn(code, nil)
	if err != nil {
		return nil, err
	}
	var st map[string]any
	if err := json.Unmarshal(ret, &st); err != nil {
		pr.t.Fatalf("state %s: %v", ret, err)
	}
	return st, nil
}

func (pr *packRig) mustRun(sb *sandbox.Sandbox, session string, seq int64, code string) map[string]any {
	pr.t.Helper()
	st, err := pr.run(sb, session, seq, code)
	if err != nil {
		pr.t.Fatalf("script failed: %v\n%s", err, code)
	}
	return st
}

func draftJS(code string) string {
	b, _ := json.Marshal(map[string]any{"description": "d", "code": code, "agents": []string{"klassifizieren"}, "packs": []string{}})
	return string(b)
}

func (pr *packRig) checked(id string) Proposal {
	pr.t.Helper()
	if err := pr.eng.checkProposalJob(context.Background(), id, true); err != nil {
		pr.t.Fatal(err)
	}
	p, err := pr.eng.Proposal(context.Background(), pr.tenant.ID, rootActor, id)
	if err != nil {
		pr.t.Fatal(err)
	}
	return p
}

func buildPack(t *testing.T, e *Engine, name string) sandbox.Pack {
	t.Helper()
	packs, err := e.opts.Capabilities[name].Build(agentloop.BuildContext{Ctx: context.Background(), Scope: agentloop.Scope{WorkspaceID: "t"}, SessionID: "s"})
	if err != nil || len(packs) != 1 {
		t.Fatalf("build %s: %v, %d packs", name, err, len(packs))
	}
	return packs[0]
}

// --- what the gate sees of the functions -----------------------------------

func TestAuthorPacks_ClassesAndStances(t *testing.T) {
	r := newRig(t, func(o *Options) { o.Authoring = &Authoring{} })
	want := map[string]struct {
		class sandbox.Class
		sim   bool
	}{
		"author.catalog":         {sandbox.Read, false},
		"author.caseInfo":        {sandbox.Read, false},
		"author.checkWorkflow":   {sandbox.Read, false},
		"author.simulate":        {sandbox.Read, false},
		"author.coverage":        {sandbox.Read, false},
		"author.openCase":        {sandbox.Write, true},
		"author.reviseCriteria":  {sandbox.Write, true},
		"author.addCriteria":     {sandbox.Write, true},
		"author.proposeWorkflow": {sandbox.Write, true},

		"author.scenarios.catalog":         {sandbox.Read, false},
		"author.scenarios.caseBrief":       {sandbox.Read, false},
		"author.scenarios.checkScenario":   {sandbox.Compute, false},
		"author.scenarios.submitScenarios": {sandbox.Write, true},
	}
	seen := map[string]bool{}
	for _, name := range []string{PackAuthor, PackAuthorScenarios} {
		specs := buildPack(t, r.eng, name).Funcs
		if gaps := sandbox.SimulationGaps(specs); len(gaps) != 0 {
			t.Errorf("%s: simulation gaps: %v", name, gaps)
		}
		if gaps := sandbox.ShadowGaps(specs); len(gaps) != 0 {
			t.Errorf("%s: shadow gaps: %v", name, gaps)
		}
		for _, s := range specs {
			seen[s.Name] = true
			w, ok := want[s.Name]
			if !ok {
				t.Errorf("unexpected function %s", s.Name)
				continue
			}
			if s.Class != w.class {
				t.Errorf("%s is %s, want %s", s.Name, s.Class, w.class)
			}
			if (s.Simulate != nil) != w.sim {
				t.Errorf("%s: Simulate set = %v, want %v", s.Name, s.Simulate != nil, w.sim)
			}
			// Nothing in authoring reads production: a Shadow declaration
			// would let a shadow run reach the engine's tables for real.
			if s.Shadow != "" {
				t.Errorf("%s declares Shadow", s.Name)
			}
			if s.MaxResultBytes <= 0 {
				t.Errorf("%s has no MaxResultBytes", s.Name)
			}
			if s.Class == sandbox.Read && s.NoSimulation == "" {
				t.Errorf("%s: a read with no NoSimulation reason", s.Name)
			}
			if (s.Name == "author.caseInfo" || s.Name == "author.scenarios.caseBrief" || s.Name == "author.simulate" || s.Name == "author.coverage") != s.Untrusted {
				t.Errorf("%s: Untrusted = %v", s.Name, s.Untrusted)
			}
		}
	}
	for n := range want {
		if !seen[n] {
			t.Errorf("%s is not bound", n)
		}
	}
}

// Every function the packs bind reaches the script through the gate: the
// check TestEveryPackFunctionIsGated makes in ext, over these two packs.
func TestAuthorPacks_EveryFunctionIsGated(t *testing.T) {
	r := newRig(t, func(o *Options) { o.Authoring = &Authoring{} })
	for _, name := range []string{PackAuthor, PackAuthorScenarios} {
		p := buildPack(t, r.eng, name)
		if p.Install != nil {
			t.Errorf("%s installs JS by hand; every function must be bound with Func", name)
		}
		sb := sandbox.New(p)
		bound := map[string]bool{}
		for _, s := range sb.Specs() {
			g := s.Global
			if g == "" {
				g = s.Name
			}
			bound[g] = true
		}
		for _, s := range p.Funcs {
			if !bound[s.Global] {
				t.Errorf("%s: global %q is not bound", s.Name, s.Global)
			}
		}
	}
}

func TestAuthorPacks_NoSecondPenAndNoWorkflowHoldsThem(t *testing.T) {
	r := newRig(t, func(o *Options) { o.Authoring = &Authoring{} })
	ctx, tid := context.Background(), r.tenant.ID
	_, err := r.eng.PutDefinition(ctx, tid, Definition{ID: "both", Model: "m", Packs: []string{PackAuthor, PackAuthorScenarios}})
	if !errors.Is(err, ErrInvalidDefinition) || !strings.Contains(err.Error(), "must not see code") {
		t.Errorf("both packs: %v", err)
	}
	for _, pack := range []string{PackAuthor, PackAuthorScenarios} {
		_, err := r.eng.PutDefinition(ctx, tid, Definition{ID: "wf-" + pack, Kind: KindWorkflow, Code: `return 1;`, Packs: []string{pack}})
		if !errors.Is(err, ErrInvalidDefinition) || !strings.Contains(err.Error(), "authoring pack") {
			t.Errorf("a workflow with %s: %v", pack, err)
		}
		if _, err := r.eng.PutDefinition(ctx, tid, Definition{ID: "ag-" + pack, Model: "m", Packs: []string{pack}}); err != nil {
			t.Errorf("an agent with %s: %v", pack, err)
		}
	}
	// A draft is held to the same rule, wherever it is simulated.
	sc := okAgentScenario(t, "both", "autor")
	_, err = Simulate(ctx, r.eng.opts, SimulationInput{Scenario: sc, Definition: Definition{ID: "autor", Kind: KindAgent, Model: "m", Packs: []string{PackAuthor, PackAuthorScenarios}}})
	if !errors.Is(err, ErrInvalidDefinition) {
		t.Errorf("simulating both packs: %v", err)
	}
}

func okAgentScenario(t *testing.T, name, agent string) *scenario.Scenario {
	t.Helper()
	sc, err := scenario.Parse([]byte("name: " + name + "\nagent: " + agent + "\ninput: go\nllm:\n  - script: answer(\"ok\")\nexpect:\n  status: completed\n"))
	if err != nil {
		t.Fatal(err)
	}
	return sc
}

func TestAuthorPacks_UnknownWithoutAuthoringAndReservedNames(t *testing.T) {
	r := newRig(t, nil)
	_, err := Simulate(context.Background(), r.eng.opts, SimulationInput{
		Scenario: okAgentScenario(t, "x", "autor"), Definition: Definition{ID: "autor", Kind: KindAgent, Model: "m", Packs: []string{PackAuthor}},
	})
	if !errors.Is(err, ErrUnknownPack) {
		t.Errorf("author with Authoring nil: %v", err)
	}
	pool, srv := newRigParts(t)
	for _, name := range []string{PackAuthor, PackAuthorScenarios} {
		for _, auth := range []*Authoring{nil, {}} {
			_, err := New(Options{Pool: pool, Authoring: auth, Capabilities: map[string]agentloop.Capability{name: {Name: name}}})
			if err == nil || !strings.Contains(err.Error(), "engine's own pack name") {
				t.Errorf("a host capability %q (authoring %v): %v", name, auth != nil, err)
			}
		}
	}
	_ = srv
	for _, packs := range [][]string{{PackAuthor}, {PackAuthorScenarios}} {
		if _, err := New(Options{Pool: pool, Authoring: &Authoring{Packs: packs}}); err == nil {
			t.Errorf("Authoring.Packs %v accepted", packs)
		}
	}
}

// --- the assistant is never more than it was given -------------------------

func TestAuthorActor_NeverAdmin(t *testing.T) {
	a := assistantActor("abc")
	if a.Admin {
		t.Fatal("the assistant's actor is Admin")
	}
	if a.Name != "agent:abc" {
		t.Errorf("name = %q", a.Name)
	}
	got := slices.Clone(a.Roles)
	sort.Strings(got)
	if !reflect.DeepEqual(got, []string{AuthorRole, simulatorRole}) {
		t.Errorf("roles = %v, want exactly simulator and author", got)
	}
	// And no code path builds one: the files that hold the handlers never
	// say Admin outside a comment.
	for _, f := range []string{"authorpack.go", "authorcatalog.go"} {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(src), "\n") {
			code, _, _ := strings.Cut(line, "//")
			if strings.Contains(code, "Admin") {
				t.Errorf("%s:%d mentions Admin: %s", f, i+1, strings.TrimSpace(line))
			}
		}
	}
}

func TestAuthorFacade_CannotPublishConfirmOrRunShadow(t *testing.T) {
	forbidden := regexp.MustCompile(`(?i)publish|confirm|decline|close|shadow|replay|admin|principal|migrate|kill`)
	check := func(what string, names []string) {
		t.Helper()
		for _, n := range names {
			if forbidden.MatchString(n) {
				t.Errorf("%s has %s", what, n)
			}
		}
	}
	var facade []string
	ft := reflect.TypeOf(&authorFacade{})
	for i := 0; i < ft.NumMethod(); i++ {
		facade = append(facade, ft.Method(i).Name)
	}
	check("the facade", facade)
	wantFacade := []string{"Brief", "CaseInfo", "Catalog", "CheckWorkflow", "Coverage", "Propose", "Simulate", "SubmitScenarios"}
	if !reflect.DeepEqual(facade, wantFacade) {
		t.Errorf("facade methods = %v, want %v", facade, wantFacade)
	}
	var api []string
	at := reflect.TypeOf((*authoringAPI)(nil)).Elem()
	for i := 0; i < at.NumMethod(); i++ {
		api = append(api, at.Method(i).Name)
	}
	check("the engine API the facade holds", api)
	wantAPI := []string{"AddCriteria", "Case", "CaseDiagram", "EditDiagram", "OpenCase", "Propose", "ProposeDiagramDraft", "ReviseCriteria", "SubmitScenarios", "WithdrawScenarios"}
	if !reflect.DeepEqual(api, wantAPI) {
		t.Errorf("api methods = %v, want %v", api, wantAPI)
	}
	// What the files call on the engine, by name: nothing past the list.
	call := regexp.MustCompile(`\.(PublishProposal|ConfirmCriteria|DeclineProposal|CloseCase|Start[A-Z]\w*|Replay\w*|Shadow\w*|Kill\w*|Migrate\w*)\(`)
	for _, f := range []string{"authorpack.go", "authorcatalog.go"} {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if m := call.FindString(string(src)); m != "" {
			t.Errorf("%s calls %s", f, m)
		}
	}
}

// --- the prompts and the catalog are the interface --------------------------

func authorGolden(t *testing.T) string {
	t.Helper()
	r := newRig(t, func(o *Options) { o.Authoring = &Authoring{} })
	var b strings.Builder
	for _, name := range []string{PackAuthor, PackAuthorScenarios} {
		p := buildPack(t, r.eng, name)
		b.WriteString("=== pack " + name + " ===\n" + p.Prompt + "\n\n--- functions (class, stance) ---\n")
		b.WriteString(strings.Join(packFuncStances(p.Funcs), "\n") + "\n\n")
	}
	b.WriteString("=== catalog (a fixed tenant) ===\n" + renderCatalog(catalogFixture()) + "\n")
	return b.String()
}

func catalogFixture() Catalog {
	return Catalog{
		Agents: []CatalogAgent{
			{Name: "klassifizieren", Version: 2, Description: "Classifies an invoice.\nSecond line is left out.", Schema: json.RawMessage(`{"type":"object","required":["kategorie","betrag"],"properties":{"kategorie":{"type":"string","enum":["miete","material"]},"betrag":{"type":"number"},"positionen":{"type":"array","items":{"type":"string"}},"notiz":{"type":"string"}}}`)},
			{Name: "zusammenfassen", Version: 1},
		},
		Packs:   []CatalogPack{{Name: "createInvoice", Prompt: "declare function createInvoice(customer: string, amount: number): { id: string };", Funcs: []string{"createInvoice: write"}}},
		Effects: []CatalogEffect{{Name: "notify", Class: "external", Prompt: "declare function notify(to: string, text: string): { id: string; status: \"queued\" };"}},
		Roles:   []string{"finance", "management"},
	}
}

func TestAuthorPrompts_Golden(t *testing.T) {
	got := authorGolden(t)
	if *updateAuthorGolden {
		if err := os.WriteFile(authorGoldenPath, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(authorGoldenPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal([]byte(got), want) {
		t.Errorf("what the assistant is shown changed; if on purpose, rerun with -update-author-golden and review the diff\n got: %s\nwant: %s", got, want)
	}
}

func TestAuthorPrompts_ScenarioWriterIsNeverToldOfCode(t *testing.T) {
	r := newRig(t, func(o *Options) { o.Authoring = &Authoring{} })
	p := buildPack(t, r.eng, PackAuthorScenarios)
	for _, bad := range []string{"Draft", "code", "proposeWorkflow", "coverage(", "simulate(", "checkWorkflow"} {
		if strings.Contains(p.Prompt, bad) {
			t.Errorf("the scenario writer's prompt mentions %q", bad)
		}
	}
}

func TestSchemaTS(t *testing.T) {
	for in, want := range map[string]string{
		``:                  `string`,
		`{"type":"string"}`: `string`,
		`{"type":"object","required":["a"],"properties":{"a":{"type":"integer"},"b":{"type":"array","items":{"type":"object","properties":{"x":{"type":"boolean"}}}}}}`: `{ a: number; b?: { x?: boolean }[] }`,
		`{"enum":["a",1]}`: `"a" | 1`,
		`{"type":"array","items":{"enum":["a","b"]}}`: `("a" | "b")[]`,
	} {
		if got := schemaTS(json.RawMessage(in)); got != want {
			t.Errorf("schemaTS(%s) = %s, want %s", in, got, want)
		}
	}
}

func TestAuthorCatalog_ReadsTheTenant(t *testing.T) {
	pr := newPackRig(t, nil, func(o *Options) {
		o.Authoring = &Authoring{Packs: []string{"markdown", "notify", "lookup"}}
		o.Effects = map[string]Effect{"notify": {
			Class: sandbox.External, Prompt: "declare function notify(to: string): {id: string};",
			Deliver: func(context.Context, Delivery) error { return nil },
		}}
		o.Capabilities = map[string]agentloop.Capability{"lookup": {Name: "lookup", Build: func(agentloop.BuildContext) ([]sandbox.Pack, error) {
			return []sandbox.Pack{{Name: "lookup", Prompt: "declare function lookup(id: string): any;", Funcs: []sandbox.FuncSpec{{
				Name: "lookup", Class: sandbox.Read, NoSimulation: "the registry is the world's own data",
				Handler: func(sandbox.Call) (any, error) { return nil, nil },
			}}}}, nil
		}}}
	})
	ctx, tid := context.Background(), pr.tenant.ID
	if _, _, err := pr.eng.CreatePrincipal(ctx, tid, "fiona", []string{"finance", "signaler", "simulator"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := pr.eng.CreatePrincipal(ctx, tid, "pat2", []string{PublisherRole, "management"}); err != nil {
		t.Fatal(err)
	}
	if _, err := pr.pool.Exec(ctx, `UPDATE tenants SET policy = $2::json WHERE id = $1`, tid, `{"approvers":[{"functions":["createInvoice"],"roles":["finance","compliance"]}]}`); err != nil {
		t.Fatal(err)
	}
	for _, who := range []struct{ pack, session string }{{PackAuthor, pr.author}, {PackAuthorScenarios, pr.writer}} {
		st := pr.mustRun(pr.sandboxOf(who.pack, who.session), who.session, 1, `state.out = catalog()`)
		text, _ := st["out"].(string)
		for _, want := range []string{
			`// klassifizieren@1: Classifies a number`,
			`declare function agent(name: "klassifizieren", input: any): { n: number };`,
			`pack "markdown"`, `pack "lookup" [lookup: read]`, `declare function lookup(id: string): any;`,
			`pack "notify" [external], an effect`, `declare function notify(to: string): {id: string};`,
			`Roles approve(role) may name: compliance, finance, management`,
			`declare function when(label: string, condition: boolean): boolean;`,
		} {
			if !strings.Contains(text, want) {
				t.Errorf("%s: catalog lacks %q\n%s", who.pack, want, text)
			}
		}
		// The engine's own roles and the assistants themselves are not for a
		// draft to name.
		for _, bad := range []string{"signaler", "simulator", "publisher", `"autor"`, `"szenarien"`, "author"} {
			if strings.Contains(text, bad) {
				t.Errorf("%s: catalog offers %q", who.pack, bad)
			}
		}
	}
}

// --- the functions ----------------------------------------------------------

func TestAuthorPack_CaseFlowAndOwnerResolution(t *testing.T) {
	pr := newPackRig(t, nil)
	ctx, tid := context.Background(), pr.tenant.ID
	sb := pr.sandboxOf(PackAuthor, pr.author)
	// The rig's own case is out of the way: no case yet.
	if _, err := pr.eng.CloseCase(ctx, tid, rootActor, pr.kase.ID); err != nil {
		t.Fatal(err)
	}

	// No case yet: the call says what to do.
	if _, err := pr.run(sb, pr.author, 1, `caseInfo()`); err == nil || !strings.Contains(err.Error(), "pass the case id") {
		t.Errorf("caseInfo with no case: %v", err)
	}
	st := pr.mustRun(sb, pr.author, 2, `state.out = openCase({definition: "wf", intent: "Invoices above 50 000 need the management", criteria: ["a", "b"], interface: {agents: ["klassifizieren"], stages: ["a"]}})`)
	out := st["out"].(map[string]any)
	if out["status"] != CaseCriteria || len(out["criteria"].([]any)) != 2 {
		t.Fatalf("openCase = %v", out)
	}
	c, err := pr.eng.Case(ctx, tid, rootActor, out["id"].(string))
	if err != nil {
		t.Fatal(err)
	}
	if c.OwnerInstance != pr.inst.ID || c.OpenedBy != agentActorPrefix+pr.author {
		t.Errorf("case owner %q opened by %q, want the instance %s and the author agent", c.OwnerInstance, c.OpenedBy, pr.inst.ID)
	}

	// With no id the one open case of this instance is meant.
	st = pr.mustRun(sb, pr.author, 3, `state.out = addCriteria(["c"])`)
	if got := st["out"].(map[string]any)["criteria"].([]any); len(got) != 3 {
		t.Errorf("addCriteria without an id: %v", got)
	}
	st = pr.mustRun(sb, pr.author, 4, `state.out = reviseCriteria(["only"], {stages: ["s"]})`)
	if got := st["out"].(map[string]any)["criteria"].([]any); len(got) != 1 {
		t.Errorf("reviseCriteria without an id: %v", got)
	}
	info := pr.mustRun(sb, pr.author, 5, `state.out = caseInfo()`)["out"].(map[string]any)
	if info["id"] != c.ID || info["base"].(map[string]any)["version"].(float64) != 1 {
		t.Errorf("caseInfo = %v", info)
	}
	if code, _ := info["base"].(map[string]any)["code"].(string); code != baseCode {
		t.Errorf("caseInfo's base code = %q", code)
	}

	// Two open cases are ambiguous; naming one is not.
	pr.mustRun(sb, pr.author, 6, `state.out = openCase({definition: "wf", intent: "another", criteria: ["x"]})`)
	if _, err := pr.run(sb, pr.author, 7, `addCriteria(["z"])`); err == nil || !strings.Contains(err.Error(), "pass the case id") {
		t.Errorf("two open cases: %v", err)
	}
	pr.mustRun(sb, pr.author, 8, `state.out = addCriteria("`+c.ID+`", ["z"])`)

	// A caller whose parent opened nothing finds nothing, and cannot reach a
	// case it was not told of by guessing: only the tenant's own ids exist.
	if _, err := pr.run(sb, pr.author, 9, `caseInfo("00000000-0000-0000-0000-000000000000")`); err == nil {
		t.Error("an unknown case id was found")
	}
}

func TestAuthorPack_WritesAreIdempotentOnTheCall(t *testing.T) {
	pr := newPackRig(t, fullSet(t))
	ctx := context.Background()
	sb := pr.sandboxOf(PackAuthor, pr.author)
	code := `state.out = proposeWorkflow("` + pr.kase.ID + `", ` + draftJS(checkCode) + `)`

	first := pr.mustRun(sb, pr.author, 40, code)["out"].(map[string]any)
	// The loop ran the script again for the same step: same Seq, same Index.
	again := pr.mustRun(sb, pr.author, 40, code)["out"].(map[string]any)
	if first["id"] != again["id"] || first["revision"].(float64) != 1 {
		t.Errorf("first %v, replay %v", first, again)
	}
	if n := pr.count(`SELECT count(*) FROM proposals`); n != 1 {
		t.Errorf("%d proposals after a replayed call, want 1", n)
	}
	// A different step is a different proposal.
	second := pr.mustRun(sb, pr.author, 41, code)["out"].(map[string]any)
	if second["id"] == first["id"] || second["revision"].(float64) != 2 {
		t.Errorf("a new step's proposal = %v", second)
	}
	p, err := pr.eng.Proposal(ctx, pr.tenant.ID, rootActor, first["id"].(string))
	if err != nil || p.ProposedBy != agentActorPrefix+pr.author || p.Status != ProposalChecking {
		t.Errorf("proposal %+v %v", p, err)
	}

	// The same for the criteria writes: a replayed add is one criterion.
	open := pr.mustRun(sb, pr.author, 50, `state.out = openCase({definition: "wf", intent: "i", criteria: ["a"]})`)["out"].(map[string]any)
	add := `state.out = addCriteria("` + open["id"].(string) + `", ["b"])`
	pr.mustRun(sb, pr.author, 51, add)
	got := pr.mustRun(sb, pr.author, 51, add)["out"].(map[string]any)
	if n := len(got["criteria"].([]any)); n != 2 {
		t.Errorf("a replayed addCriteria left %d criteria, want 2", n)
	}
	pr.mustRun(sb, pr.author, 50, `state.out = openCase({definition: "wf", intent: "i", criteria: ["a"]})`)
	if n := pr.count(`SELECT count(*) FROM authoring_cases WHERE opened_by = $1`, agentActorPrefix+pr.author); n != 1 {
		t.Errorf("%d cases after a replayed openCase, want 1", n)
	}
	// A step that was not saved has no identity, and a write without one
	// would be a write nobody can recognise twice.
	if _, err := pr.run(sb, pr.author, 0, code); err == nil || !strings.Contains(err.Error(), "not saved") {
		t.Errorf("a write with no step identity: %v", err)
	}
}

func TestAuthorPack_CodeComesAfterTheCriteriaAreConfirmed(t *testing.T) {
	pr := newPackRig(t, fullSet(t))
	open := pr.openCase(authorActor)
	if _, err := pr.pool.Exec(context.Background(), `UPDATE authoring_cases SET owner_instance = $2 WHERE id = $1`, open.ID, pr.inst.ID); err != nil {
		t.Fatal(err)
	}
	sb := pr.sandboxOf(PackAuthor, pr.author)
	for i, call := range []string{
		`checkWorkflow("` + open.ID + `", ` + draftJS(checkCode) + `)`,
		`simulate("` + open.ID + `", ` + draftJS(checkCode) + `)`,
		`coverage("` + open.ID + `", ` + draftJS(checkCode) + `)`,
		`proposeWorkflow("` + open.ID + `", ` + draftJS(checkCode) + `)`,
	} {
		_, err := pr.run(sb, pr.author, int64(i+1), `state.out = `+call)
		if err == nil || !strings.Contains(err.Error(), "not confirmed yet") {
			t.Errorf("%s before the confirmation: %v", call[:strings.Index(call, "(")], err)
		}
	}
	if n := pr.count(`SELECT count(*) FROM proposals`); n != 0 {
		t.Errorf("%d proposals stored before the confirmation", n)
	}
	wsb := pr.sandboxOf(PackAuthorScenarios, pr.writer)
	_, err := pr.run(wsb, pr.writer, 10, `submitScenarios("`+open.ID+`", [{name: "x", workflow: "wf", input: {n: 1}, expect: {status: "completed"}}])`)
	if err == nil || !strings.Contains(err.Error(), "not confirmed yet") {
		t.Errorf("submitScenarios before the confirmation: %v", err)
	}
}

func TestAuthorPack_CheckWorkflowFindsWhatAProposalWouldRefuse(t *testing.T) {
	pr := newPackRig(t, fullSet(t))
	sb := pr.sandboxOf(PackAuthor, pr.author)
	ok := pr.mustRun(sb, pr.author, 1, `state.out = checkWorkflow(`+draftJS(checkCode)+`)`)["out"].(map[string]any)
	if ok["ok"] != true || ok["agents"].(map[string]any)["klassifizieren"].(float64) != 1 {
		t.Errorf("a good draft: %v", ok)
	}
	for what, js := range map[string]string{
		"an unknown agent":              `{description: "d", code: ` + jsString(checkCode) + `, agents: ["nobody"], packs: []}`,
		"a pack not on the host's list": `{description: "d", code: ` + jsString(checkCode) + `, agents: ["klassifizieren"], packs: ["fetch"]}`,
		"a broken script":               `{description: "d", code: "if (x) {", agents: [], packs: []}`,
		"an unknown field":              `{description: "d", code: ` + jsString(checkCode) + `, agents: [], packs: [], bogus: 1}`,
		"another definition":            `{id: "other", description: "d", code: ` + jsString(checkCode) + `, agents: ["klassifizieren"], packs: []}`,
		"the pen":                       `{description: "d", code: ` + jsString(checkCode) + `, agents: ["klassifizieren"], packs: ["author"]}`,
	} {
		got := pr.mustRun(sb, pr.author, 2, `state.out = checkWorkflow(`+js+`)`)["out"].(map[string]any)
		if got["ok"] != false || len(got["problems"].([]any)) == 0 {
			t.Errorf("%s: %v", what, got)
		}
	}
	// A kind other than workflow is the model's mistake and is said at once.
	if _, err := pr.run(sb, pr.author, 3, `checkWorkflow({kind: "agent", model: "m"})`); err == nil || !strings.Contains(err.Error(), "leave kind out") {
		t.Errorf("kind agent: %v", err)
	}
	if n := pr.count(`SELECT count(*) FROM proposals`); n != 0 {
		t.Errorf("checkWorkflow stored %d proposals", n)
	}
}

func jsString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestAuthorPack_SimulateIsBoundedAndCompact(t *testing.T) {
	scs := fullSet(t)
	for i := 0; i < 17; i++ {
		scs = append(scs, checkScenario(t, "extra"+itoa(i), 30+i, "gross"))
	}
	pr := newPackRig(t, scs)
	sb := pr.sandboxOf(PackAuthor, pr.author)
	specs := map[string]sandbox.FuncSpec{}
	for _, s := range sb.Specs() {
		specs[s.Name] = s
	}

	// The draft is the base with a threshold the scenarios were not written for.
	res := pr.mustRun(sb, pr.author, 1, `state.out = simulate(`+draftJS(checkCode)+`)`)["out"].(map[string]any)
	if res["ran"].(float64) != 20 || res["failed"].(float64) != 0 || res["timed_out"] != false {
		t.Fatalf("simulate = %v", res)
	}
	if b, _ := json.Marshal(res); len(b) > specs["author.simulate"].MaxResultBytes {
		t.Errorf("the result is %d bytes, over its %d", len(b), specs["author.simulate"].MaxResultBytes)
	}
	// Named scenarios and runs; a failing one says why, in few words.
	res = pr.mustRun(sb, pr.author, 2, `state.out = simulate(`+draftJS(strings.Replace(checkCode, "k.n > 10", "k.n > 7", 1))+`, ["grenze", "klein"], 3)`)["out"].(map[string]any)
	if res["ran"].(float64) != 2 || res["failed"].(float64) != 0 {
		// 10 > 7 sends "grenze" to gross: the scenario that fails.
		results := res["results"].([]any)
		var failing map[string]any
		for _, r := range results {
			if m := r.(map[string]any); m["passed"] == false {
				failing = m
			}
		}
		if failing == nil || failing["name"] != "grenze" || len(failing["detail"].(string)) > maxDetailBytes+3 {
			t.Errorf("failing result = %v", failing)
		}
	} else {
		t.Errorf("a draft with another threshold passed the boundary scenario: %v", res)
	}
	// Bounds.
	names := make([]string, 21)
	for i := range names {
		names[i] = "x"
	}
	nb, _ := json.Marshal(names)
	for what, call := range map[string]string{
		"more than 20 names": `simulate(` + draftJS(checkCode) + `, ` + string(nb) + `)`,
		"runs 4":             `simulate(` + draftJS(checkCode) + `, ["klein"], 4)`,
		"runs 0":             `simulate(` + draftJS(checkCode) + `, ["klein"], 0)`,
		"an unknown name":    `simulate(` + draftJS(checkCode) + `, ["nope"])`,
	} {
		if _, err := pr.run(sb, pr.author, 3, call); err == nil {
			t.Errorf("%s was accepted", what)
		}
	}
	// 22 scenarios in the case: all of them is over the bound, and the error
	// says to name a subset.
	pr2 := newPackRig(t, append(scs, checkScenario(t, "extra17", 60, "gross"), checkScenario(t, "extra18", 61, "gross")))
	if _, err := pr2.run(pr2.sandboxOf(PackAuthor, pr2.author), pr2.author, 1, `simulate(`+draftJS(checkCode)+`)`); err == nil || !strings.Contains(err.Error(), "name a subset") {
		t.Errorf("simulate over a case of 22 scenarios: %v", err)
	}
}

func TestAuthorPack_SimulateAndCoverageHaveADeadline(t *testing.T) {
	pr := newPackRig(t, fullSet(t))
	sb := pr.sandboxOf(PackAuthor, pr.author)
	old := authorDeadline
	authorDeadline = time.Nanosecond
	defer func() { authorDeadline = old }()
	res := pr.mustRun(sb, pr.author, 1, `state.out = coverage(`+draftJS(checkCode)+`)`)["out"].(map[string]any)
	if res["timed_out"] != true || res["status"] != CheckBlocked {
		t.Errorf("coverage past its deadline = %v", res)
	}
	res = pr.mustRun(sb, pr.author, 2, `state.out = simulate(`+draftJS(checkCode)+`)`)["out"].(map[string]any)
	if res["timed_out"] != true {
		t.Errorf("simulate past its deadline = %v", res)
	}
}

func TestAuthorPack_CoverageIsTheEnginesCheck(t *testing.T) {
	pr := newPackRig(t, fullSet(t))
	sb := pr.sandboxOf(PackAuthor, pr.author)
	res := pr.mustRun(sb, pr.author, 1, `state.out = coverage(`+draftJS(checkCode)+`)`)["out"].(map[string]any)
	if res["status"] != CheckReady || len(res["blockers"].([]any)) != 0 || res["timed_out"] != false {
		t.Errorf("coverage of a good draft = %v", res)
	}
	if m := res["mutants"].(map[string]any); m["survived"].(float64) != 0 || m["killed"].(float64) < 1 {
		t.Errorf("mutants = %v", m)
	}
	// Without the boundary scenario the engine says what is missing.
	thin := newPackRig(t, []*scenario.Scenario{checkScenario(t, "gross", 11, "gross", "K1"), checkScenario(t, "klein", 5, "klein")})
	res = thin.mustRun(thin.sandboxOf(PackAuthor, thin.author), thin.author, 1, `state.out = coverage(`+draftJS(checkCode)+`)`)["out"].(map[string]any)
	text, _ := json.Marshal(res["blockers"])
	if res["status"] != CheckBlocked || !strings.Contains(string(text), "K2") || !strings.Contains(string(text), "Grenze von 'groß'") {
		t.Errorf("coverage of a thin set = %v", res)
	}
}

func TestAuthorPack_CaseBriefHasNoCode(t *testing.T) {
	// A thin set, so that the check has something to find.
	thin := []*scenario.Scenario{checkScenario(t, "gross", 11, "gross", "K1"), checkScenario(t, "klein", 5, "klein")}
	pr := newPackRig(t, thin)
	ctx := context.Background()
	sb := pr.sandboxOf(PackAuthor, pr.author)
	prop := pr.mustRun(sb, pr.author, 1, `state.out = proposeWorkflow("`+pr.kase.ID+`", `+draftJS(checkCode)+`)`)["out"].(map[string]any)
	p := pr.checked(prop["id"].(string))
	if p.Status != ProposalBlocked {
		t.Fatalf("proposal is %s: %+v", p.Status, p.Check)
	}

	wsb := pr.sandboxOf(PackAuthorScenarios, pr.writer)
	brief := pr.mustRun(wsb, pr.writer, 1, `state.out = caseBrief()`)["out"].(map[string]any)
	// The brief is the case in the writer's own view: the id of the case
	// the engine found through the instance, not a guess.
	if brief["intent"] == "" || len(brief["criteria"].([]any)) != 2 || len(brief["scenarios"].([]any)) != 2 {
		t.Errorf("brief = %v", brief)
	}
	if brief["proposal"].(map[string]any)["status"] != ProposalBlocked {
		t.Errorf("proposal in the brief: %v", brief["proposal"])
	}
	gaps, _ := json.Marshal(brief["gaps"])
	for _, want := range []string{"criterion K2 has no passing scenario", "Grenze von 'groß'"} {
		if !strings.Contains(string(gaps), want) {
			t.Errorf("gaps lack %q: %s", want, gaps)
		}
	}
	text, _ := json.Marshal(brief)
	for _, secret := range []string{
		p.CodeHash, CodeHash(checkCode), "k.n", "klassifizieren\", {", "stage(", "input.n", "return {", checkCode[:20],
		"code", "diff", "line ", "\"line\"",
	} {
		if strings.Contains(string(text), secret) {
			t.Errorf("the scenario writer's brief contains %q:\n%s", secret, text)
		}
	}
	// The author's view has the code of the base version; the writer's has not.
	info := pr.mustRun(sb, pr.author, 2, `state.out = caseInfo()`)["out"].(map[string]any)
	if info["base"].(map[string]any)["code"] != baseCode {
		t.Errorf("the author's caseInfo lacks the base code")
	}
	if ps := info["proposals"].([]any); len(ps) != 1 || len(ps[0].(map[string]any)["blockers"].([]any)) == 0 {
		t.Errorf("caseInfo proposals = %v", info["proposals"])
	}
	_ = ctx
}

func TestAuthorPack_ScenarioWriterAndAuthorStayApart(t *testing.T) {
	pr := newPackRig(t, nil)
	wsb := pr.sandboxOf(PackAuthorScenarios, pr.writer)
	good := `{name: "gross", workflow: "wf", criteria: ["K1"], input: {n: 11}, agents: {klassifizieren: {returns: {n: 11}}}, expect: {status: "completed", output: {s: "gross"}}}`

	// checkScenario is pure and answers with the problem to fix.
	for what, js := range map[string]string{
		"a shadow scenario":  `{name: "s", workflow: "wf", input: 1, shadow: {}, expect: {status: "completed"}}`,
		"no expect":          `{name: "s", workflow: "wf", input: 1}`,
		"an unknown field":   `{name: "s", workflow: "wf", input: 1, bogus: 1, expect: {status: "completed"}}`,
		"a real model":       `{name: "s", workflow: "wf", input: 1, model: "real", expect: {status: "completed"}}`,
		"a bad criterion id": `{name: "s", workflow: "wf", input: 1, criteria: ["first"], expect: {status: "completed"}}`,
	} {
		res := pr.mustRun(wsb, pr.writer, 1, `state.out = checkScenario(`+js+`)`)["out"].(map[string]any)
		if res["ok"] != false || res["problem"] == "" {
			t.Errorf("%s: %v", what, res)
		}
	}
	if res := pr.mustRun(wsb, pr.writer, 2, `state.out = checkScenario(`+good+`)`)["out"].(map[string]any); res["ok"] != true || res["name"] != "gross" {
		t.Errorf("a good scenario: %v", res)
	}
	if n := pr.count(`SELECT count(*) FROM authoring_cases WHERE scenarios::text <> '[]'`); n != 0 {
		t.Errorf("checkScenario stored a scenario")
	}

	// Submitting stores it under the writer's name; the case rules apply (an
	// unknown criterion is refused here, where the case is known).
	if _, err := pr.run(wsb, pr.writer, 3, `submitScenarios([`+strings.Replace(good, `"K1"`, `"K9"`, 1)+`])`); err == nil || !strings.Contains(err.Error(), "K9") {
		t.Errorf("an unknown criterion: %v", err)
	}
	res := pr.mustRun(wsb, pr.writer, 4, `state.out = submitScenarios("`+pr.kase.ID+`", [`+good+`])`)["out"].(map[string]any)
	if res["accepted"].(float64) != 1 || res["total"].(float64) != 1 {
		t.Errorf("submitScenarios = %v", res)
	}
	c, err := pr.eng.Case(context.Background(), pr.tenant.ID, rootActor, pr.kase.ID)
	if err != nil || len(c.Scenarios) != 1 || c.Scenarios[0].By != agentActorPrefix+pr.writer {
		t.Fatalf("case scenarios %+v %v", c.Scenarios, err)
	}
	// YAML text is a scenario too, and a replay of the call adds nothing.
	yaml := jsString("name: klein\nworkflow: wf\ninput: { n: 5 }\nagents:\n  klassifizieren: { returns: { n: 5 } }\nexpect:\n  status: completed\n")
	pr.mustRun(wsb, pr.writer, 5, `state.out = submitScenarios([`+yaml+`])`)
	pr.mustRun(wsb, pr.writer, 5, `state.out = submitScenarios([`+yaml+`])`)
	if c, _ := pr.eng.Case(context.Background(), pr.tenant.ID, rootActor, pr.kase.ID); len(c.Scenarios) != 2 {
		t.Errorf("%d scenarios after a replayed submit, want 2", len(c.Scenarios))
	}

	// The author agent cannot write them, and the writer cannot propose, even
	// when each is handed the other's function: the engine looks at what the
	// calling agent's definition holds.
	other := pr.sandboxOf(PackAuthorScenarios, pr.author)
	if _, err := pr.run(other, pr.author, 6, `submitScenarios([`+strings.Replace(good, `"gross"`, `"x"`, 1)+`])`); !strings.Contains(errString(err), "does not write the scenarios") {
		t.Errorf("the author submits scenarios: %v", err)
	}
	otherAuthor := pr.sandboxOf(PackAuthor, pr.writer)
	if _, err := pr.run(otherAuthor, pr.writer, 7, `proposeWorkflow(`+draftJS(checkCode)+`)`); !strings.Contains(errString(err), "does not propose") {
		t.Errorf("the writer proposes: %v", err)
	}
	// The proposer cannot be a scenario's writer: the author agent that wrote
	// none may propose, a second agent of the same pack that wrote one may not.
	if p := pr.mustRun(pr.sandboxOf(PackAuthor, pr.author), pr.author, 8, `state.out = proposeWorkflow(`+draftJS(checkCode)+`)`)["out"].(map[string]any); p["status"] != ProposalChecking {
		t.Errorf("the author's proposal: %v", p)
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// --- a simulation of the assistant touches nothing --------------------------

func TestAuthorPack_ASimulatedRunWritesNothing(t *testing.T) {
	pr := newPackRig(t, fullSet(t))
	ctx := context.Background()
	tables := []string{"authoring_cases", "authoring_writes", "proposals", "agents", "events", "simulations"}
	counts := func() map[string]int {
		m := map[string]int{}
		for _, tbl := range tables {
			m[tbl] = pr.count(`SELECT count(*) FROM ` + tbl)
		}
		return m
	}
	before := counts()
	sc, err := scenario.Parse([]byte(`name: autor-sim
agent: autor
input: go
llm:
  - script: |
      const c = openCase({definition: "wf", intent: "i", criteria: ["a"]});
      addCriteria(c.id, ["b"]);
      reviseCriteria(c.id, ["a", "b", "c"]);
      const p = proposeWorkflow(c.id, {description: "d", code: "return 1;", agents: [], packs: []});
      let gap = "none";
      try { simulate(c.id, {description: "d", code: "return 1;", agents: [], packs: []}); } catch (e) { gap = e.message; }
      answer(c.id + " " + p.id + " " + gap);
expect:
  status: completed
  answer: { contains: "sim-case-1 sim-proposal-1" }
  allow_gaps: true
`))
	if err != nil {
		t.Fatal(err)
	}
	rep, err := Simulate(ctx, pr.eng.opts, SimulationInput{Scenario: sc, Definition: Definition{ID: "autor", Kind: KindAgent, Version: 1, Model: "m", Packs: []string{PackAuthor}}})
	if err != nil {
		t.Fatal(err)
	}
	res := rep.Runs[0]
	if res.Status != scenario.StatusCompleted || res.Expect == nil || !res.Expect.Passed {
		t.Fatalf("status %s failure %q checks %+v", res.Status, res.Failure, res.Expect)
	}
	// The read has no simulation: a scenario would have to answer it.
	if !strings.Contains(res.Answer, "not available") {
		t.Errorf("answer %q: simulate() should be a gap in a simulation", res.Answer)
	}
	if after := counts(); !reflect.DeepEqual(before, after) {
		t.Errorf("a simulated run changed the engine's rows: before %v after %v", before, after)
	}

	// The scenario writer's checkScenario is real in a simulation (pure), and
	// its write is answered by the pack and stores nothing.
	sc2, err := scenario.Parse([]byte(`name: writer-sim
agent: szenarien
input: go
llm:
  - script: |
      const r = checkScenario({name: "s", workflow: "wf", input: 1, expect: {status: "completed"}});
      const s = submitScenarios("any", [{name: "s", workflow: "wf", input: 1, expect: {status: "completed"}}]);
      answer(r.ok + " " + s.accepted);
expect:
  status: completed
  answer: { contains: "true 1" }
`))
	if err != nil {
		t.Fatal(err)
	}
	rep, err = Simulate(ctx, pr.eng.opts, SimulationInput{Scenario: sc2, Definition: Definition{ID: "szenarien", Kind: KindAgent, Version: 1, Model: "m", Packs: []string{PackAuthorScenarios}}})
	if err != nil {
		t.Fatal(err)
	}
	if res := rep.Runs[0]; res.Status != scenario.StatusCompleted || res.Expect == nil || !res.Expect.Passed {
		t.Fatalf("writer: status %s failure %q checks %+v", res.Status, res.Failure, res.Expect)
	}
	if after := counts(); !reflect.DeepEqual(before, after) {
		t.Errorf("the writer's simulated run changed the engine's rows: before %v after %v", before, after)
	}
}

// The loop, not a bare sandbox: an author agent started by the engine, its
// script run by a worker, the write keyed by the step the loop numbered.
func TestAuthorPack_TheLoopRunsTheAssistant(t *testing.T) {
	r := newRig(t, func(o *Options) { o.Authoring = &Authoring{} },
		fakellm.Script(`const c = openCase({definition: "wf", intent: "Invoices above 50 000 need the management", criteria: ["above 50 000 never without management"]});
state.id = c.id;
log(c.status);`),
		fakellm.Script(`answer(state.id + " " + caseInfo(state.id).status)`))
	ctx := context.Background()
	d, err := r.eng.PutDefinition(ctx, r.tenant.ID, Definition{ID: "autor", Model: "m", Packs: []string{PackAuthor}})
	if err != nil {
		t.Fatal(err)
	}
	r.run()
	ag := r.start(d.ID, "write it")
	r.waitStatus(ag.ID, StatusCompleted, wait)

	var key, by, status string
	if err := r.pool.QueryRow(ctx, `SELECT idem_key, opened_by, status FROM authoring_cases`).Scan(&key, &by, &status); err != nil {
		t.Fatal(err)
	}
	if by != agentActorPrefix+ag.ID || status != CaseCriteria || !strings.HasPrefix(key, "agent:"+ag.ID+":") || !strings.HasSuffix(key, ":0") {
		t.Errorf("case opened by %q with key %q (%s)", by, key, status)
	}
	// The second script read the case back by the id the first one got.
	var read bool
	for _, st := range r.steps(ag.ID) {
		read = read || strings.Contains(st.Content, " criteria")
	}
	if !read {
		t.Errorf("no step shows the case read back: %+v", r.steps(ag.ID))
	}
}

func TestAuthoring_ReviseWithoutAnInterfaceKeepsIt(t *testing.T) {
	r := newRig(t, nil)
	ctx, tid := context.Background(), r.tenant.ID
	c := r.openCase(authorActor)
	if len(c.Interface.Agents) == 0 {
		t.Fatal("the fixture case has no interface")
	}
	got, err := r.eng.ReviseCriteria(ctx, tid, authorActor, c.ID, []string{"reworded"}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Interface, c.Interface) || got.CriteriaHash == c.CriteriaHash {
		t.Errorf("interface %+v, want %+v kept; hash changed with the criteria: %v", got.Interface, c.Interface, got.CriteriaHash != c.CriteriaHash)
	}
	// An interface that is given replaces it, an empty one included.
	got, err = r.eng.ReviseCriteria(ctx, tid, authorActor, c.ID, []string{"again"}, &Interface{}, "")
	if err != nil || len(got.Interface.Agents) != 0 {
		t.Errorf("an explicit empty interface: %+v %v", got.Interface, err)
	}
}

func TestAuthorPack_ReviseThroughThePackKeepsTheInterface(t *testing.T) {
	pr := newPackRig(t, nil)
	ctx := context.Background()
	if _, err := pr.eng.CloseCase(ctx, pr.tenant.ID, rootActor, pr.kase.ID); err != nil {
		t.Fatal(err)
	}
	sb := pr.sandboxOf(PackAuthor, pr.author)
	pr.mustRun(sb, pr.author, 1, `state.out = openCase({definition: "wf", intent: "i", criteria: ["a"], interface: {agents: ["klassifizieren"], stages: ["s1"]}})`)
	pr.mustRun(sb, pr.author, 2, `state.out = reviseCriteria(["b", "c"])`)
	info := pr.mustRun(sb, pr.author, 3, `state.out = caseInfo()`)["out"].(map[string]any)
	if got, _ := json.Marshal(info["interface"]); !strings.Contains(string(got), `"klassifizieren"`) || !strings.Contains(string(got), `"s1"`) {
		t.Errorf("interface after a revise without one: %s", got)
	}
}

// The engine lets a case grow far past what a result may carry. A write that
// succeeded must still answer, and a case must stay readable.
func TestAuthorPack_AMaximumCaseStaysWritableAndReadable(t *testing.T) {
	pr := newPackRig(t, nil)
	ctx, tid := context.Background(), pr.tenant.ID
	if _, err := pr.eng.CloseCase(ctx, tid, rootActor, pr.kase.ID); err != nil {
		t.Fatal(err)
	}
	long := func(n int, ch string) string { return strings.Repeat(ch, n) }
	var crit []string
	for i := 0; i < 49; i++ {
		crit = append(crit, long(500, "c"))
	}
	names := func(tag string) []string {
		var out []string
		for i := 0; i < 100; i++ {
			out = append(out, tag+itoa(i)+long(90, "n"))
		}
		return out
	}
	iface := Interface{Input: json.RawMessage(`{"x":"` + long(15000, "i") + `"}`), Agents: names("a"), Signals: names("s"), Stages: names("t"), Roles: names("r"), Effects: names("e")}
	c, err := pr.eng.OpenCase(ctx, tid, Actor{Name: agentActorPrefix + pr.author, Roles: []string{AuthorRole}}, OpenCaseSpec{
		DefinitionID: "wf", Intent: long(4000, "w"), Criteria: crit, Interface: iface})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pr.pool.Exec(ctx, `UPDATE authoring_cases SET owner_instance = $2 WHERE id = $1`, c.ID, pr.inst.ID); err != nil {
		t.Fatal(err)
	}
	c, err = pr.eng.ConfirmCriteria(ctx, tid, publisherActor, c.ID, c.CriteriaHash)
	if err != nil {
		t.Fatal(err)
	}
	var scs []*scenario.Scenario
	for i := 0; i < 100; i++ {
		sc := checkScenario(t, "s"+itoa(i)+long(90, "z"), 11, "gross")
		sc.Criteria = []string{"K1", "K2", "K3", "K4", "K5"}
		scs = append(scs, sc)
	}
	if _, err := pr.eng.SubmitScenarios(ctx, tid, bobActor, c.ID, scs, ""); err != nil {
		t.Fatal(err)
	}

	sb := pr.sandboxOf(PackAuthor, pr.author)
	caps := map[string]int{}
	for _, sp := range sb.Specs() {
		caps[sp.Name] = sp.MaxResultBytes
	}
	// The last criterion fills the case to 50; a write on a full case answers
	// within its cap, and so would a revise or an open of the largest one.
	res := pr.mustRun(sb, pr.author, 1, `state.out = addCriteria(["one more"])`)
	if b, _ := json.Marshal(res["out"]); len(b) > caps["author.addCriteria"] {
		t.Errorf("a write answered with %d bytes, over %d", len(b), caps["author.addCriteria"])
	}
	full, err := pr.eng.Case(ctx, tid, rootActor, c.ID)
	if err != nil || len(full.Criteria) != 50 {
		t.Fatalf("case has %d criteria (%v)", len(full.Criteria), err)
	}
	if b, _ := json.Marshal(writeView(full)); len(b) > caps["author.reviseCriteria"] || len(b) > caps["author.openCase"] || len(b) > caps["author.addCriteria"] {
		t.Errorf("writeView of a full case is %d bytes", len(b))
	}
	info := pr.mustRun(sb, pr.author, 2, `state.out = caseInfo()`)["out"].(map[string]any)
	if b, _ := json.Marshal(info); len(b) > caps["author.caseInfo"] || info["truncated"] != true || info["left_out"] == nil {
		t.Errorf("caseInfo of a full case: %d bytes (cap %d), truncated %v", len(b), caps["author.caseInfo"], info["truncated"])
	}
	wsb := pr.sandboxOf(PackAuthorScenarios, pr.writer)
	wcaps := map[string]int{}
	for _, sp := range wsb.Specs() {
		wcaps[sp.Name] = sp.MaxResultBytes
	}
	brief := pr.mustRun(wsb, pr.writer, 3, `state.out = caseBrief()`)["out"].(map[string]any)
	if b, _ := json.Marshal(brief); len(b) > wcaps["author.scenarios.caseBrief"] || brief["truncated"] != true {
		t.Errorf("caseBrief of a full case: %d bytes (cap %d), truncated %v", len(b), wcaps["author.scenarios.caseBrief"], brief["truncated"])
	}
	if brief["hash"] == "" || brief["status"] != CaseConfirmed {
		t.Errorf("brief lost its core: %v", brief["status"])
	}
}

func TestAuthorPack_AnAgentReachesOnlyItsOwnCase(t *testing.T) {
	pr := newPackRig(t, fullSet(t))
	ctx := context.Background()
	// Another workflow instance's case, and a person's.
	other := pr.defineWF("other", `return 1;`)
	otherInst := pr.startInstance(other.ID, `null`)
	theirs := pr.openCase(authorActor)
	if _, err := pr.pool.Exec(ctx, `UPDATE authoring_cases SET owner_instance = $2 WHERE id = $1`, theirs.ID, otherInst.ID); err != nil {
		t.Fatal(err)
	}
	persons := pr.openCase(authorActor)

	asb, wsb := pr.sandboxOf(PackAuthor, pr.author), pr.sandboxOf(PackAuthorScenarios, pr.writer)
	for _, id := range []string{theirs.ID, persons.ID} {
		for _, call := range []string{`caseInfo("` + id + `")`, `addCriteria("` + id + `", ["x"])`, `reviseCriteria("` + id + `", ["x"])`} {
			if _, err := pr.run(asb, pr.author, 1, call); err == nil || !strings.Contains(err.Error(), "not your case") {
				t.Errorf("author %s: %v", call, err)
			}
		}
		for _, call := range []string{`caseBrief("` + id + `")`, `submitScenarios("` + id + `", [{name: "q", workflow: "wf", input: 1, expect: {status: "completed"}}])`} {
			if _, err := pr.run(wsb, pr.writer, 1, call); err == nil || !strings.Contains(err.Error(), "not your case") {
				t.Errorf("writer %s: %v", call, err)
			}
		}
	}
	// Its own instance's case by id is fine for both.
	pr.mustRun(asb, pr.author, 2, `state.out = caseInfo("`+pr.kase.ID+`")`)
	pr.mustRun(wsb, pr.writer, 2, `state.out = caseBrief("`+pr.kase.ID+`")`)
	// An ownerless case the same actor opened is its own.
	mine := pr.mustRun(asb, pr.author, 3, `state.out = openCase({definition: "wf", intent: "i", criteria: ["a"]})`)["out"].(map[string]any)["id"].(string)
	if _, err := pr.pool.Exec(ctx, `UPDATE authoring_cases SET owner_instance = NULL WHERE id = $1`, mine); err != nil {
		t.Fatal(err)
	}
	pr.mustRun(asb, pr.author, 4, `state.out = addCriteria("`+mine+`", ["b"])`)
	// Not the writer's: someone else opened it.
	if _, err := pr.run(wsb, pr.writer, 5, `caseBrief("`+mine+`")`); err == nil || !strings.Contains(err.Error(), "not your case") {
		t.Errorf("writer reads an ownerless case another agent opened: %v", err)
	}
}

func TestAuthorPack_SimulatedReviseAndAddReuseTheLastCase(t *testing.T) {
	r := newRig(t, func(o *Options) { o.Authoring = &Authoring{} })
	sc, err := scenario.Parse([]byte(`name: reuse
agent: autor
input: go
llm:
  - script: |
      const a = openCase({definition: "wf", intent: "i", criteria: ["a"]});
      const b = addCriteria(["b"]);
      const c = reviseCriteria(["x", "y"]);
      const d = openCase({definition: "wf", intent: "j", criteria: ["a"]});
      const e = addCriteria(["z"]);
      answer([a.id, b.id, c.id, d.id, e.id].join(","));
expect:
  status: completed
  answer: { contains: "sim-case-1,sim-case-1,sim-case-1,sim-case-2,sim-case-2" }
`))
	if err != nil {
		t.Fatal(err)
	}
	rep, err := Simulate(context.Background(), r.eng.opts, SimulationInput{Scenario: sc, Definition: Definition{ID: "autor", Kind: KindAgent, Version: 1, Model: "m", Packs: []string{PackAuthor}}})
	if err != nil {
		t.Fatal(err)
	}
	if res := rep.Runs[0]; res.Status != scenario.StatusCompleted || res.Expect == nil || !res.Expect.Passed {
		t.Fatalf("status %s failure %q checks %+v", res.Status, res.Failure, res.Expect)
	}
}

// The scenarios in the prompt are ones the check takes: a model copies their
// shape.
func TestScenariosPromptExamples(t *testing.T) {
	parts := strings.Split(scenariosPrompt, "\n// { name: ")[1:]
	for i, workflow := range []string{"invoice", "requests"} {
		if len(parts) != 2 {
			t.Fatalf("%d examples", len(parts))
		}
		ex, _, _ := strings.Cut(parts[i], " } }\n// "+[]string{"The check also", "With it belong"}[i])
		v, err := goja.New().RunString("({ name: " + strings.ReplaceAll(ex, "\n//", "\n") + " } })")
		if err != nil {
			t.Fatalf("%s: %v", workflow, err)
		}
		sc, err := scenarioFrom(v.Export())
		if err != nil {
			t.Fatalf("%s: %v", workflow, err)
		}
		if err := checkScenarioShape(sc, workflow); err != nil {
			t.Errorf("%s: %v", workflow, err)
		}
	}
}

// A scenario that forbids send_mail holds for every draft if the engine calls
// it sendMail, so a spelling close to a real name is refused.
func TestFunctionNamesAreTheEngines(t *testing.T) {
	r := newRig(t, func(o *Options) {
		o.Authoring = &Authoring{Packs: []string{"sendMail"}}
		o.Effects = map[string]Effect{"sendMail": {Class: sandbox.Irreversible, Prompt: "declare function sendMail(to: string): void;",
			Deliver: func(context.Context, Delivery) error { return nil }}}
	})
	ctx := context.Background()
	author, err := r.eng.AuthorTools(r.tenant.ID, authorActor)
	if err != nil {
		t.Fatal(err)
	}
	spec := OpenCaseSpec{DefinitionID: "wf", Intent: "x", Criteria: []string{"nothing is sent"}, Interface: Interface{Effects: []string{"send_mail"}}}
	if _, err := author.OpenCase(ctx, spec, ""); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), `the engine calls it "sendMail"`) {
		t.Errorf("interface: %v", err)
	}
	spec.Interface.Effects = []string{"sendMail"}
	if _, err := author.OpenCase(ctx, spec, ""); err != nil {
		t.Fatal(err)
	}
	cases, err := r.eng.Cases(ctx, r.tenant.ID, publisherActor, "")
	if err != nil || len(cases) != 1 {
		t.Fatal(cases, err)
	}
	if _, err := r.eng.ConfirmCriteria(ctx, r.tenant.ID, publisherActor, cases[0].ID, cases[0].CriteriaHash); err != nil {
		t.Fatal(err)
	}
	submit := func(expect string) error {
		sc, err := scenario.Parse([]byte("name: x\nworkflow: wf\ninput: {}\nexpect: " + expect))
		if err != nil {
			t.Fatal(err)
		}
		_, err = author.SubmitScenarios(ctx, cases[0].ID, []*scenario.Scenario{sc}, "")
		return err
	}
	for _, bad := range []string{`{ never: [send_mail] }`, `{ never: [sendMail.sendMail] }`, `{ effects: [{ call: sendmail }] }`, `{ calls: [{ call: mail.send_mail }] }`} {
		if err := submit(bad); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), `the engine calls it "sendMail"`) {
			t.Errorf("%s: %v", bad, err)
		}
	}
	if err := submit(`{ never: [sendMail, deleteInvoice] }`); err != nil {
		t.Error(err)
	}
	draft := map[string]any{"code": "return 1;", "agents": []any{}, "packs": []any{"sendMail"}, "allow_irreversible": []any{"send_mail"}}
	out, err := author.CheckWorkflow(ctx, cases[0].ID, draft)
	if err != nil || out.(map[string]any)["ok"] != false || !strings.Contains(fmt.Sprint(out), `allow_irreversible: `) || !strings.Contains(fmt.Sprint(out), `the engine calls it "sendMail"`) {
		t.Errorf("checkWorkflow: %v %v", out, err)
	}
	if _, err := author.Propose(ctx, cases[0].ID, draft, ""); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), `the engine calls it "sendMail"`) {
		t.Errorf("propose: %v", err)
	}
	draft["allow_irreversible"] = []any{"sendMail"}
	if out, err := author.CheckWorkflow(ctx, cases[0].ID, draft); err != nil || out.(map[string]any)["ok"] != true {
		t.Errorf("the right name: %v %v", out, err)
	}
}
