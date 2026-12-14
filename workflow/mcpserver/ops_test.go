package mcpserver

import (
	"context"
	"encoding/json"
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
