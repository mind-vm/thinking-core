package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/workflow"
)

// The contents and ops tiers are each behind their own role, at startup and on
// every call. A principal that holds the other one, or any read role, gets
// neither.
func TestContentsAndOpsNeedTheirOwnRole(t *testing.T) {
	r := newRig(t)
	for _, c := range []struct {
		tier  string
		roles []string
		role  string
	}{
		{TierContents, []string{workflow.MCPOpsRole, simulatorRole}, workflow.MCPContentsRole},
		{TierOps, []string{workflow.MCPContentsRole, simulatorRole}, workflow.MCPOpsRole},
		{TierContents, []string{workflow.AuthorRole}, workflow.MCPContentsRole},
		{TierOps, []string{workflow.AuthorRole}, workflow.MCPOpsRole},
	} {
		_, err := r.tryConnect(r.principal("p"+strings.Join(c.roles, "")+c.tier, c.roles...), c.tier)
		if err == nil || !strings.Contains(err.Error(), c.role) {
			t.Errorf("tier %s with %v: err = %v, want one naming %s", c.tier, c.roles, err, c.role)
		}
	}

	f := r.fixture()
	args := sampleArgs(f)
	for tier, role := range map[string]string{TierContents: workflow.MCPContentsRole, TierOps: workflow.MCPOpsRole} {
		// Stripped of every role, and swapped to the other tier's role, which
		// still opens the read tier: neither may serve this tier's tools.
		other := map[string]string{workflow.MCPContentsRole: workflow.MCPOpsRole, workflow.MCPOpsRole: workflow.MCPContentsRole}[role]
		for i, now := range []string{"", other} {
			name := "lose-" + tier + string(rune('a'+i))
			cs := r.connect(r.principal(name, role), tier)
			if _, err := r.pool.Exec(context.Background(), `UPDATE principals SET roles = $2::text[] WHERE name = $1`, name, "{"+now+"}"); err != nil {
				t.Fatal(err)
			}
			for _, tl := range tierTools(tier) {
				if text, isErr := call(t, cs, tl.name, args[tl.name]); !isErr || !strings.Contains(text, role) {
					t.Errorf("%s holding %q: %q error=%v", tl.name, now, text, isErr)
				}
			}
		}
	}
}

func TestContentsTier(t *testing.T) {
	r := newRig(t)
	f := r.fixture()
	cs := r.connect(r.principal("c", workflow.MCPContentsRole), TierContents)

	text, isErr := call(t, cs, "instance_detail", map[string]any{"id": f.instance})
	if isErr {
		t.Fatal(text)
	}
	for _, want := range []string{secretOutput, secretFailure, secretKey, "987654321"} {
		if !strings.Contains(text, want) {
			t.Errorf("instance_detail lacks %q: %s", want, text)
		}
	}
	// Another tenant's instance, and a malformed id, are not found.
	other, _, err := r.eng.CreateTenant(context.Background(), "b")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.eng.PutDefinition(context.Background(), other.ID, workflow.Definition{ID: "wf", Kind: workflow.KindWorkflow, Code: `return 1;`}); err != nil {
		t.Fatal(err)
	}
	foreign, err := r.eng.Start(context.Background(), other.ID, workflow.StartSpec{Definition: "wf", Input: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"instance_detail", "instance_steps", "instance_events", "instance_signals"} {
		for _, id := range []string{foreign.ID, "not-a-uuid"} {
			if text, isErr := call(t, cs, tool, map[string]any{"id": id}); !isErr || text != "not found" {
				t.Errorf("%s %s = %q error=%v, want not found", tool, id, text, isErr)
			}
		}
	}
	if text, isErr := call(t, cs, "instance_events", map[string]any{"id": f.instance}); isErr || !strings.Contains(text, `"started"`) {
		t.Errorf("instance_events = %q error=%v, want a started event", text, isErr)
	}
	if text, isErr := call(t, cs, "instance_steps", map[string]any{"id": f.instance}); isErr || !strings.Contains(text, `"steps"`) {
		t.Errorf("instance_steps = %q error=%v", text, isErr)
	}
	if text, isErr := call(t, cs, "instance_signals", map[string]any{"id": f.instance}); isErr || !strings.Contains(text, `"signals":[]`) {
		t.Errorf("instance_signals = %q error=%v", text, isErr)
	}
	if text, isErr := call(t, cs, "approvals_list", map[string]any{"status": "pending"}); isErr || !strings.Contains(text, `"approvals":[]`) {
		t.Errorf("approvals_list = %q error=%v", text, isErr)
	}
	if text, isErr := call(t, cs, "approvals_list", map[string]any{"status": "bogus"}); !isErr {
		t.Errorf("approvals_list bogus status = %q", text)
	}
}

func TestStartInstanceRecordsTheSession(t *testing.T) {
	r := newRig(t)
	r.fixture()
	cs := r.connect(r.principal("ops", workflow.MCPOpsRole), TierOps)
	text, isErr := call(t, cs, "start_instance", map[string]any{"definition": "wf", "input": map[string]any{"x": 2}, "key": "k1"})
	if isErr {
		t.Fatal(text)
	}
	var v struct {
		ID        string `json:"id"`
		Origin    string `json:"origin"`
		StartedBy string `json:"started_by"`
		OriginRef string `json:"origin_ref"`
	}
	mustUnmarshal(t, text, &v)
	if v.Origin != "mcp" || v.OriginRef != "test-session" || v.StartedBy != "ops" {
		t.Errorf("view = %s", text)
	}
	var origin, ref, by string
	var foreign bool
	if err := r.pool.QueryRow(context.Background(),
		`SELECT origin, origin_ref, started_by, foreign_input IS NOT NULL FROM agents WHERE id = $1`, v.ID).Scan(&origin, &ref, &by, &foreign); err != nil {
		t.Fatal(err)
	}
	if origin != "mcp" || ref != "test-session" || by != "ops" || !foreign {
		t.Errorf("row = %s %s %s foreign=%v", origin, ref, by, foreign)
	}
	var started int
	if err := r.pool.QueryRow(context.Background(), `SELECT count(*) FROM events WHERE agent_id = $1 AND type = 'started'`, v.ID).Scan(&started); err != nil || started != 1 {
		t.Errorf("started events = %d, %v", started, err)
	}
	if text, isErr := call(t, cs, "start_instance", map[string]any{"definition": "ghost", "input": 1}); !isErr {
		t.Errorf("ghost definition started: %s", text)
	}
}

func TestOpsControls(t *testing.T) {
	r := newRig(t)
	r.fixture()
	ctx := context.Background()
	if _, err := r.eng.PutDefinition(ctx, r.tenant.ID, workflow.Definition{ID: "sig", Kind: workflow.KindWorkflow, Signals: []string{"go"}, Code: `return signal("go");`}); err != nil {
		t.Fatal(err)
	}
	inst, err := r.eng.Start(ctx, r.tenant.ID, workflow.StartSpec{Definition: "sig", Input: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	f := fixture{instance: inst.ID}
	ops := r.connect(r.principal("ops", workflow.MCPOpsRole), TierOps)

	// resume takes no message: the schema has none, so the SDK refuses one.
	for _, tl := range listTools(t, ops) {
		if tl.Name == "resume" {
			b, _ := json.Marshal(tl.InputSchema)
			if strings.Contains(string(b), "message") {
				t.Errorf("resume schema has a message: %s", b)
			}
		}
		if tl.Name == "kill" && (tl.Annotations == nil || tl.Annotations.DestructiveHint == nil || !*tl.Annotations.DestructiveHint) {
			t.Errorf("kill is not destructive: %+v", tl.Annotations)
		}
		if tl.Name != "kill" && tl.Annotations != nil && tl.Annotations.DestructiveHint != nil && *tl.Annotations.DestructiveHint {
			t.Errorf("%s is marked destructive", tl.Name)
		}
	}
	if text, isErr := call(t, ops, "resume", map[string]any{"id": f.instance, "message": "go on"}); !isErr {
		t.Errorf("resume with a message went through: %s", text)
	}

	for _, name := range []string{"authoring.proposal", "authoring."} {
		if text, isErr := call(t, ops, "signal", map[string]any{"instance": f.instance, "name": name}); !isErr || !strings.Contains(text, "engine's own") {
			t.Errorf("signal %q = %q error=%v", name, text, isErr)
		}
	}
	text, isErr := call(t, ops, "signal", map[string]any{"instance": f.instance, "name": "go", "payload": map[string]any{"a": 1}})
	if isErr || !strings.Contains(text, `"duplicate":false`) {
		t.Fatalf("signal = %q error=%v", text, isErr)
	}
	var source, by string
	if err := r.pool.QueryRow(context.Background(), `SELECT source, sent_by FROM signals WHERE agent_id = $1`, f.instance).Scan(&source, &by); err != nil || source != "api" || by != "ops" {
		t.Errorf("signal row = %s %s %v", source, by, err)
	}

	if text, isErr := call(t, ops, "pause", map[string]any{"id": f.instance}); isErr || !strings.Contains(text, `"paused"`) {
		t.Errorf("pause = %q error=%v", text, isErr)
	}
	if text, isErr := call(t, ops, "resume", map[string]any{"id": f.instance}); isErr || strings.Contains(text, `"paused"`) {
		t.Errorf("resume = %q error=%v", text, isErr)
	}
	if text, isErr := call(t, ops, "kill", map[string]any{"id": f.instance, "hard": true}); isErr || !strings.Contains(text, `"killed"`) {
		t.Errorf("kill = %q error=%v", text, isErr)
	}
	if text, isErr := call(t, ops, "kill", map[string]any{"id": "nope"}); !isErr || text != "not found" {
		t.Errorf("kill nope = %q error=%v", text, isErr)
	}
}

// An input is any JSON, as through POST /v1/agents: null is an input, absence
// is a mistake, and a number past 2^53 arrives as written.
func TestStartInstanceInputIsPassedThroughExactly(t *testing.T) {
	r := newRig(t)
	r.fixture()
	cs := r.connect(r.principal("ops", workflow.MCPOpsRole), TierOps)
	start := func(raw string) (string, bool) {
		t.Helper()
		var args map[string]json.RawMessage
		mustUnmarshal(t, raw, &args)
		return call(t, cs, "start_instance", args)
	}
	stored := func(text string) (body, state string) {
		t.Helper()
		var v struct {
			ID string `json:"id"`
		}
		mustUnmarshal(t, text, &v)
		if err := r.pool.QueryRow(context.Background(), `SELECT body, initial_state::text FROM agent_inbox WHERE agent_id = $1`, v.ID).Scan(&body, &state); err != nil {
			t.Fatal(err)
		}
		return
	}

	text, isErr := start(`{"definition":"wf","input":null}`)
	if isErr {
		t.Fatal(text)
	}
	if body, state := stored(text); body != "(started over MCP)" || state != `{"input":null}` {
		t.Errorf("null input: body %q state %s", body, state)
	}
	text, isErr = start(`{"definition":"wf","input":{"n":9007199254740993}}`)
	if isErr {
		t.Fatal(text)
	}
	if _, state := stored(text); state != `{"input":{"n":9007199254740993}}` {
		t.Errorf("2^53+1 input: state %s", state)
	}
	if text, isErr := start(`{"definition":"wf"}`); !isErr || !strings.Contains(text, "input") {
		t.Errorf("missing input = %q error=%v", text, isErr)
	}
	if text, isErr := start(`{"definition":"wf","version":-1,"input":1}`); !isErr || !strings.Contains(text, "version") {
		t.Errorf("negative version = %q error=%v", text, isErr)
	}
	if text, isErr := start(`{"definition":"","input":1}`); !isErr || !strings.Contains(text, "definition is required") {
		t.Errorf("empty definition = %q error=%v", text, isErr)
	}
}

func TestSignalPayloadKeepsLargeNumbers(t *testing.T) {
	r := newRig(t)
	r.fixture()
	ctx := context.Background()
	if _, err := r.eng.PutDefinition(ctx, r.tenant.ID, workflow.Definition{ID: "sig", Kind: workflow.KindWorkflow, Signals: []string{"go"}, Code: `return signal("go");`}); err != nil {
		t.Fatal(err)
	}
	inst, err := r.eng.Start(ctx, r.tenant.ID, workflow.StartSpec{Definition: "sig", Input: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	cs := r.connect(r.principal("ops", workflow.MCPOpsRole), TierOps)
	var args map[string]json.RawMessage
	mustUnmarshal(t, `{"instance":"`+inst.ID+`","name":"go","payload":{"n":9007199254740993}}`, &args)
	if text, isErr := call(t, cs, "signal", args); isErr {
		t.Fatal(text)
	}
	var payload string
	if err := r.pool.QueryRow(ctx, `SELECT payload::text FROM signals WHERE agent_id = $1`, inst.ID).Scan(&payload); err != nil || !strings.Contains(payload, "9007199254740993") {
		t.Errorf("payload = %s, %v", payload, err)
	}
}

// Both lists are bounded and say so: a feed with more rows than a page must
// not arrive whole in a model's context.
func TestContentsListsArePaged(t *testing.T) {
	r := newRig(t)
	f := r.fixture()
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		if _, err := r.pool.Exec(ctx, `INSERT INTO signals (tenant_id, agent_id, name, payload, payload_hash, source, sent_by) VALUES ($1, $2, 'go', '{}', '\x00', 'api', 'x')`, r.tenant.ID, f.instance); err != nil {
			t.Fatal(err)
		}
		if _, err := r.pool.Exec(ctx, `INSERT INTO approvals (tenant_id, agent_id, script_seq, call_index, func, class, question, reason, targets, payload, script, status, expires_at)
			VALUES ($1, $2, $3, 0, 'sendMail', 'irreversible', $4, '', '{}', '{}', '', 'pending', now() + interval '1 day')`, r.tenant.ID, f.instance, i, fmt.Sprintf("q%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	cs := r.connect(r.principal("c", workflow.MCPContentsRole), TierContents)

	type sigPage struct {
		Signals   []struct{ ID int64 } `json:"signals"`
		Truncated bool                 `json:"truncated"`
	}
	var sp sigPage
	text, _ := call(t, cs, "instance_signals", map[string]any{"id": f.instance, "limit": 2})
	mustUnmarshal(t, text, &sp)
	if len(sp.Signals) != 2 || !sp.Truncated {
		t.Fatalf("first page = %s", text)
	}
	var next sigPage
	text, _ = call(t, cs, "instance_signals", map[string]any{"id": f.instance, "limit": 10, "after": sp.Signals[1].ID})
	mustUnmarshal(t, text, &next)
	if len(next.Signals) != 3 || next.Truncated || next.Signals[0].ID <= sp.Signals[1].ID {
		t.Errorf("next page = %s", text)
	}

	type apPage struct {
		Approvals []struct {
			ID       string `json:"id"`
			Question string `json:"question"`
		} `json:"approvals"`
		Truncated bool `json:"truncated"`
	}
	var ap apPage
	text, _ = call(t, cs, "approvals_list", map[string]any{"limit": 2})
	mustUnmarshal(t, text, &ap)
	if len(ap.Approvals) != 2 || !ap.Truncated || ap.Approvals[0].Question != "q4" || ap.Approvals[1].Question != "q3" {
		t.Fatalf("first approvals page (newest first) = %s", text)
	}
	var ap2 apPage
	text, _ = call(t, cs, "approvals_list", map[string]any{"limit": 10, "after": ap.Approvals[1].ID, "status": "pending"})
	mustUnmarshal(t, text, &ap2)
	if len(ap2.Approvals) != 3 || ap2.Truncated || ap2.Approvals[0].Question != "q2" || ap2.Approvals[2].Question != "q0" {
		t.Errorf("second approvals page = %s", text)
	}
	if text, isErr := call(t, cs, "approvals_list", map[string]any{"after": noCase}); !isErr || text != "not found" {
		t.Errorf("unknown cursor = %q error=%v", text, isErr)
	}
}

// An instance with more signals than the engine's page is read to its end by
// next_after, in order and without repeats.
func TestInstanceSignalsPastTheFirstThousand(t *testing.T) {
	r := newRig(t)
	f := r.fixture()
	const total = 1205
	if _, err := r.pool.Exec(context.Background(),
		`INSERT INTO signals (tenant_id, agent_id, name, payload, payload_hash, source, sent_by)
		 SELECT $1, $2, 'n' || g, '{}', '\x00', 'api', 'x' FROM generate_series(1, $3) g`, r.tenant.ID, f.instance, total); err != nil {
		t.Fatal(err)
	}
	cs := r.connect(r.principal("c", workflow.MCPContentsRole), TierContents)
	var seen []int64
	var after int64
	for pages := 0; pages < 20; pages++ {
		var page struct {
			Signals []struct {
				ID int64 `json:"id"`
			} `json:"signals"`
			Truncated bool  `json:"truncated"`
			NextAfter int64 `json:"next_after"`
		}
		text, isErr := call(t, cs, "instance_signals", map[string]any{"id": f.instance, "limit": 200, "after": after})
		if isErr {
			t.Fatal(text)
		}
		mustUnmarshal(t, text, &page)
		for _, s := range page.Signals {
			seen = append(seen, s.ID)
		}
		if !page.Truncated {
			if page.NextAfter != 0 {
				t.Errorf("last page carries next_after = %d", page.NextAfter)
			}
			break
		}
		if page.NextAfter != page.Signals[len(page.Signals)-1].ID {
			t.Fatalf("next_after = %d, want the last id %d", page.NextAfter, page.Signals[len(page.Signals)-1].ID)
		}
		after = page.NextAfter
	}
	if len(seen) != total {
		t.Fatalf("read %d signals, want %d", len(seen), total)
	}
	for i := 1; i < len(seen); i++ {
		if seen[i] <= seen[i-1] {
			t.Fatalf("signal %d (id %d) does not follow id %d", i, seen[i], seen[i-1])
		}
	}
}

// insertWorkflowSim stores a finished simulation of a workflow snapshot with
// one passing run, so coverage has a diagram to count on.
func (r *rig) insertWorkflowSim(code string) string {
	r.t.Helper()
	ctx := context.Background()
	var id string
	def := fmt.Sprintf(`{"workflow":{"id":"wf","version":1,"kind":"workflow","code":%q,"draft":false},"agents":{}}`, code)
	if err := r.pool.QueryRow(ctx,
		`INSERT INTO simulations (tenant_id, created_by, scenario, definition, policy, runs, status, kind, hosts)
		 VALUES ($1, 'tester', '{"name":"s1"}', $2::jsonb, '{}', 1, 'done', 'scenario', '{}') RETURNING id::text`, r.tenant.ID, def).Scan(&id); err != nil {
		r.t.Fatal(err)
	}
	if _, err := r.pool.Exec(ctx, `INSERT INTO simulation_runs (simulation_id, run, passed, report) VALUES ($1, 1, true, '{"run":1,"status":"done","calls":[]}'::json)`, id); err != nil {
		r.t.Fatal(err)
	}
	return id
}

func TestSimulationCoverageAcceptsIds(t *testing.T) {
	r := newRig(t)
	a, b := r.insertWorkflowSim("return input;"), r.insertWorkflowSim("return input;")
	odd := r.insertWorkflowSim("return 2;")
	cs := r.connect(r.principal("s", simulatorRole), TierRead)

	one, isErr := call(t, cs, "simulation_coverage", map[string]any{"id": a})
	if isErr {
		t.Fatal(one)
	}
	both, isErr := call(t, cs, "simulation_coverage", map[string]any{"ids": []string{a, b}})
	if isErr || !strings.Contains(both, `"code_hash"`) {
		t.Fatalf("ids = %q error=%v", both, isErr)
	}
	if text, isErr := call(t, cs, "simulation_coverage", map[string]any{"ids": []string{a, odd}}); !isErr || !strings.Contains(text, odd) {
		t.Errorf("mixed snapshots = %q error=%v, want a refusal naming %s", text, isErr, odd)
	}
	if text, isErr := call(t, cs, "simulation_coverage", map[string]any{"id": a, "ids": []string{b}}); !isErr {
		t.Errorf("id and ids together = %q, want a refusal", text)
	}
	if text, isErr := call(t, cs, "simulation_coverage", map[string]any{}); !isErr {
		t.Errorf("neither id nor ids = %q, want a refusal", text)
	}
	many := make([]string, 51)
	for i := range many {
		many[i] = a
	}
	if text, isErr := call(t, cs, "simulation_coverage", map[string]any{"ids": many}); !isErr {
		t.Errorf("51 ids = %q, want a refusal", text)
	}
	shadow := r.insertSim("shadow", "done", "x")
	if text, isErr := call(t, cs, "simulation_coverage", map[string]any{"ids": []string{a, shadow}}); !isErr || text != "not found" {
		t.Errorf("a shadow id among ids = %q %v, want not found", text, isErr)
	}
	// Without the simulator role the tool is refused whatever it is given.
	author := r.connect(r.principal("w", workflow.AuthorRole), TierRead)
	if text, isErr := call(t, author, "simulation_coverage", map[string]any{"ids": []string{a}}); !isErr || !strings.Contains(text, simulatorRole) {
		t.Errorf("without the simulator role = %q %v", text, isErr)
	}
}
