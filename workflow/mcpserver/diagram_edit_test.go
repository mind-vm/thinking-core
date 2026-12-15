package mcpserver

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/workflow"
)

func namesOf(t *testing.T, r *rig, token string, tiers ...string) []string {
	t.Helper()
	var out []string
	for _, tl := range listTools(t, r.connect(token, tiers...)) {
		out = append(out, tl.Name)
	}
	slices.Sort(out)
	return out
}

// The new tools exist in the author tier and nowhere else. Literal lists, so a
// tool that slips into scenarios or read fails here and not only in a golden
// that a regeneration would rewrite.
func TestDiagramEditTools_TierMembership(t *testing.T) {
	r := newRig(t)
	token := r.principal("alice", workflow.AuthorRole, simulatorRole)
	wantAuthor := []string{"add_criteria", "case_diagram", "case_info", "case_withdraw_scenarios", "cases_list", "catalog", "check_workflow", "coverage",
		"diagram_edit", "diagram_edit_propose", "open_case", "proposal_get", "propose_workflow", "revise_criteria", "simulate", "start_simulation"}
	if got := namesOf(t, r, token, TierAuthor); !slices.Equal(got, wantAuthor) {
		t.Errorf("author tier = %v, want %v", got, wantAuthor)
	}
	wantScenarios := []string{"case_brief", "catalog", "check_scenario", "submit_scenarios"}
	if got := namesOf(t, r, r.principal("bob", workflow.AuthorRole), TierScenarios); !slices.Equal(got, wantScenarios) {
		t.Errorf("scenarios tier = %v, want %v", got, wantScenarios)
	}
	wantRead := []string{"definition_get", "definitions_list", "diagram", "flow_state", "instance_counts", "instance_get", "instances_list",
		"simulation_coverage", "simulation_get", "simulations_list", "triggers"}
	if got := namesOf(t, r, r.principal("carl", workflow.AuthorRole, simulatorRole), TierRead); !slices.Equal(got, wantRead) {
		t.Errorf("read tier = %v, want %v", got, wantRead)
	}
}

func TestDiagramEditThroughMCP(t *testing.T) {
	r := newAuthorRig(t)
	ctx := context.Background()
	alice := r.connect(r.principal("alice", workflow.AuthorRole), TierRead, TierAuthor)
	zoe := r.connect(r.principal("zoe", workflow.AuthorRole), TierAuthor)

	text, isErr := call(t, alice, "diagram", map[string]any{"id": "wf"})
	d := ok(t, text, isErr)
	hash := d["diagram"].(map[string]any)["meta"].(map[string]any)["code_hash"].(string)
	edit := map[string]any{"op": "set_threshold", "node": "a/branch:groß", "value": 25}

	// A refusal carries the literal code, the node and the index.
	text, isErr = call(t, alice, "diagram_edit", map[string]any{"definition": "wf", "base_version": 1, "code_hash": hash,
		"edits": []any{edit, map[string]any{"op": "set_threshold", "node": "nowhere", "value": 3}}})
	if !isErr || !strings.Contains(text, `code=unknown_node index=1`) {
		t.Errorf("a refused edit: %q error=%v", text, isErr)
	}
	var n int
	if err := r.pool.QueryRow(ctx, `SELECT count(*) FROM diagram_edits`).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d edits stored after a refusal (%v), want none", n, err)
	}

	// The session principal is the actor, whoever it is, and the door is mcp.
	text, isErr = call(t, alice, "diagram_edit", map[string]any{"definition": "wf", "base_version": 1, "code_hash": hash, "edits": []any{edit}, "idempotency_key": "e1"})
	res := ok(t, text, isErr)
	e := res["edit"].(map[string]any)
	if e["via"] != "mcp" || e["by"] != "alice" {
		t.Errorf("edit = %v", e)
	}
	text, isErr = call(t, zoe, "diagram_edit", map[string]any{"definition": "wf", "base_version": 1, "code_hash": hash, "edits": []any{edit}})
	if z := ok(t, text, isErr)["edit"].(map[string]any); z["by"] != "zoe" || z["via"] != "mcp" {
		t.Errorf("second principal's edit = %v", z)
	}
	rows, err := r.pool.Query(ctx, `SELECT by_name, via FROM diagram_edits ORDER BY by_name`)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var by, via string
		if err := rows.Scan(&by, &via); err != nil {
			t.Fatal(err)
		}
		got = append(got, by+"/"+via)
	}
	rows.Close()
	if want := []string{"alice/mcp", "zoe/mcp"}; !slices.Equal(got, want) {
		t.Errorf("diagram_edits = %v, want %v", got, want)
	}

	// Through confirmation to a proposal: the review says mcp.
	caseID := res["case"].(map[string]any)["id"].(string)
	text, isErr = call(t, alice, "add_criteria", map[string]any{"case_id": caseID, "criteria": []string{"above 25 is large"}})
	chash := ok(t, text, isErr)["hash"].(string)
	editHash := e["code_hash"].(string)
	if _, err := r.eng.ConfirmCriteria(ctx, r.tenant.ID, workflow.Actor{Name: "pat", Roles: []string{workflow.PublisherRole}}, caseID, chash); err != nil {
		t.Fatal(err)
	}
	bob := r.connect(r.principal("bob", workflow.AuthorRole), TierScenarios)
	text, isErr = call(t, bob, "submit_scenarios", map[string]any{"case_id": caseID, "scenarios": []any{scn("gross", 30, "gross"), scn("klein", 5, "klein")}})
	ok(t, text, isErr)
	// The draft is readable before it is proposed, and its hash is the edit's.
	text, isErr = call(t, alice, "case_diagram", map[string]any{"case_id": caseID})
	cd := ok(t, text, isErr)["diagram"].(map[string]any)
	if cd["meta"].(map[string]any)["code_hash"] != editHash || !strings.Contains(text, `"edits"`) {
		t.Errorf("case_diagram = %.400s, want meta.code_hash %s and data.edits", text, editHash)
	}
	text, isErr = call(t, alice, "diagram_edit_propose", map[string]any{"case_id": caseID, "code_hash": "deadbeef"})
	if !isErr || !strings.Contains(text, "holds a newer draft than the one you read; read it with case_diagram") || regexp.MustCompile(`[0-9a-f]{64}`).MatchString(text) {
		t.Errorf("a proposal of a hash that was not read: %q error=%v", text, isErr)
	}
	text, isErr = call(t, alice, "diagram_edit_propose", map[string]any{"case_id": caseID, "code_hash": editHash})
	p := ok(t, text, isErr)
	text, isErr = call(t, alice, "proposal_get", map[string]any{"id": p["id"]})
	if !strings.Contains(text, `"via":"mcp"`) || !strings.Contains(text, `"by":"alice"`) || !strings.Contains(text, `"origin":"diagram"`) {
		t.Errorf("review: %s", text)
	}
}

func TestWithdrawScenariosThroughMCP(t *testing.T) {
	r := newAuthorRig(t)
	alice := r.connect(r.principal("alice", workflow.AuthorRole), TierAuthor)
	// No such case: a refusal, not a panic or an internal error.
	text, isErr := call(t, alice, "case_withdraw_scenarios", map[string]any{"case_id": noCase, "scenarios": []string{"x"}})
	if !isErr || text != "not found" {
		t.Errorf("withdraw from nothing: %q error=%v", text, isErr)
	}
}

func TestDiagramEditTools_BoundsAndClipping(t *testing.T) {
	r := newAuthorRig(t)
	alice := r.connect(r.principal("alice", workflow.AuthorRole), TierAuthor)
	edits := make([]any, 11)
	for i := range edits {
		edits[i] = map[string]any{"op": "set_threshold", "node": "n", "value": 1}
	}
	text, isErr := call(t, alice, "diagram_edit", map[string]any{"definition": "wf", "base_version": 1, "code_hash": "h", "edits": edits})
	if !isErr || !strings.Contains(text, "11 edits, over the 10 one call may make") {
		t.Errorf("11 edits: %q error=%v", text, isErr)
	}
	names := make([]string, 101)
	for i := range names {
		names[i] = "s"
	}
	text, isErr = call(t, alice, "case_withdraw_scenarios", map[string]any{"case_id": noCase, "scenarios": names})
	if !isErr || !strings.Contains(text, "101 scenario names, over the 100") {
		t.Errorf("101 names: %q error=%v", text, isErr)
	}
	// A long node is not echoed twice and the refusal stays short.
	long := strings.Repeat("x", 5000)
	text, isErr = call(t, alice, "diagram_edit", map[string]any{"definition": "wf", "base_version": 1, "code_hash": "h", "edits": []any{map[string]any{"op": "set_threshold", "node": long, "value": 1}}})
	if !isErr || len(text) > 1000 || strings.Count(text, "xxxxxxxxxx") > 1 {
		t.Errorf("a long node: %d bytes error=%v", len(text), isErr)
	}
}
