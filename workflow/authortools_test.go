package workflow

import (
	"context"
	"errors"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/workflow/scenario"
)

func TestAuthenticate_ResolvesTenantPrincipalAndRefusesTheRest(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	_, tenantToken, err := r.eng.CreateTenant(ctx, "other")
	if err != nil {
		t.Fatal(err)
	}
	tid, a, err := r.eng.Authenticate(ctx, tenantToken)
	if err != nil || !a.Admin || a.Name != "" || tid == "" {
		t.Fatalf("tenant token: %q %+v %v", tid, a, err)
	}
	p, token, err := r.eng.CreatePrincipal(ctx, r.tenant.ID, "alice", []string{AuthorRole, "simulator"})
	if err != nil {
		t.Fatal(err)
	}
	tid, a, err = r.eng.Authenticate(ctx, token)
	if err != nil || tid != r.tenant.ID || a.Admin || a.Name != "alice" || !reflect.DeepEqual(a.Roles, p.Roles) {
		t.Fatalf("principal token: %q %+v %v", tid, a, err)
	}
	if _, _, err := r.eng.Authenticate(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown token: %v", err)
	}
	if _, _, err := r.eng.Authenticate(ctx, ""); !errors.Is(err, ErrNotFound) {
		t.Errorf("empty token: %v", err)
	}
	if err := r.eng.RevokePrincipal(ctx, r.tenant.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.eng.Authenticate(ctx, token); !errors.Is(err, ErrNotFound) {
		t.Errorf("revoked token still resolves: %v", err)
	}
}

func TestMCPRoles_AreReservedAndNeverMeetAuthor(t *testing.T) {
	r := newRig(t, nil)
	ctx, tid := context.Background(), r.tenant.ID
	for i, roles := range [][]string{{AuthorRole, MCPOpsRole}, {MCPContentsRole, AuthorRole}, {AuthorRole, "simulator", MCPContentsRole}} {
		if _, _, err := r.eng.CreatePrincipal(ctx, tid, "bad"+string(rune('a'+i)), roles); !errors.Is(err, ErrInvalid) {
			t.Errorf("%v: err = %v, want ErrInvalid", roles, err)
		}
	}
	for i, roles := range [][]string{{MCPOpsRole}, {MCPContentsRole, MCPOpsRole, "simulator"}, {AuthorRole, "simulator"}} {
		if _, _, err := r.eng.CreatePrincipal(ctx, tid, "ok"+string(rune('a'+i)), roles); err != nil {
			t.Errorf("%v: %v", roles, err)
		}
	}
	for _, role := range []string{MCPContentsRole, MCPOpsRole} {
		if !slicesContains(reservedRoles, role) {
			t.Errorf("%s is not reserved", role)
		}
	}
}

func slicesContains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// A tenant whose approver rules name a reserved role is not offered it as a
// role a draft may ask for.
func TestMCPRoles_TheCatalogDoesNotOfferThem(t *testing.T) {
	pr := newPackRig(t, nil)
	ctx := context.Background()
	if _, err := pr.pool.Exec(ctx, `UPDATE tenants SET policy = $2::json WHERE id = $1`, pr.tenant.ID,
		`{"approvers":[{"functions":["createInvoice"],"roles":["finance","mcp.ops","mcp.contents"]}]}`); err != nil {
		t.Fatal(err)
	}
	st := pr.mustRun(pr.sandboxOf(PackAuthor, pr.author), pr.author, 1, `state.out = catalog()`)
	text, _ := st["out"].(string)
	if !strings.Contains(text, "finance") || strings.Contains(text, "mcp.") {
		t.Errorf("catalog roles:\n%s", text)
	}
}

// What the principal-mode wrapper can do is a list a test reads, as the
// agent's facade is.
func TestAuthorTools_MethodSetIsPinned(t *testing.T) {
	var got []string
	tt := reflect.TypeOf(&AuthorTools{})
	for i := 0; i < tt.NumMethod(); i++ {
		got = append(got, tt.Method(i).Name)
	}
	want := []string{"AddCriteria", "Brief", "CaseDiagram", "CaseInfo", "Cases", "Catalog", "CheckWorkflow", "Coverage", "EditDiagram", "OpenCase", "Propose", "ProposeDiagramDraft", "ReviseCriteria", "Simulate", "SubmitScenarios", "WithdrawScenarios"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("AuthorTools methods = %v, want %v", got, want)
	}
	bad := regexp.MustCompile(`(?i)publish|confirm|decline|close|shadow|replay|admin|kill|start`)
	for _, n := range got {
		if bad.MatchString(n) {
			t.Errorf("AuthorTools has %s", n)
		}
	}
}

func TestAuthorTools_Refusals(t *testing.T) {
	pr := newPackRig(t, nil)
	e, tid := pr.eng, pr.tenant.ID
	for name, actor := range map[string]Actor{
		"admin":     {Admin: true},
		"agent":     {Name: "agent:" + pr.author, Roles: []string{AuthorRole}},
		"no name":   {Roles: []string{AuthorRole}},
		"admin too": {Admin: true, Name: "tenant"},
		"approver":  {Name: "pat", Roles: []string{"approver"}},
		"contents":  {Name: "carl", Roles: []string{MCPContentsRole, "simulator"}},
	} {
		if _, err := e.AuthorTools(tid, actor); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", name, err)
		}
	}
	if _, err := e.AuthorTools("not-a-uuid", authorActor); !errors.Is(err, ErrNotFound) {
		t.Errorf("bad tenant: %v", err)
	}
	// An engine with no Authoring has nothing a proposal could name.
	plain := newRig(t, nil)
	if _, err := plain.eng.AuthorTools(plain.tenant.ID, authorActor); err == nil || !strings.Contains(err.Error(), "--authoring-packs") {
		t.Errorf("nil Authoring: %v", err)
	}
	if _, err := e.AuthorTools(tid, authorActor); err != nil {
		t.Errorf("a principal was refused: %v", err)
	}
}

// Over HTTP a principal reaches every case of its tenant, and so does the
// wrapper; the agent's ownership rule (its own instance's case) does not apply.
func TestAuthorTools_ASecondPrincipalReachesTheFirstOnesCase(t *testing.T) {
	pr := newPackRig(t, nil)
	ctx := context.Background()
	alice, err := pr.eng.AuthorTools(pr.tenant.ID, authorActor)
	if err != nil {
		t.Fatal(err)
	}
	bob, err := pr.eng.AuthorTools(pr.tenant.ID, bobActor)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := alice.OpenCase(ctx, caseSpec("wf"), "open-1")
	if err != nil {
		t.Fatal(err)
	}
	id := opened.(map[string]any)["id"].(string)
	if _, err := bob.CaseInfo(ctx, id); err != nil {
		t.Errorf("a second principal cannot read the case: %v", err)
	}
	if _, err := bob.Brief(ctx, id); err != nil {
		t.Errorf("brief: %v", err)
	}
	if _, err := bob.AddCriteria(ctx, id, []string{"a third criterion"}, "add-1"); err != nil {
		t.Errorf("a second principal cannot write the case: %v", err)
	}
	cases, err := bob.Cases(ctx, "")
	if err != nil || len(cases) < 2 {
		t.Errorf("cases = %d, %v", len(cases), err)
	}
	// The same key is the same write.
	again, err := alice.OpenCase(ctx, caseSpec("wf"), "open-1")
	if err != nil || again.(map[string]any)["id"] != id {
		t.Errorf("a retried open: %v %v", again, err)
	}
}

func TestAuthorTools_ACaseIdAndAPlainKeyAreRequired(t *testing.T) {
	pr := newPackRig(t, nil)
	ctx := context.Background()
	tools, err := pr.eng.AuthorTools(pr.tenant.ID, authorActor)
	if err != nil {
		t.Fatal(err)
	}
	draft := map[string]any{"code": "return 1;"}
	for name, err := range map[string]error{
		"caseInfo":       second(tools.CaseInfo(ctx, "")),
		"brief":          second(tools.Brief(ctx, "")),
		"addCriteria":    second(tools.AddCriteria(ctx, "", []string{"x"}, "")),
		"reviseCriteria": second(tools.ReviseCriteria(ctx, "", []string{"x"}, nil, "")),
		"check":          second(tools.CheckWorkflow(ctx, "", draft)),
		"propose":        second(tools.Propose(ctx, "", draft, "")),
		"submit":         second(tools.SubmitScenarios(ctx, "", []*scenario.Scenario{okScenario("s")}, "")),
	} {
		if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "case id") {
			t.Errorf("%s without a case id: %v", name, err)
		}
	}
	for _, key := range []string{"agent:1:2:3", "authoring:x"} {
		for name, err := range map[string]error{
			"open":    second(tools.OpenCase(ctx, caseSpec("wf"), key)),
			"add":     second(tools.AddCriteria(ctx, pr.kase.ID, []string{"x"}, key)),
			"revise":  second(tools.ReviseCriteria(ctx, pr.kase.ID, []string{"x"}, nil, key)),
			"propose": second(tools.Propose(ctx, pr.kase.ID, draft, key)),
			"submit":  second(tools.SubmitScenarios(ctx, pr.kase.ID, []*scenario.Scenario{okScenario("s")}, key)),
		} {
			if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "reserved") {
				t.Errorf("%s with key %q: %v", name, key, err)
			}
		}
	}
	// The simulator role is needed to run a draft, as over HTTP.
	noSim, err := pr.eng.AuthorTools(pr.tenant.ID, Actor{Name: "carol", Roles: []string{AuthorRole}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := noSim.Simulate(ctx, pr.kase.ID, draft, nil, 1); !errors.Is(err, ErrForbidden) {
		t.Errorf("simulate without the role: %v", err)
	}
	if _, err := noSim.Coverage(ctx, pr.kase.ID, draft); !errors.Is(err, ErrForbidden) {
		t.Errorf("coverage without the role: %v", err)
	}
}

// ADR-0034's proposer rule holds through the wrapper: the one who wrote the
// scenarios does not propose the code they judge.
func TestAuthorTools_ProposingOverOwnScenariosIsRefusedByTheEngine(t *testing.T) {
	pr := newPackRig(t, fullSet(t))
	ctx := context.Background()
	bob, err := pr.eng.AuthorTools(pr.tenant.ID, bobActor)
	if err != nil {
		t.Fatal(err)
	}
	draft := map[string]any{"description": "d", "code": checkCode, "agents": []any{"klassifizieren"}, "packs": []any{}}
	if _, err := bob.Propose(ctx, pr.kase.ID, draft, "p1"); !errors.Is(err, ErrForbidden) {
		t.Errorf("the scenario writer proposed: %v", err)
	}
	alice, err := pr.eng.AuthorTools(pr.tenant.ID, authorActor)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := alice.Propose(ctx, pr.kase.ID, draft, "p1"); err != nil {
		t.Errorf("another author could not propose: %v", err)
	}
}

func TestCheckScenario_IsTheShapeCheck(t *testing.T) {
	if err := CheckScenario(okScenario("s"), "wf"); err != nil {
		t.Errorf("a good scenario: %v", err)
	}
	if err := CheckScenario(okScenario("s"), "other"); err == nil {
		t.Error("a scenario for another workflow passed")
	}
	sc := okScenario("s")
	sc.Case = &scenario.CaseOrigin{Instance: "i", ExportedAt: "2026-01-01T00:00:00Z"}
	if err := CheckScenario(sc, "wf"); err == nil || !strings.Contains(err.Error(), "production") {
		t.Errorf("an exported case is evidence: %v", err)
	}
}

func TestDefinitions_ListsIdsAndVersionsWithoutCode(t *testing.T) {
	r := newRig(t, nil)
	r.defineWF("wf", `return 1;`)
	r.defineWF("wf", `return 2;`)
	r.define("agentx", nil, Limits{})
	got, err := r.eng.Definitions(context.Background(), r.tenant.ID)
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]DefinitionSummary{}
	for _, d := range got {
		by[d.ID] = d
	}
	wf := by["wf"]
	if wf.Kind != KindWorkflow || wf.Latest != 2 || !reflect.DeepEqual(wf.Versions, []int{1, 2}) || wf.Retired {
		t.Errorf("wf = %+v", wf)
	}
	if a := by["agentx"]; a.Latest != 1 || a.Kind == KindWorkflow {
		t.Errorf("agentx = %+v", a)
	}
	other := newRig(t, nil)
	if none, err := other.eng.Definitions(context.Background(), other.tenant.ID); err != nil || len(none) != 0 || none == nil {
		t.Errorf("another tenant: %v %v", none, err)
	}
}

// A person withdrawing a carried scenario reads back which scenarios remain,
// that they are carried, and what went; an agent's view of a code case gains
// no new keys.
func TestAuthorTools_WithdrawAnswersWithCarriedAndWithdrawn(t *testing.T) {
	f := newDiagramFlow(t)
	ctx := context.Background()
	tools, err := f.eng.AuthorTools(f.tenant.ID, editor)
	if err != nil {
		t.Fatal(err)
	}
	out, err := tools.WithdrawScenarios(ctx, f.res.Case.ID, []string{"gross"})
	if err != nil {
		t.Fatal(err)
	}
	m := out.(map[string]any)
	if m["origin"] != OriginDiagram {
		t.Errorf("origin = %v", m["origin"])
	}
	var names []string
	for _, s := range m["scenarios"].([]any) {
		sv := s.(map[string]any)
		if sv["carried"] != true {
			t.Errorf("scenario %v is not marked carried", sv["name"])
		}
		names = append(names, sv["name"].(string))
	}
	if !reflect.DeepEqual(names, []string{"grenze", "klein"}) {
		t.Errorf("remaining = %v", names)
	}
	wd := m["withdrawn"].([]any)
	if len(wd) != 1 || wd[0].(map[string]any)["name"] != "gross" || wd[0].(map[string]any)["by"] != "erin" {
		t.Errorf("withdrawn = %v", wd)
	}
	code := caseView(Case{Origin: OriginCode, Scenarios: []CaseScenario{{Scenario: checkScenario(t, "x", 1, "klein")}}})
	if _, has := code["origin"]; has {
		t.Error("a code case's view gained origin")
	}
}
