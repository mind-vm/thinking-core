package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"log/slog"
	"os"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mind-vm/thinking-core/workflow"
)

var update = flag.Bool("update-mcp-golden", false, "rewrite testdata/mcp_tools.golden.json")

const (
	secretOutput  = "OUTPUT-SECRET-4711"
	secretFailure = "FAILURE-SECRET-4712"
	secretKey     = "KEY-SECRET-4713"
	secretSuspend = "SUSPEND-SECRET-4714"
)

// fixture publishes a workflow and an agent definition and starts an instance
// whose row holds everything the read tier must not show.
type fixture struct {
	instance string
	sim      string
}

func (r *rig) fixture() fixture {
	r.t.Helper()
	ctx := context.Background()
	for _, d := range []workflow.Definition{
		{ID: "wf", Kind: workflow.KindWorkflow, Code: `return input;`},
		{ID: "ag", Model: "m"},
	} {
		if _, err := r.eng.PutDefinition(ctx, r.tenant.ID, d); err != nil {
			r.t.Fatal(err)
		}
	}
	a, err := r.eng.Start(ctx, r.tenant.ID, workflow.StartSpec{Definition: "wf", Input: json.RawMessage(`{"x":1}`), Key: secretKey})
	if err != nil {
		r.t.Fatal(err)
	}
	if _, err := r.pool.Exec(ctx,
		`UPDATE agents SET output = $2, failure = $3, suspension = $4::jsonb, budget_micros = 987654321 WHERE id = $1`,
		a.ID, secretOutput, secretFailure, `{"note":"`+secretSuspend+`"}`); err != nil {
		r.t.Fatal(err)
	}
	return fixture{instance: a.ID, sim: r.insertSim("scenario", "done", strings.Repeat("x", 1000)+"é")}
}

// insertSim stores a finished simulation of the given kind with one failing run.
func (r *rig) insertSim(kind, status, failure string) string {
	r.t.Helper()
	ctx := context.Background()
	var id string
	err := r.pool.QueryRow(ctx,
		`INSERT INTO simulations (tenant_id, created_by, scenario, definition, policy, runs, status, kind, hosts)
		 VALUES ($1, 'tester', '{"name":"s1"}', '{"id":"ag","version":1,"draft":false}', '{}', 1, $2, $3, '{}') RETURNING id::text`,
		r.tenant.ID, status, kind).Scan(&id)
	if err != nil {
		r.t.Fatal(err)
	}
	rep, _ := json.Marshal(map[string]any{"run": 1, "status": "error", "failure": failure, "answer": "ANSWER-SECRET", "calls": []any{}})
	if _, err := r.pool.Exec(ctx, `INSERT INTO simulation_runs (simulation_id, run, passed, report) VALUES ($1, 1, false, $2::json)`, id, string(rep)); err != nil {
		r.t.Fatal(err)
	}
	return id
}

// sampleArgs are valid arguments for every tool, so a test that calls them all
// reaches the guard and not the schema check. A tool without an entry fails
// TestEveryToolHasSampleArgs.
const noCase = "00000000-0000-0000-0000-0000000000aa"

func sampleArgs(f fixture) map[string]any {
	return map[string]any{
		"definitions_list":    map[string]any{},
		"definition_get":      map[string]any{"id": "wf"},
		"diagram":             map[string]any{"id": "wf"},
		"instances_list":      map[string]any{},
		"instance_get":        map[string]any{"id": f.instance},
		"instance_counts":     map[string]any{},
		"flow_state":          map[string]any{"id": f.instance},
		"triggers":            map[string]any{"definition": "wf"},
		"simulations_list":    map[string]any{},
		"simulation_get":      map[string]any{"id": f.sim},
		"simulation_coverage": map[string]any{"id": f.sim},

		"catalog":                 map[string]any{},
		"cases_list":              map[string]any{},
		"open_case":               map[string]any{"definition": "wf", "intent": "i", "criteria": []string{"c"}},
		"revise_criteria":         map[string]any{"case_id": noCase, "criteria": []string{"c"}},
		"add_criteria":            map[string]any{"case_id": noCase, "criteria": []string{"c"}},
		"case_info":               map[string]any{"case_id": noCase},
		"check_workflow":          map[string]any{"case_id": noCase, "draft": map[string]any{"code": "return 1;"}},
		"simulate":                map[string]any{"case_id": noCase, "draft": map[string]any{"code": "return 1;"}},
		"coverage":                map[string]any{"case_id": noCase, "draft": map[string]any{"code": "return 1;"}},
		"propose_workflow":        map[string]any{"case_id": noCase, "draft": map[string]any{"code": "return 1;"}},
		"proposal_get":            map[string]any{"id": noCase},
		"diagram_edit":            map[string]any{"case_id": noCase, "code_hash": "h", "edits": []any{map[string]any{"op": "set_threshold", "node": "n", "value": 1}}},
		"case_diagram":            map[string]any{"case_id": noCase},
		"diagram_edit_propose":    map[string]any{"case_id": noCase, "code_hash": "h"},
		"case_withdraw_scenarios": map[string]any{"case_id": noCase, "scenarios": []string{"s"}},
		"start_simulation":        map[string]any{"scenario": map[string]any{"name": "s", "workflow": "wf", "expect": map[string]any{"status": "completed"}}},
		"case_brief":              map[string]any{"case_id": noCase},
		"check_scenario":          map[string]any{"scenario": map[string]any{"name": "s"}},
		"submit_scenarios":        map[string]any{"case_id": noCase, "scenarios": []any{map[string]any{"name": "s"}}},

		"instance_detail":  map[string]any{"id": f.instance},
		"instance_steps":   map[string]any{"id": f.instance},
		"instance_events":  map[string]any{"id": f.instance},
		"instance_signals": map[string]any{"id": f.instance},
		"approvals_list":   map[string]any{},
		"start_instance":   map[string]any{"definition": "wf", "input": map[string]any{}},
		"signal":           map[string]any{"instance": f.instance, "name": "go"},
		"pause":            map[string]any{"id": f.instance},
		"resume":           map[string]any{"id": f.instance},
		"kill":             map[string]any{"id": f.instance},
	}
}

func TestEveryToolHasSampleArgsAndGuard(t *testing.T) {
	args := sampleArgs(fixture{})
	var names []string
	for _, tl := range allTools() {
		names = append(names, tl.name)
		if _, ok := args[tl.name]; !ok {
			t.Errorf("tool %s has no sample arguments", tl.name)
		}
		if _, ok := toolGuards[tl.name]; !ok {
			t.Errorf("tool %s has no guard row", tl.name)
		}
	}
	for name := range toolGuards {
		if !slices.Contains(names, name) {
			t.Errorf("guard row %s names no tool", name)
		}
	}
}

// Every tool refuses a principal that lacks its role, and refuses all of them
// once the principal has lost every role, which is what a token whose roles
// were changed mid-session looks like.
func TestEveryToolRefusesWithoutItsRole(t *testing.T) {
	r := newRig(t)
	f := r.fixture()
	args := sampleArgs(f)

	// author opens the read tier but is not a simulator: only the simulation
	// tools are refused.
	cs := r.connect(r.principal("writer", workflow.AuthorRole), TierRead)
	for _, tl := range tierTools(TierRead) {
		text, isErr := call(t, cs, tl.name, args[tl.name])
		needsSim := slices.Contains(toolGuards[tl.name].All, simulatorRole)
		if needsSim != isErr {
			t.Errorf("%s as author: error=%v (%s), want error=%v", tl.name, isErr, text, needsSim)
		}
		if needsSim && !strings.Contains(text, simulatorRole) {
			t.Errorf("%s: refusal %q does not name the missing role", tl.name, text)
		}
	}

	// Roles taken away after the session started.
	tk := r.principal("sim", simulatorRole)
	cs = r.connect(tk, TierRead)
	if _, err := r.pool.Exec(context.Background(), `UPDATE principals SET roles = '{}' WHERE name = 'sim'`); err != nil {
		t.Fatal(err)
	}
	for _, tl := range tierTools(TierRead) {
		if text, isErr := call(t, cs, tl.name, args[tl.name]); !isErr || !strings.Contains(text, "needs") {
			t.Errorf("%s without roles: %q error=%v, want a refusal", tl.name, text, isErr)
		}
	}
}

func tierTools(tier string) []tool {
	var out []tool
	for _, tl := range allTools() {
		if tl.tier == tier {
			out = append(out, tl)
		}
	}
	return out
}

func TestRevokedTokenRefusedOnTheNextCall(t *testing.T) {
	r := newRig(t)
	cs := r.connect(r.principal("w", workflow.AuthorRole), TierRead)
	if _, isErr := call(t, cs, "definitions_list", map[string]any{}); isErr {
		t.Fatal("first call refused")
	}
	if err := r.eng.RevokePrincipal(context.Background(), r.tenant.ID, "w"); err != nil {
		t.Fatal(err)
	}
	text, isErr := call(t, cs, "definitions_list", map[string]any{})
	if !isErr || !strings.Contains(text, "no longer valid") {
		t.Errorf("after revocation: %q error=%v", text, isErr)
	}
}

func TestNewRefusals(t *testing.T) {
	r := newRig(t)
	author := r.principal("w", workflow.AuthorRole)
	sim := r.principal("s", simulatorRole)
	for _, c := range []struct {
		name  string
		token string
		tiers []string
		want  string
	}{
		{"admin token", r.adminTk, nil, "principal"},
		{"unknown token", "nope", nil, "unknown or revoked"},
		{"unknown tier", author, []string{"read", "root"}, `unknown tool tier "root"`},
		{"scenarios with read", author, []string{"read", "scenarios"}, "scenarios"},
		{"scenarios with author", author, []string{"author", "scenarios"}, "scenarios"},
		{"author tier without the role", sim, []string{"author"}, workflow.AuthorRole},
		{"read tier without any role", r.principal("none"), []string{"read"}, "one of the roles"},
		{"contents without its role", author, []string{"read", "contents"}, workflow.MCPContentsRole},
		{"ops without its role", author, []string{"ops"}, workflow.MCPOpsRole},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := r.tryConnect(c.token, c.tiers...)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("err = %v, want it to contain %q", err, c.want)
			}
		})
	}
	// Defaults and a scenarios-only session are fine.
	if _, err := r.tryConnect(author); err != nil {
		t.Errorf("default tiers: %v", err)
	}
	if _, err := r.tryConnect(author, TierScenarios); err != nil {
		t.Errorf("scenarios alone: %v", err)
	}
}

// The instance view is an allow-list: the row holds an output, a failure, a
// suspension, a key and a budget, and none of them may reach this tier,
// through get, list or a flow state.
func TestInstanceViewsCarryNoContents(t *testing.T) {
	r := newRig(t)
	f := r.fixture()
	cs := r.connect(r.principal("w", workflow.AuthorRole), TierRead)

	get, isErr := call(t, cs, "instance_get", map[string]any{"id": f.instance})
	if isErr {
		t.Fatal(get)
	}
	list, _ := call(t, cs, "instances_list", map[string]any{})
	flow, _ := call(t, cs, "flow_state", map[string]any{"id": f.instance})
	counts, _ := call(t, cs, "instance_counts", map[string]any{})
	for name, text := range map[string]string{"instance_get": get, "instances_list": list, "flow_state": flow, "instance_counts": counts} {
		for _, secret := range []string{secretOutput, secretFailure, secretKey, secretSuspend, "987654321"} {
			if strings.Contains(text, secret) {
				t.Errorf("%s leaks %q: %s", name, secret, text)
			}
		}
	}

	var v map[string]any
	if err := json.Unmarshal([]byte(get), &v); err != nil {
		t.Fatal(err)
	}
	var keys []string
	for k := range v {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	want := []string{"created_at", "definition", "definition_version", "id", "kind", "origin", "origin_ref", "parent_id", "stage",
		"started_by", "status", "updated_at", "waiting_reason", "watched"}
	if !slices.Equal(keys, want) {
		t.Errorf("instance view keys = %v, want exactly %v", keys, want)
	}
	if v["origin"] != "api" || v["definition"] != "wf" {
		t.Errorf("view = %v", v)
	}
}

func TestReadTools(t *testing.T) {
	r := newRig(t)
	f := r.fixture()
	cs := r.connect(r.principal("w", workflow.AuthorRole, simulatorRole), TierRead)

	var defs struct {
		Definitions []struct {
			ID       string `json:"id"`
			Kind     string `json:"kind"`
			Versions []int  `json:"versions"`
		} `json:"definitions"`
	}
	text, _ := call(t, cs, "definitions_list", map[string]any{})
	mustUnmarshal(t, text, &defs)
	if len(defs.Definitions) != 2 || defs.Definitions[1].ID != "wf" || defs.Definitions[1].Kind != "workflow" {
		t.Errorf("definitions = %s", text)
	}
	if strings.Contains(text, "return input") {
		t.Errorf("definitions_list shows code: %s", text)
	}

	text, _ = call(t, cs, "definition_get", map[string]any{"id": "wf"})
	if !strings.Contains(text, "return input") {
		t.Errorf("definition_get = %s", text)
	}
	if text, isErr := call(t, cs, "definition_get", map[string]any{"id": "ghost"}); !isErr || text != "not found" {
		t.Errorf("ghost definition = %q %v", text, isErr)
	}

	text, _ = call(t, cs, "diagram", map[string]any{"id": "wf", "format": "mermaid"})
	if !strings.Contains(text, `"mermaid"`) {
		t.Errorf("mermaid = %s", text)
	}
	text, _ = call(t, cs, "diagram", map[string]any{"id": "wf"})
	if !strings.Contains(text, `"flowjson"`) {
		t.Errorf("flowjson = %s", text)
	}
	text, _ = call(t, cs, "diagram", map[string]any{"id": "wf", "format": "blueprint"})
	if !strings.Contains(text, `"blueprint_version"`) {
		t.Errorf("blueprint = %s", text)
	}
	if text, isErr := call(t, cs, "diagram", map[string]any{"id": "wf", "format": "dot"}); !isErr || !strings.Contains(text, "flowjson, mermaid or blueprint") {
		t.Errorf("bad format = %q %v", text, isErr)
	}

	// Filters.
	for args, n := range map[string]int{`{}`: 1, `{"origin":"api"}`: 1, `{"origin":"mcp"}`: 0, `{"status":"completed"}`: 0, `{"definition":"wf"}`: 1, `{"definition":"ag"}`: 0} {
		var out struct {
			Instances []map[string]any `json:"instances"`
		}
		var a map[string]any
		mustUnmarshal(t, args, &a)
		text, isErr := call(t, cs, "instances_list", a)
		if isErr {
			t.Fatalf("%s: %s", args, text)
		}
		mustUnmarshal(t, text, &out)
		if len(out.Instances) != n {
			t.Errorf("instances_list %s = %d, want %d", args, len(out.Instances), n)
		}
	}
	if text, isErr := call(t, cs, "instances_list", map[string]any{"status": "bogus"}); !isErr {
		t.Errorf("bogus status accepted: %s", text)
	}
	if text, isErr := call(t, cs, "instances_list", map[string]any{"origin": "bogus"}); !isErr || !strings.Contains(text, "origin") {
		t.Errorf("bogus origin = %q %v", text, isErr)
	}
	// The handler clamps a limit above the cap rather than refusing it.
	if text, isErr := call(t, cs, "instances_list", map[string]any{"limit": 1000}); isErr {
		t.Errorf("limit above the cap refused: %s", text)
	}

	text, _ = call(t, cs, "instance_counts", map[string]any{})
	if !strings.Contains(text, `"by_origin"`) || !strings.Contains(text, `"api":1`) {
		t.Errorf("counts = %s", text)
	}
	text, _ = call(t, cs, "flow_state", map[string]any{"id": f.instance})
	if !strings.Contains(text, `"nodes"`) || !strings.Contains(text, `"code_hash"`) {
		t.Errorf("flow_state = %s", text)
	}
	text, _ = call(t, cs, "triggers", map[string]any{"definition": "wf"})
	if !strings.Contains(text, `"triggers"`) {
		t.Errorf("triggers = %s", text)
	}
	if text, isErr := call(t, cs, "triggers", map[string]any{"definition": "ghost"}); !isErr || text != "not found" {
		t.Errorf("ghost triggers = %q %v", text, isErr)
	}

	// Another tenant's instance does not exist here.
	other, _, err := r.eng.CreateTenant(context.Background(), "b")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.eng.PutDefinition(context.Background(), other.ID, workflow.Definition{ID: "wf", Kind: workflow.KindWorkflow, Code: `return 1;`}); err != nil {
		t.Fatal(err)
	}
	b, err := r.eng.Start(context.Background(), other.ID, workflow.StartSpec{Definition: "wf", Input: json.RawMessage(`1`)})
	if err != nil {
		t.Fatal(err)
	}
	if text, isErr := call(t, cs, "instance_get", map[string]any{"id": b.ID}); !isErr || text != "not found" {
		t.Errorf("other tenant's instance = %q %v", text, isErr)
	}
	if text, isErr := call(t, cs, "instance_get", map[string]any{"id": "not-a-uuid"}); !isErr || text != "not found" {
		t.Errorf("malformed id = %q %v", text, isErr)
	}
}

func TestSimulationTools(t *testing.T) {
	r := newRig(t)
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(r.logs.String())
		}
	})
	f := r.fixture()
	cs := r.connect(r.principal("w", workflow.AuthorRole, simulatorRole), TierRead)

	text, isErr := call(t, cs, "simulation_get", map[string]any{"id": f.sim})
	if isErr {
		t.Fatal(text)
	}
	var got struct {
		Simulation struct{ ID, Status string } `json:"simulation"`
		Runs       []struct {
			Run     int    `json:"run"`
			Passed  bool   `json:"passed"`
			Failure string `json:"failure"`
		} `json:"runs"`
	}
	mustUnmarshal(t, text, &got)
	if got.Simulation.ID != f.sim || len(got.Runs) != 1 || got.Runs[0].Passed {
		t.Fatalf("simulation_get = %s", text)
	}
	if n := len(got.Runs[0].Failure); n > failureClip+3 || !strings.HasSuffix(got.Runs[0].Failure, "...") {
		t.Errorf("failure not clipped: %d bytes", n)
	}
	if strings.Contains(text, "ANSWER-SECRET") || strings.Contains(text, `"transcript"`) {
		t.Errorf("simulation_get carries the report: %s", text)
	}
	text, _ = call(t, cs, "simulations_list", map[string]any{})
	if !strings.Contains(text, f.sim) || strings.Contains(text, "ANSWER-SECRET") {
		t.Errorf("simulations_list = %s", text)
	}

	// A shadow run holds production data and belongs to the shadow role: to
	// this tier it does not exist, by any of the three reads.
	shadow := r.insertSim("shadow", "done", "x")
	for _, tool := range []string{"simulation_get", "simulation_coverage"} {
		if text, isErr := call(t, cs, tool, map[string]any{"id": shadow}); !isErr || text != "not found" {
			t.Errorf("%s on a shadow id = %q %v, want not found", tool, text, isErr)
		}
	}
	if text, _ := call(t, cs, "simulations_list", map[string]any{}); strings.Contains(text, shadow) {
		t.Errorf("simulations_list shows a shadow run: %s", text)
	}
}

// fakeEngine lets a test make the engine fail in ways a database does not on
// demand.
type fakeEngine struct {
	engineAPI
	err   error
	panic bool
}

func (f fakeEngine) Authenticate(context.Context, string) (string, workflow.Actor, error) {
	return "00000000-0000-0000-0000-000000000001", workflow.Actor{Name: "w", Roles: []string{workflow.AuthorRole}}, nil
}

func (f fakeEngine) Definitions(context.Context, string) ([]workflow.DefinitionSummary, error) {
	if f.panic {
		panic("boom in secret_col")
	}
	return nil, f.err
}

// A panic in an engine read ends neither the session nor shows its text.
func TestPanicIsAnInternalError(t *testing.T) {
	logs := &syncBuf{}
	srv, err := newServer(context.Background(), fakeEngine{panic: true}, Config{Token: "t", Tools: []string{"read"}, Logger: slog.New(slog.NewJSONHandler(logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	cs, err := connectServer(t, srv)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		text, isErr := call(t, cs, "definitions_list", map[string]any{})
		if !isErr || text != "internal error" {
			t.Fatalf("call %d: %q error=%v", i, text, isErr)
		}
	}
	if !strings.Contains(logs.String(), "secret_col") {
		t.Errorf("the panic was not logged: %s", logs.String())
	}
}

func TestErrorMapping(t *testing.T) {
	for _, c := range []struct {
		err      error
		want     string
		logged   bool
		leakWord string
	}{
		{err: errors.New(`pq: relation "agents" does not exist at SELECT secret_col FROM agents`), want: "internal error", logged: true, leakWord: "SELECT"},
		{err: workflow.ErrNotFound, want: "not found"},
		{err: errors.Join(workflow.ErrInvalid, errors.New("name the version")), want: "name the version"},
		{err: errors.Join(workflow.ErrState, errors.New("it is paused")), want: "it is paused"},
		{err: errors.Join(workflow.ErrForbidden, errors.New("not yours")), want: "not yours"},
		{err: errors.Join(workflow.ErrQuota, errors.New("too many")), want: "too many"},
		{err: errors.Join(workflow.ErrInvalidDefinition, errors.New("line 3: bad")), want: "line 3: bad"},
		{err: errors.Join(workflow.ErrUnknownPack, errors.New("pack nope")), want: "pack nope"},
	} {
		logs := &syncBuf{}
		srv, err := newServer(context.Background(), fakeEngine{err: c.err}, Config{Token: "t", Tools: []string{"read"}, Logger: slog.New(slog.NewJSONHandler(logs, nil))})
		if err != nil {
			t.Fatal(err)
		}
		cs, err := connectServer(t, srv)
		if err != nil {
			t.Fatal(err)
		}
		text, isErr := call(t, cs, "definitions_list", map[string]any{})
		if !isErr || !strings.Contains(text, c.want) {
			t.Errorf("%v -> %q error=%v, want %q", c.err, text, isErr, c.want)
		}
		if c.leakWord != "" && strings.Contains(text, c.leakWord) {
			t.Errorf("internal error leaks SQL: %q", text)
		}
		if c.logged != strings.Contains(logs.String(), "secret_col") {
			t.Errorf("%v: logged=%v, want %v: %s", c.err, !c.logged, c.logged, logs.String())
		}
	}
}

// The engine methods this package may call. Adding one is a decision a
// reviewer should see: none of them may publish, decide, answer or replay.
func TestEngineAPIMethodSetIsTheAllowList(t *testing.T) {
	allowed := []string{"Authenticate", "Definitions", "GetDefinition", "Diagram", "DiagramMermaid", "Blueprint", "ListAgents", "AgentCounts",
		"Get", "FlowState", "Triggers", "Simulations", "Simulation", "SimulationsCoverage",
		"AuthorTools", "StartSimulation", "Review",
		"Steps", "Events", "SignalsPage", "ApprovalsPage", "Start", "Signal", "Pause", "Resume", "Kill"}
	typ := reflect.TypeFor[engineAPI]()
	var got []string
	for i := 0; i < typ.NumMethod(); i++ {
		got = append(got, typ.Method(i).Name)
	}
	sort.Strings(allowed)
	sort.Strings(got)
	if !slices.Equal(got, allowed) {
		t.Errorf("engineAPI methods = %v, want exactly %v", got, allowed)
	}
}

// Whatever tiers a session carries, none of these is ever a tool: the
// assistant proposes and a person decides.
func TestNeverTools(t *testing.T) {
	r := newRig(t)
	sessions := map[string]*sdk.ClientSession{
		"read":      r.connect(r.principal("a", workflow.AuthorRole, simulatorRole), TierRead, TierAuthor),
		"scenarios": r.connect(r.principal("b", workflow.AuthorRole), TierScenarios),
		"contents":  r.connect(r.principal("c", workflow.MCPContentsRole), TierRead, TierContents),
		"ops":       r.connect(r.principal("d", workflow.MCPContentsRole, workflow.MCPOpsRole), TierRead, TierContents, TierOps),
	}
	never := []string{"publish", "confirm", "decline", "close", "decide", "approval", "answer", "message", "shadow", "replay",
		"put", "principal", "webhook", "secret", "migrat", "kill_version", "unwatch", "budget", "kill_tenant", "tenant"}
	for tier, cs := range sessions {
		for _, tl := range listTools(t, cs) {
			for _, bad := range never {
				// approvals_list reads; deciding does not exist.
				if strings.Contains(tl.Name, bad) && tl.Name != "approvals_list" {
					t.Errorf("%s session offers %s (matches %q)", tier, tl.Name, bad)
				}
			}
		}
	}
}

func TestToolsListMatchesGolden(t *testing.T) {
	r := newRig(t)
	roles := map[string][]string{
		TierRead:      {workflow.AuthorRole, simulatorRole},
		TierAuthor:    {workflow.AuthorRole, simulatorRole},
		TierScenarios: {workflow.AuthorRole},
		TierContents:  {workflow.MCPContentsRole},
		TierOps:       {workflow.MCPOpsRole},
	}
	got := map[string][]*sdk.Tool{}
	for _, tier := range []string{TierRead, TierAuthor, TierScenarios, TierContents, TierOps} {
		cs := r.connect(r.principal("p-"+tier, roles[tier]...), tier)
		got[tier] = listTools(t, cs)
		sort.Slice(got[tier], func(i, j int) bool { return got[tier][i].Name < got[tier][j].Name })
		if got[tier] == nil {
			got[tier] = []*sdk.Tool{}
		}
	}
	raw, err := json.MarshalIndent(got, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	raw = append(raw, '\n')
	const path = "testdata/mcp_tools.golden.json"
	if *update {
		if err := os.WriteFile(path, raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden (run with -update-mcp-golden to create): %v", err)
	}
	if string(raw) != string(want) {
		t.Errorf("what a client sees of the tools changed; if on purpose rerun with -update-mcp-golden and review the diff\n got: %s", raw)
	}
}

func mustUnmarshal(t *testing.T, s string, v any) {
	t.Helper()
	if err := json.Unmarshal([]byte(s), v); err != nil {
		t.Fatalf("%v: %s", err, s)
	}
}
