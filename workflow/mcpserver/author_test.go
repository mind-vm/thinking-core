package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mind-vm/thinking-core/llm"
	"github.com/mind-vm/thinking-core/workflow"
	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
)

const baseCode = `const k = agent("klassifizieren", { n: input.n });
stage("a");
if (when("groß", k.n > 20)) return { s: "gross" };
stage("b");
return { s: "klein" };
`

// The draft changes the boundary the base code has at 20.
const draftCode = `const k = agent("klassifizieren", { n: input.n });
stage("a");
if (when("groß", k.n > 10)) return { s: "gross" };
stage("b");
return { s: "klein" };
`

const classifierSchema = `{"type":"object","required":["n"],"properties":{"n":{"type":"number"}}}`

// authorRig is an engine with authoring on and a worker that checks
// proposals and runs queued simulations, the way `serve` does beside a
// `workflow mcp` process. It has no model: nothing here talks to one.
func newAuthorRig(t *testing.T) *rig {
	t.Helper()
	srv := fakellm.New(t)
	client, err := llm.NewOpenAI(llm.Config{APIKey: "k", BaseURL: srv.URL, ChatModel: "m", MaxRetries: -1})
	if err != nil {
		t.Fatal(err)
	}
	r := newRigWith(t, func(o *workflow.Options) {
		o.LLM = client
		o.Workers = 2
		o.Authoring = &workflow.Authoring{Packs: []string{"markdown"}}
	})
	ctx := context.Background()
	if _, err := r.eng.PutDefinition(ctx, r.tenant.ID, workflow.Definition{ID: "klassifizieren", Model: "m", Description: "Classifies a number", OutputSchema: json.RawMessage(classifierSchema)}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.eng.PutDefinition(ctx, r.tenant.ID, workflow.Definition{ID: "wf", Kind: workflow.KindWorkflow, Code: baseCode, Agents: map[string]int{"klassifizieren": 1}}); err != nil {
		t.Fatal(err)
	}
	if err := r.eng.StartWorker(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := r.eng.StopAndCancel(ctx); err != nil {
			t.Errorf("stop engine: %v", err)
		}
	})
	return r
}

func scn(name string, n int, want string, criteria ...string) map[string]any {
	sc := map[string]any{
		"name": name, "workflow": "wf", "input": map[string]any{"n": n},
		"agents": map[string]any{"klassifizieren": map[string]any{"returns": map[string]any{"n": n}}},
		"expect": map[string]any{"status": "completed", "output": map[string]any{"s": want}},
	}
	if len(criteria) > 0 {
		sc["criteria"] = criteria
	}
	return sc
}

func ok(t *testing.T, text string, isErr bool) map[string]any {
	t.Helper()
	if isErr {
		t.Fatalf("unexpected tool error: %s", text)
	}
	var m map[string]any
	mustUnmarshal(t, text, &m)
	return m
}

func status(review map[string]any) any {
	p, _ := review["proposal"].(map[string]any)
	return p["status"]
}

func TestAuthoringEndToEndThroughMCP(t *testing.T) {
	r := newAuthorRig(t)
	ctx := context.Background()
	a := r.connect(r.principal("alice", workflow.AuthorRole, simulatorRole), TierRead, TierAuthor)
	bobToken := r.principal("bob", workflow.AuthorRole)
	b := r.connect(bobToken, TierScenarios)

	// A opens a case; the same key is the same case.
	open := map[string]any{"definition": "wf", "intent": "above 10 is large", "idempotency_key": "open-1",
		"criteria":  []string{"above 10 is large", "10 itself is small"},
		"interface": map[string]any{"agents": []string{"klassifizieren"}, "stages": []string{"a", "b"}}}
	text, isErr := call(t, a, "open_case", open)
	c1 := ok(t, text, isErr)
	id, hash := c1["id"].(string), c1["hash"].(string)
	text, isErr = call(t, a, "open_case", open)
	if again := ok(t, text, isErr); again["id"] != id {
		t.Errorf("a retried open made another case: %v vs %v", again["id"], id)
	}

	// Nothing is built before a person confirms; there is no tool for that.
	text, isErr = call(t, a, "check_workflow", map[string]any{"case_id": id, "draft": map[string]any{"code": draftCode}})
	if !isErr || !strings.Contains(text, "not confirmed") {
		t.Errorf("check before confirmation: %q error=%v", text, isErr)
	}
	if _, err := r.eng.ConfirmCriteria(ctx, r.tenant.ID, workflow.Actor{Name: "pat", Roles: []string{workflow.PublisherRole}}, id, hash); err != nil {
		t.Fatal(err)
	}

	// B reads the brief: criteria and interface, never the code.
	text, isErr = call(t, b, "case_brief", map[string]any{"case_id": id})
	brief := ok(t, text, isErr)
	for _, leak := range []string{`"code"`, `"code_hash"`, "base_code", "klassifizieren\", { n", "k.n > 20"} {
		if strings.Contains(text, leak) {
			t.Errorf("the scenario writer's brief contains %q:\n%s", leak, text)
		}
	}
	if brief["criteria"] == nil {
		t.Errorf("brief has no criteria: %s", text)
	}
	text, isErr = call(t, b, "check_scenario", map[string]any{"scenario": scn("gross", 11, "gross", "K1")})
	if m := ok(t, text, isErr); m["ok"] != true {
		t.Errorf("check_scenario: %s", text)
	}
	text, isErr = call(t, b, "check_scenario", map[string]any{"scenario": map[string]any{"name": "no-expect"}})
	if m := ok(t, text, isErr); m["ok"] != false {
		t.Errorf("a scenario without workflow passed: %s", text)
	}
	text, isErr = call(t, b, "submit_scenarios", map[string]any{"case_id": id, "idempotency_key": "scs-1",
		"scenarios": []any{scn("gross", 11, "gross", "K1"), scn("grenze", 10, "klein", "K2"), scn("klein", 5, "klein")}})
	if m := ok(t, text, isErr); m["total"] != float64(3) {
		t.Errorf("submit: %s", text)
	}

	// A runs the draft: simulate, coverage, propose.
	draft := map[string]any{"description": "boundary at 10", "code": draftCode, "agents": []string{"klassifizieren"}, "packs": []string{}}
	text, isErr = call(t, a, "check_workflow", map[string]any{"case_id": id, "draft": draft})
	if m := ok(t, text, isErr); m["ok"] != true {
		t.Fatalf("check_workflow: %s", text)
	}
	text, isErr = call(t, a, "simulate", map[string]any{"case_id": id, "draft": draft})
	if m := ok(t, text, isErr); m["ran"] != float64(3) || m["failed"] != float64(0) {
		t.Fatalf("simulate: %s", text)
	}
	text, isErr = call(t, a, "coverage", map[string]any{"case_id": id, "draft": draft})
	ok(t, text, isErr)
	propose := map[string]any{"case_id": id, "draft": draft, "idempotency_key": "prop-1"}
	text, isErr = call(t, a, "propose_workflow", propose)
	p1 := ok(t, text, isErr)
	text, isErr = call(t, a, "propose_workflow", propose)
	if p2 := ok(t, text, isErr); p2["id"] != p1["id"] {
		t.Errorf("a retried proposal made another one: %v vs %v", p2["id"], p1["id"])
	}
	var n int
	if err := r.pool.QueryRow(ctx, `SELECT count(*) FROM proposals WHERE case_id = $1`, id).Scan(&n); err != nil || n != 1 {
		t.Errorf("%d proposal rows after a retried propose (%v), want 1", n, err)
	}

	// The worker checks it; the case and the review both say ready.
	pid := p1["id"].(string)
	deadline := time.Now().Add(60 * time.Second)
	var review map[string]any
	for {
		text, isErr = call(t, a, "proposal_get", map[string]any{"id": pid})
		review = ok(t, text, isErr)
		if status(review) == workflow.ProposalReady || time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if status(review) != workflow.ProposalReady {
		t.Fatalf("proposal never became ready: %.600s", text)
	}
	if !strings.Contains(fmt.Sprint(review["diff"]), "k.n > 10") {
		t.Errorf("the review shows no diff: %s", text)
	}
	text, isErr = call(t, a, "case_info", map[string]any{"case_id": id})
	if info := ok(t, text, isErr); !strings.Contains(text, workflow.ProposalReady) {
		t.Errorf("case_info does not show ready: %v", info)
	}

	// A has no tool that publishes or confirms.
	for _, tl := range listTools(t, a) {
		for _, bad := range []string{"publish", "confirm", "decline", "close"} {
			if strings.Contains(tl.Name, bad) {
				t.Errorf("author session offers %s", tl.Name)
			}
		}
	}

	// B wrote the scenarios, so the engine refuses its proposal even in a
	// session where the tier would let it ask.
	bAuthor := r.connect(bobToken, TierAuthor)
	text, isErr = call(t, bAuthor, "propose_workflow", map[string]any{"case_id": id, "draft": draft, "idempotency_key": "prop-b"})
	if !isErr || !strings.Contains(text, "scenario") {
		t.Errorf("the scenario writer proposed: %q error=%v", text, isErr)
	}
	if _, err := r.tryConnect(bobToken, TierRead, TierScenarios); err == nil {
		t.Error("scenarios with read was accepted")
	}

	// The engine's own key prefixes are not a client's to send.
	for _, key := range []string{"agent:1:2:3", "authoring:x"} {
		text, isErr = call(t, a, "add_criteria", map[string]any{"case_id": id, "criteria": []string{"x"}, "idempotency_key": key})
		if !isErr || !strings.Contains(text, "reserved") {
			t.Errorf("key %q: %q error=%v", key, text, isErr)
		}
	}
}

// A model probe spends the tenant's money: it is not an MCP client's to start,
// and nothing is written when one asks.
func TestStartSimulationRefusesAModelProbe(t *testing.T) {
	r := newAuthorRig(t)
	a := r.connect(r.principal("alice", workflow.AuthorRole, simulatorRole), TierRead, TierAuthor)
	budget := int64(100000)
	// With a budget set, the engine would accept it: the refusal under test is
	// the tool's own.
	if err := r.eng.SetProbeBudget(context.Background(), r.tenant.ID, &budget); err != nil {
		t.Fatal(err)
	}
	sc := scn("probe", 11, "gross")
	sc["model"] = "real"
	sc["probe"] = map[string]any{"runs": 3}
	text, isErr := call(t, a, "start_simulation", map[string]any{"scenario": sc})
	if !isErr || !strings.Contains(text, "workflow simulate --probe") {
		t.Errorf("a probe through MCP: %q error=%v", text, isErr)
	}
	var n int
	if err := r.pool.QueryRow(context.Background(), `SELECT count(*) FROM simulations`).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d simulations stored (%v), want none", n, err)
	}
}

func TestStartSimulationThroughMCP(t *testing.T) {
	r := newAuthorRig(t)
	a := r.connect(r.principal("alice", workflow.AuthorRole, simulatorRole), TierRead, TierAuthor)

	text, isErr := call(t, a, "start_simulation", map[string]any{"scenario": scn("gross", 11, "gross")})
	q := ok(t, text, isErr)
	if q["status"] != "queued" || q["created_by"] != "alice" {
		t.Errorf("start_simulation: %s", text)
	}
	// An exported production case is evidence, not a scenario to queue.
	exported := scn("exported", 11, "gross")
	exported["case"] = map[string]any{"instance": "11111111-1111-1111-1111-111111111111", "exported_at": "2026-01-01T00:00:00Z"}
	text, isErr = call(t, a, "start_simulation", map[string]any{"scenario": exported})
	if !isErr || !strings.Contains(text, "exported from production") {
		t.Errorf("an exported case was queued: %q error=%v", text, isErr)
	}
	// Replay and shadow have their own doors.
	for key, want := range map[string]string{"replay": "POST /v1/replays", "shadow": "POST /v1/shadow-runs"} {
		sc := scn(key, 11, "gross")
		sc[key] = map[string]any{}
		if text, isErr = call(t, a, "start_simulation", map[string]any{"scenario": sc}); !isErr || !strings.Contains(text, want) {
			t.Errorf("%s scenario: %q error=%v, want a refusal naming %s", key, text, isErr, want)
		}
	}
	var n int
	if err := r.pool.QueryRow(context.Background(), `SELECT count(*) FROM simulations`).Scan(&n); err != nil || n != 1 {
		t.Errorf("%d simulations stored (%v), want only the plain one", n, err)
	}

	// Without the simulator role it is refused before the engine sees it,
	// and so are the two tools that run a draft.
	noSim := r.connect(r.principal("carol", workflow.AuthorRole), TierAuthor)
	for _, tool := range []string{"start_simulation", "simulate", "coverage"} {
		text, isErr := call(t, noSim, tool, sampleArgs(fixture{})[tool])
		if !isErr || !strings.Contains(text, simulatorRole) {
			t.Errorf("%s without simulator: %q error=%v", tool, text, isErr)
		}
	}
	if err := r.pool.QueryRow(context.Background(), `SELECT count(*) FROM simulations`).Scan(&n); err != nil || n != 1 {
		t.Errorf("a refused call stored a simulation: %d", n)
	}
}

// Every author and scenarios tool refuses a principal without the author
// role, and one that lost it mid-session.
func TestAuthorToolsRefuseWithoutTheRole(t *testing.T) {
	r := newAuthorRig(t)
	args := sampleArgs(fixture{})
	for _, tier := range []string{TierAuthor, TierScenarios} {
		tk := r.principal("p-"+tier, workflow.AuthorRole, simulatorRole)
		cs := r.connect(tk, tier)
		if _, err := r.pool.Exec(context.Background(), `UPDATE principals SET roles = '{simulator}' WHERE name = $1`, "p-"+tier); err != nil {
			t.Fatal(err)
		}
		for _, tl := range tierTools(tier) {
			if text, isErr := call(t, cs, tl.name, args[tl.name]); !isErr || !strings.Contains(text, "needs") {
				t.Errorf("%s/%s without the author role: %q error=%v", tier, tl.name, text, isErr)
			}
		}
	}
}

// An engine started without authoring packs says what to do.
func TestAuthorToolsNeedAuthoringPacks(t *testing.T) {
	r := newRig(t)
	cs := r.connect(r.principal("alice", workflow.AuthorRole), TierAuthor)
	text, isErr := call(t, cs, "catalog", map[string]any{})
	if !isErr || !strings.Contains(text, "--authoring-packs") {
		t.Errorf("catalog without authoring: %q error=%v", text, isErr)
	}
}

// The scenarios tier is the one that must not see code. This test pins that
// by behaviour, with no golden to regenerate: the exact tool set, the absence
// of every code-showing tool, and no trace of the base code or of a stored
// draft in anything a scenarios session can read.
func TestScenariosTierNeverShowsCode(t *testing.T) {
	r := newAuthorRig(t)
	ctx := context.Background()
	const baseMark, draftMark = "BASE-CODE-MARK-8841", "DRAFT-CODE-MARK-8842"
	if _, err := r.eng.PutDefinition(ctx, r.tenant.ID, workflow.Definition{ID: "wf", Kind: workflow.KindWorkflow,
		Code: "// " + baseMark + "\n" + baseCode, Agents: map[string]int{"klassifizieren": 1}}); err != nil {
		t.Fatal(err)
	}
	a := r.connect(r.principal("alice", workflow.AuthorRole, simulatorRole), TierRead, TierAuthor)
	bobToken := r.principal("bob", workflow.AuthorRole)
	b := r.connect(bobToken, TierScenarios)

	text, isErr := call(t, a, "open_case", map[string]any{"definition": "wf", "intent": "i", "criteria": []string{"above 10 is large", "10 is small"}})
	c := ok(t, text, isErr)
	id := c["id"].(string)
	if _, err := r.eng.ConfirmCriteria(ctx, r.tenant.ID, workflow.Actor{Name: "pat", Roles: []string{workflow.PublisherRole}}, id, c["hash"].(string)); err != nil {
		t.Fatal(err)
	}
	// One scenario that kills nothing, so the check has gaps to report.
	var seen []string
	record := func(tool string, args any) {
		text, _ := call(t, b, tool, args)
		seen = append(seen, text)
	}
	record("submit_scenarios", map[string]any{"case_id": id, "scenarios": []any{scn("klein", 5, "klein")}})
	draft := map[string]any{"description": "d", "agents": []string{"klassifizieren"}, "packs": []string{},
		"code": "// " + draftMark + "\n" + draftCode}
	text, isErr = call(t, a, "propose_workflow", map[string]any{"case_id": id, "draft": draft})
	pid := ok(t, text, isErr)["id"].(string)
	deadline := time.Now().Add(60 * time.Second)
	for {
		text, isErr = call(t, a, "proposal_get", map[string]any{"id": pid})
		if s := status(ok(t, text, isErr)); s != workflow.ProposalChecking || time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	// (1) exactly these tools.
	var names []string
	for _, tl := range listTools(t, b) {
		names = append(names, tl.Name)
	}
	slices.Sort(names)
	if want := []string{"case_brief", "catalog", "check_scenario", "submit_scenarios"}; !slices.Equal(names, want) {
		t.Errorf("scenarios tier tools = %v, want exactly %v", names, want)
	}

	// (2) the author tier's tools do not exist here, which is not the same as
	// being refused by a guard.
	for _, tool := range []string{"case_info", "proposal_get", "check_workflow", "simulate", "coverage", "cases_list", "propose_workflow", "start_simulation"} {
		cres, err := b.CallTool(ctx, &sdk.CallToolParams{Name: tool, Arguments: sampleArgs(fixture{})[tool]})
		var msg string
		if err != nil {
			msg = err.Error()
		} else if cres.IsError {
			msg = cres.Content[0].(*sdk.TextContent).Text
		} else {
			t.Errorf("%s answered in a scenarios session", tool)
			continue
		}
		if !strings.Contains(msg, "unknown tool") {
			t.Errorf("%s in a scenarios session: %q, want unknown tool", tool, msg)
		}
	}

	// (3) everything it can read, with a stored proposal whose check has gaps.
	record("catalog", map[string]any{})
	record("case_brief", map[string]any{"case_id": id})
	record("check_scenario", map[string]any{"scenario": scn("x", 1, "klein")})
	record("check_scenario", map[string]any{"scenario": map[string]any{"name": baseMark}})
	record("submit_scenarios", map[string]any{"case_id": id, "scenarios": []any{scn("klein2", 4, "klein")}})
	record("case_brief", map[string]any{"case_id": noCase})
	text = seen[len(seen)-5]
	var brief map[string]any
	mustUnmarshal(t, text, &brief)
	if g, _ := brief["gaps"].([]any); len(g) == 0 || brief["proposal"] == nil {
		t.Errorf("the brief did not exercise the gaps path: %s", text)
	}
	for _, s := range seen {
		for _, mark := range []string{baseMark, draftMark, "code_hash", `"code"`} {
			if strings.Contains(s, mark) {
				t.Errorf("a scenarios-tier result contains %q: %s", mark, s)
			}
		}
	}
}
