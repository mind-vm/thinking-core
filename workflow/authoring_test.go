package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"

	"github.com/mind-vm/thinking-core/workflow/scenario"
)

var (
	authorActor    = Actor{Name: "alice", Roles: []string{AuthorRole, "simulator"}}
	publisherActor = Actor{Name: "pat", Roles: []string{PublisherRole}}
	simulatorActor = Actor{Name: "sim", Roles: []string{"simulator"}}
	rootActor      = Actor{Name: "root", Admin: true}
)

func caseSpec(def string) OpenCaseSpec {
	return OpenCaseSpec{
		DefinitionID: def,
		Intent:       "Invoices above 50 000 also need the management",
		Criteria:     []string{"above 10 000 never without finance", "above 50 000 never without management"},
		Interface:    Interface{Agents: []string{"classify"}, Stages: []string{"check", "approve"}},
	}
}

func okScenario(name string, criteria ...string) *scenario.Scenario {
	return &scenario.Scenario{
		Name: name, Workflow: "wf", Input: json.RawMessage(`null`), Criteria: criteria,
		Expect: &scenario.Expect{Status: scenario.StatusCompleted},
	}
}

func (r *rig) openCase(actor Actor) Case {
	r.t.Helper()
	c, err := r.eng.OpenCase(context.Background(), r.tenant.ID, actor, caseSpec("wf"))
	if err != nil {
		r.t.Fatal(err)
	}
	return c
}

func (r *rig) confirmedCase() Case {
	r.t.Helper()
	c := r.openCase(authorActor)
	c, err := r.eng.ConfirmCriteria(context.Background(), r.tenant.ID, publisherActor, c.ID, c.CriteriaHash)
	if err != nil {
		r.t.Fatal(err)
	}
	return c
}

// childOf inserts an agent whose parent is the given instance, which is all a
// caller named agent:<id> needs to be resolved. It is a row, not a run: no
// worker is involved.
var childSeq atomic.Int64

func (r *rig) childOf(parent Agent, def Definition) string {
	r.t.Helper()
	id := uuid.NewString()
	ctx := context.Background()
	if _, err := r.pool.Exec(ctx, `INSERT INTO sessions (id) VALUES ($1)`, id); err != nil {
		r.t.Fatal(err)
	}
	if _, err := r.pool.Exec(ctx,
		`INSERT INTO agents (id, tenant_id, definition_id, definition_version, status, parent_id, parent_seq, parent_index, run_version)
		 VALUES ($1, $2, $3, $4, 'running', $5, $6, 0, $4)`,
		id, r.tenant.ID, def.ID, def.Version, parent.ID, childSeq.Add(1)); err != nil {
		r.t.Fatal(err)
	}
	return id
}

func TestAuthoring_RoleMatrix(t *testing.T) {
	r := newRig(t, nil)
	ctx, tid := context.Background(), r.tenant.ID
	forbidden := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, ErrForbidden) {
			t.Errorf("%s: err = %v, want ErrForbidden", what, err)
		}
	}

	// A simulator alone may do nothing here.
	_, err := r.eng.OpenCase(ctx, tid, simulatorActor, caseSpec("wf"))
	forbidden("simulator opens", err)
	_, err = r.eng.OpenCase(ctx, tid, publisherActor, caseSpec("wf"))
	forbidden("publisher opens", err)

	c := r.openCase(authorActor)
	if c.Status != CaseCriteria || c.BaseVersion != 0 || len(c.Criteria) != 2 || c.Criteria[0].ID != "K1" || c.Criteria[1].ID != "K2" {
		t.Fatalf("opened case = %+v", c)
	}
	if _, err = r.eng.ReviseCriteria(ctx, tid, simulatorActor, c.ID, []string{"x"}, Interface{}, ""); !errors.Is(err, ErrForbidden) {
		t.Errorf("simulator revises: %v", err)
	}
	if _, err = r.eng.ReviseCriteria(ctx, tid, publisherActor, c.ID, []string{"x"}, Interface{}, ""); !errors.Is(err, ErrForbidden) {
		t.Errorf("publisher revises: %v", err)
	}
	_, err = r.eng.AddCriteria(ctx, tid, simulatorActor, c.ID, []string{"x"}, "")
	forbidden("simulator adds", err)
	_, err = r.eng.ConfirmCriteria(ctx, tid, simulatorActor, c.ID, c.CriteriaHash)
	forbidden("simulator confirms", err)
	_, err = r.eng.ConfirmCriteria(ctx, tid, authorActor, c.ID, c.CriteriaHash)
	forbidden("author confirms", err)
	// Both roles on one actor, as a host could construct it: still refused.
	_, err = r.eng.ConfirmCriteria(ctx, tid, Actor{Name: "both", Roles: []string{AuthorRole, PublisherRole}}, c.ID, c.CriteriaHash)
	forbidden("author+publisher confirms", err)
	_, err = r.eng.Case(ctx, tid, simulatorActor, c.ID)
	forbidden("simulator reads", err)
	_, err = r.eng.Cases(ctx, tid, simulatorActor, "")
	forbidden("simulator lists", err)
	_, err = r.eng.CloseCase(ctx, tid, simulatorActor, c.ID)
	forbidden("simulator closes", err)
	// 403 before 404: a caller that may not touch cases learns nothing about
	// which ids exist.
	_, err = r.eng.CloseCase(ctx, tid, simulatorActor, uuid.NewString())
	forbidden("simulator closes an unknown case", err)

	for _, a := range []Actor{authorActor, publisherActor, rootActor} {
		if got, err := r.eng.Case(ctx, tid, a, c.ID); err != nil || got.ID != c.ID {
			t.Errorf("%s reads: %v", a.Name, err)
		}
	}

	// The publisher confirms; the author cannot submit before that, and a
	// publisher cannot submit at all.
	_, err = r.eng.SubmitScenarios(ctx, tid, simulatorActor, c.ID, []*scenario.Scenario{okScenario("a")}, "")
	forbidden("simulator submits", err)
	_, err = r.eng.SubmitScenarios(ctx, tid, publisherActor, c.ID, []*scenario.Scenario{okScenario("a")}, "")
	forbidden("publisher submits", err)
	if _, err = r.eng.ConfirmCriteria(ctx, tid, publisherActor, c.ID, c.CriteriaHash); err != nil {
		t.Fatalf("publisher confirms: %v", err)
	}
	if _, err = r.eng.SubmitScenarios(ctx, tid, authorActor, c.ID, []*scenario.Scenario{okScenario("a", "K1")}, ""); err != nil {
		t.Fatalf("author submits: %v", err)
	}

	// An admin may do everything, so long as it is another person than the
	// opener where the rules say so.
	ac, err := r.eng.OpenCase(ctx, tid, rootActor, caseSpec("wf"))
	if err != nil {
		t.Fatalf("admin opens: %v", err)
	}
	if _, err = r.eng.AddCriteria(ctx, tid, rootActor, ac.ID, []string{"third"}, ""); err != nil {
		t.Fatalf("admin adds: %v", err)
	}
	ac, _ = r.eng.Case(ctx, tid, rootActor, ac.ID)
	if _, err = r.eng.ConfirmCriteria(ctx, tid, Actor{Name: "root2", Admin: true}, ac.ID, ac.CriteriaHash); err != nil {
		t.Fatalf("another admin confirms: %v", err)
	}
	if _, err = r.eng.SubmitScenarios(ctx, tid, rootActor, ac.ID, []*scenario.Scenario{okScenario("x")}, ""); err != nil {
		t.Fatalf("admin submits: %v", err)
	}
	if _, err = r.eng.CloseCase(ctx, tid, rootActor, ac.ID); err != nil {
		t.Fatalf("admin closes: %v", err)
	}
	// The one who opened a case may close it; another author may not.
	oc := r.openCase(authorActor)
	_, err = r.eng.CloseCase(ctx, tid, Actor{Name: "mallory", Roles: []string{AuthorRole}}, oc.ID)
	forbidden("another author closes", err)
	if got, err := r.eng.CloseCase(ctx, tid, authorActor, oc.ID); err != nil || got.Status != CaseClosed {
		t.Errorf("opener closes: %v %+v", err, got.Status)
	}
	if list, err := r.eng.Cases(ctx, tid, publisherActor, CaseClosed); err != nil || len(list) != 2 {
		t.Errorf("closed cases = %d, %v", len(list), err)
	}
}

func TestAuthoring_ConfirmIsBoundToTheHashAndAnotherPerson(t *testing.T) {
	r := newRig(t, nil)
	ctx, tid := context.Background(), r.tenant.ID
	c := r.openCase(authorActor)
	stale := c.CriteriaHash
	c2, err := r.eng.AddCriteria(ctx, tid, authorActor, c.ID, []string{"a refusal means no invoice"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if c2.CriteriaHash == stale || c2.Criteria[2].ID != "K3" || c2.Criteria[2].AddedAfterFreeze {
		t.Fatalf("add before the freeze: %+v", c2)
	}
	if _, err = r.eng.ConfirmCriteria(ctx, tid, publisherActor, c.ID, stale); !errors.Is(err, ErrCriteriaChanged) || !errors.Is(err, ErrState) {
		t.Fatalf("stale hash: %v, want ErrCriteriaChanged (an ErrState, a 409)", err)
	}
	// The opener, even with the role, does not confirm its own criteria.
	_, err = r.eng.ConfirmCriteria(ctx, tid, Actor{Name: "alice", Roles: []string{PublisherRole}}, c.ID, c2.CriteriaHash)
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("opener confirms: %v", err)
	}
	if got, _ := r.eng.Case(ctx, tid, rootActor, c.ID); got.Status != CaseCriteria {
		t.Fatalf("a refused confirmation changed the case: %s", got.Status)
	}
	done, err := r.eng.ConfirmCriteria(ctx, tid, publisherActor, c.ID, c2.CriteriaHash)
	if err != nil || done.Status != CaseConfirmed || done.ConfirmedBy != "pat" || done.ConfirmedAt == nil {
		t.Fatalf("confirm: %+v, %v", done, err)
	}
	// The same person repeating it gets the same answer; another person is
	// told it is done.
	if again, err := r.eng.ConfirmCriteria(ctx, tid, publisherActor, c.ID, c2.CriteriaHash); err != nil || again.ConfirmedBy != "pat" {
		t.Fatalf("retry: %v", err)
	}
	if _, err = r.eng.ConfirmCriteria(ctx, tid, Actor{Name: "pia", Roles: []string{PublisherRole}}, c.ID, c2.CriteriaHash); !errors.Is(err, ErrState) {
		t.Fatalf("second confirmer: %v", err)
	}

	// Revising after the freeze is refused; adding is allowed and flagged.
	if _, err = r.eng.ReviseCriteria(ctx, tid, authorActor, c.ID, []string{"softer"}, Interface{}, ""); !errors.Is(err, ErrState) {
		t.Fatalf("revise after confirm: %v", err)
	}
	added, err := r.eng.AddCriteria(ctx, tid, authorActor, c.ID, []string{"late one"}, "")
	if err != nil {
		t.Fatal(err)
	}
	last := added.Criteria[len(added.Criteria)-1]
	if last.ID != "K4" || !last.AddedAfterFreeze || last.AddedBy != "alice" {
		t.Errorf("late criterion = %+v", last)
	}
	for _, k := range added.Criteria[:3] {
		if k.AddedAfterFreeze {
			t.Errorf("%s was confirmed and is flagged", k.ID)
		}
	}
	if added.Status != CaseConfirmed {
		t.Errorf("an addition reopened the case: %s", added.Status)
	}
}

func TestAuthoring_ReviseBeforeConfirmReplaces(t *testing.T) {
	r := newRig(t, nil)
	ctx, tid := context.Background(), r.tenant.ID
	c := r.openCase(authorActor)
	got, err := r.eng.ReviseCriteria(ctx, tid, authorActor, c.ID, []string{"only one"}, Interface{Stages: []string{"s", "s"}}, "")
	if err != nil || len(got.Criteria) != 1 || got.CriteriaHash == c.CriteriaHash || len(got.Interface.Stages) != 1 {
		t.Fatalf("revise: %+v, %v", got, err)
	}
	if _, err := r.eng.ReviseCriteria(ctx, tid, authorActor, c.ID, []string{" "}, Interface{}, ""); !errors.Is(err, ErrInvalid) {
		t.Errorf("empty criterion: %v", err)
	}
}

func TestAuthoring_SubmitScenariosRules(t *testing.T) {
	r := newRig(t, nil)
	ctx, tid := context.Background(), r.tenant.ID
	c := r.openCase(authorActor)

	_, err := r.eng.SubmitScenarios(ctx, tid, authorActor, c.ID, []*scenario.Scenario{okScenario("a")}, "")
	if !errors.Is(err, ErrState) || !strings.Contains(err.Error(), "not confirmed yet") {
		t.Fatalf("before the freeze: %v", err)
	}
	c, err = r.eng.ConfirmCriteria(ctx, tid, publisherActor, c.ID, c.CriteriaHash)
	if err != nil {
		t.Fatal(err)
	}

	shadow := okScenario("shadow")
	shadow.Shadow = &scenario.Shadow{}
	replay := okScenario("replay")
	replay.Replay = &scenario.Replay{}
	real := okScenario("real")
	real.Model = scenario.ModelReal
	noExpect := okScenario("noexpect")
	noExpect.Expect = nil
	other := okScenario("other")
	other.Workflow = "elsewhere"
	agent := okScenario("agent")
	agent.Workflow, agent.Agent = "", "wf"
	for name, tc := range map[string]struct {
		sc   *scenario.Scenario
		want string
	}{
		"shadow":       {shadow, "shadow"},
		"replay":       {replay, "replay"},
		"real":         {real, "real model"},
		"no expect":    {noExpect, "no expect"},
		"unknown id":   {okScenario("k9", "K9"), "K9"},
		"other wf":     {other, "workflow: wf"},
		"agent":        {agent, "workflow: wf"},
		"invalid":      {&scenario.Scenario{Workflow: "wf", Input: json.RawMessage(`null`), Expect: &scenario.Expect{Status: scenario.StatusCompleted}}, "name"},
		"empty entry":  {nil, "empty"},
		"empty expect": {&scenario.Scenario{Name: "e", Workflow: "wf", Input: json.RawMessage(`null`), Expect: &scenario.Expect{AllowGaps: true}}, "checks anything"},
	} {
		_, err := r.eng.SubmitScenarios(ctx, tid, authorActor, c.ID, []*scenario.Scenario{tc.sc}, "")
		if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want ErrInvalid mentioning %q", name, err, tc.want)
		}
	}

	none := okScenario("none")
	none.Expect = &scenario.Expect{Stages: []string{}}
	if _, err := r.eng.SubmitScenarios(ctx, tid, authorActor, c.ID, []*scenario.Scenario{none}, ""); err != nil {
		t.Errorf("an expect of \"no stages\" says something: %v", err)
	}
	if _, err := r.eng.SubmitScenarios(ctx, tid, authorActor, c.ID, []*scenario.Scenario{okScenario("a", "K1", "K2"), okScenario("b")}, ""); err != nil {
		t.Fatal(err)
	}
	// A duplicate, inside a batch or against what is there, refuses the whole
	// batch and stores none of it.
	for _, batch := range [][]*scenario.Scenario{{okScenario("a")}, {okScenario("new"), okScenario("new")}, {okScenario("fresh"), okScenario("b")}} {
		if _, err := r.eng.SubmitScenarios(ctx, tid, authorActor, c.ID, batch, ""); !errors.Is(err, ErrInvalid) {
			t.Errorf("duplicate %v: %v", batch[0].Name, err)
		}
	}
	got, _ := r.eng.Case(ctx, tid, authorActor, c.ID)
	if len(got.Scenarios) != 3 {
		t.Fatalf("%d scenarios stored, want 3 (a refused batch stores nothing)", len(got.Scenarios))
	}
	if s := got.Scenarios[1]; s.By != "alice" || s.At.IsZero() || s.Scenario.Name != "a" {
		t.Errorf("stored entry = %+v", s)
	}

	// A criterion added after the freeze can be named at once.
	if _, err := r.eng.AddCriteria(ctx, tid, authorActor, c.ID, []string{"late"}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := r.eng.SubmitScenarios(ctx, tid, authorActor, c.ID, []*scenario.Scenario{okScenario("late", "K3")}, ""); err != nil {
		t.Errorf("a late criterion: %v", err)
	}
	// A closed case takes nothing.
	if _, err := r.eng.CloseCase(ctx, tid, publisherActor, c.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.eng.SubmitScenarios(ctx, tid, authorActor, c.ID, []*scenario.Scenario{okScenario("after")}, ""); !errors.Is(err, ErrState) {
		t.Errorf("closed: %v", err)
	}
}

func TestAuthoring_AgentThatCanWriteCodeDoesNotWriteScenarios(t *testing.T) {
	r := newRig(t, nil)
	ctx, tid := context.Background(), r.tenant.ID
	c := r.confirmedCase()
	owner := r.defineWF("owner", `return 1;`)
	inst := r.startInstance(owner.ID, `null`)
	writer := r.defineAgent("writer", "m", "markdown")
	coder := r.defineAgent("coder", "m", "author")
	// The pack list is stored as given: the engine of PR5 resolves it, this
	// one only reads the definition's own list.
	asWriter := Actor{Name: agentActorPrefix + r.childOf(inst, writer), Roles: []string{AuthorRole}}
	asCoder := Actor{Name: agentActorPrefix + r.childOf(inst, coder), Roles: []string{AuthorRole}}

	if _, err := r.eng.SubmitScenarios(ctx, tid, asCoder, c.ID, []*scenario.Scenario{okScenario("a")}, ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("an agent with the author pack: %v", err)
	}
	if _, err := r.eng.SubmitScenarios(ctx, tid, asWriter, c.ID, []*scenario.Scenario{okScenario("a")}, ""); err != nil {
		t.Fatalf("the scenario writer: %v", err)
	}
	// Even the admin flag does not turn a coder into a scenario writer.
	asCoder.Admin = true
	if _, err := r.eng.SubmitScenarios(ctx, tid, asCoder, c.ID, []*scenario.Scenario{okScenario("b")}, ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("an admin-flagged coder: %v", err)
	}
	// An agent name that is no agent is no caller.
	ghost := Actor{Name: agentActorPrefix + uuid.NewString(), Roles: []string{AuthorRole}}
	if _, err := r.eng.SubmitScenarios(ctx, tid, ghost, c.ID, []*scenario.Scenario{okScenario("c")}, ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("an unknown agent: %v", err)
	}
}

func TestAuthoring_OpenIsIdempotentAndOwnedByTheParent(t *testing.T) {
	r := newRig(t, nil)
	ctx, tid := context.Background(), r.tenant.ID
	owner := r.defineWF("owner", `return 1;`)
	inst := r.startInstance(owner.ID, `null`)
	helper := r.defineAgent("helper", "m")
	caller := Actor{Name: agentActorPrefix + r.childOf(inst, helper), Roles: []string{AuthorRole}}

	spec := caseSpec("wf")
	spec.IdempotencyKey = "agent:1:2"
	first, err := r.eng.OpenCase(ctx, tid, caller, spec)
	if err != nil {
		t.Fatal(err)
	}
	if first.OwnerInstance != inst.ID {
		t.Errorf("owner = %q, want the caller's parent %s", first.OwnerInstance, inst.ID)
	}
	again, err := r.eng.OpenCase(ctx, tid, caller, spec)
	if err != nil || again.ID != first.ID {
		t.Fatalf("retry: %v, %s vs %s", err, again.ID, first.ID)
	}
	if n := r.count(`SELECT count(*) FROM authoring_cases`); n != 1 {
		t.Errorf("%d cases, want 1", n)
	}
	spec.DefinitionID = "other"
	if _, err := r.eng.OpenCase(ctx, tid, caller, spec); !errors.Is(err, ErrState) {
		t.Errorf("a key reused for another definition: %v", err)
	}
	// A person's case has no owner.
	if c := r.openCase(authorActor); c.OwnerInstance != "" {
		t.Errorf("a person's case has owner %q", c.OwnerInstance)
	}
}

func TestAuthoring_BaseVersionIsTheLatestAtOpen(t *testing.T) {
	r := newRig(t, nil)
	r.defineWF("wf", `return 1;`)
	r.defineWF("wf", `return 2;`)
	if c := r.openCase(authorActor); c.BaseVersion != 2 {
		t.Errorf("base version = %d, want 2", c.BaseVersion)
	}
}

func TestAuthoring_CrossTenantIs404(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	c := r.openCase(authorActor)
	other, _, err := r.eng.CreateTenant(ctx, "other")
	if err != nil {
		t.Fatal(err)
	}
	for name, err := range map[string]error{
		"case":    second(r.eng.Case(ctx, other.ID, rootActor, c.ID)),
		"revise":  second(r.eng.ReviseCriteria(ctx, other.ID, rootActor, c.ID, []string{"x"}, Interface{}, "")),
		"add":     second(r.eng.AddCriteria(ctx, other.ID, rootActor, c.ID, []string{"x"}, "")),
		"confirm": second(r.eng.ConfirmCriteria(ctx, other.ID, Actor{Name: "p", Roles: []string{PublisherRole}}, c.ID, c.CriteriaHash)),
		"submit":  second(r.eng.SubmitScenarios(ctx, other.ID, rootActor, c.ID, []*scenario.Scenario{okScenario("a")}, "")),
		"close":   second(r.eng.CloseCase(ctx, other.ID, rootActor, c.ID)),
		"garbage": second(r.eng.Case(ctx, r.tenant.ID, rootActor, "not-a-uuid")),
	} {
		if !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: %v, want ErrNotFound", name, err)
		}
	}
	if list, err := r.eng.Cases(ctx, other.ID, rootActor, ""); err != nil || len(list) != 0 {
		t.Errorf("the other tenant lists %d cases, %v", len(list), err)
	}
}

func second[T any](_ T, err error) error { return err }

func TestAuthoring_PrincipalRoleCombinations(t *testing.T) {
	r := newRig(t, nil)
	ctx, tid := context.Background(), r.tenant.ID
	for i, roles := range [][]string{{AuthorRole, PublisherRole}, {AuthorRole, ShadowRole}, {"simulator", AuthorRole, "x", PublisherRole}} {
		if _, _, err := r.eng.CreatePrincipal(ctx, tid, "p"+string(rune('a'+i)), roles); !errors.Is(err, ErrInvalid) {
			t.Errorf("%v: err = %v, want ErrInvalid", roles, err)
		}
	}
	for i, roles := range [][]string{{AuthorRole, "simulator"}, {PublisherRole, ShadowRole}, {PublisherRole}} {
		if _, _, err := r.eng.CreatePrincipal(ctx, tid, "ok"+string(rune('a'+i)), roles); err != nil {
			t.Errorf("%v: %v", roles, err)
		}
	}
	if _, _, err := r.eng.CreatePrincipal(ctx, tid, "agent:"+uuid.NewString(), nil); err == nil {
		t.Error("a principal named like an agent was created")
	}
}

// The confirmation wakes the instance that opened the case, exactly once, even
// when the confirmation is retried.
func TestAuthoring_ConfirmWakesTheOwnerOnce(t *testing.T) {
	r := newRig(t, nil)
	ctx, tid := context.Background(), r.tenant.ID
	r.defineWF("owner", `const p = signal("authoring.criteria"); return p;`)
	r.run()
	inst := r.startInstance("owner", `null`)
	r.waitStatus(inst.ID, StatusWaiting, wait)
	helper := r.defineAgent("helper", "m")
	caller := Actor{Name: agentActorPrefix + r.childOf(inst, helper), Roles: []string{AuthorRole}}
	c, err := r.eng.OpenCase(ctx, tid, caller, caseSpec("wf"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.eng.ConfirmCriteria(ctx, tid, publisherActor, c.ID, c.CriteriaHash); err != nil {
		t.Fatal(err)
	}
	got := r.waitStatus(inst.ID, StatusCompleted, wait)
	var payload struct{ Case, Hash string }
	if err := json.Unmarshal([]byte(r.outputOf(got)), &payload); err != nil || payload.Case != c.ID || payload.Hash != c.CriteriaHash {
		t.Fatalf("the workflow got %s (%v)", r.outputOf(got), err)
	}
	// Retried, concurrently and after: still one signal.
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := r.eng.ConfirmCriteria(ctx, tid, publisherActor, c.ID, c.CriteriaHash); err != nil {
				t.Errorf("retried confirm: %v", err)
			}
		}()
	}
	wg.Wait()
	if n := r.count(`SELECT count(*) FROM signals WHERE agent_id = $1`, inst.ID); n != 1 {
		t.Errorf("%d signals sent, want exactly 1", n)
	}
}

// An owner that does not wait for the name, or has ended, does not make the
// confirmation fail.
func TestAuthoring_ConfirmWithoutAListeningOwner(t *testing.T) {
	r := newRig(t, nil)
	ctx, tid := context.Background(), r.tenant.ID
	owner := r.defineWF("owner", `return 1;`)
	inst := r.startInstance(owner.ID, `null`)
	helper := r.defineAgent("helper", "m")
	caller := Actor{Name: agentActorPrefix + r.childOf(inst, helper), Roles: []string{AuthorRole}}
	c, err := r.eng.OpenCase(ctx, tid, caller, caseSpec("wf"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.eng.ConfirmCriteria(ctx, tid, publisherActor, c.ID, c.CriteriaHash); err != nil {
		t.Fatalf("an owner that declares no such signal: %v", err)
	}
	if n := r.count(`SELECT count(*) FROM signals WHERE agent_id = $1`, inst.ID); n != 0 {
		t.Errorf("%d signals for an instance that never waits for one", n)
	}
}

// The signal commits with the confirmation or not at all. A commit that fails
// after the signal was written must leave neither: a workflow told "confirmed"
// about a case that is not would go on to write code against criteria nobody
// froze.
func TestAuthoring_ConfirmSignalIsInTheSameTransaction(t *testing.T) {
	r := newRig(t, nil)
	ctx, tid := context.Background(), r.tenant.ID
	r.defineWF("owner", `const p = signal("authoring.criteria"); return p;`)
	inst := r.startInstance("owner", `null`)
	helper := r.defineAgent("helper", "m")
	caller := Actor{Name: agentActorPrefix + r.childOf(inst, helper), Roles: []string{AuthorRole}}
	c, err := r.eng.OpenCase(ctx, tid, caller, caseSpec("wf"))
	if err != nil {
		t.Fatal(err)
	}
	// A deferred constraint trigger fails at COMMIT, after every statement of
	// the transaction, the signal's included, has run.
	for _, q := range []string{
		`CREATE FUNCTION boom() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'commit refused'; END $$`,
		`CREATE CONSTRAINT TRIGGER boom AFTER UPDATE ON authoring_cases DEFERRABLE INITIALLY DEFERRED
		 FOR EACH ROW WHEN (NEW.status = 'confirmed') EXECUTE FUNCTION boom()`,
	} {
		if _, err := r.pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	// The instance must be waiting for the signal to be written at all.
	r.run()
	r.waitStatus(inst.ID, StatusWaiting, wait)
	if _, err := r.eng.ConfirmCriteria(ctx, tid, publisherActor, c.ID, c.CriteriaHash); err == nil {
		t.Fatal("the commit was meant to fail")
	}
	if n := r.count(`SELECT count(*) FROM signals WHERE agent_id = $1`, inst.ID); n != 0 {
		t.Errorf("%d signals survived a failed commit", n)
	}
	if got, _ := r.eng.Case(ctx, tid, rootActor, c.ID); got.Status != CaseCriteria {
		t.Errorf("case is %s after a failed commit", got.Status)
	}
}

func TestAuthoring_RetriedWritesAreTheSameWrite(t *testing.T) {
	r := newRig(t, nil)
	ctx, tid := context.Background(), r.tenant.ID
	c := r.openCase(authorActor)

	rev1, err := r.eng.ReviseCriteria(ctx, tid, authorActor, c.ID, []string{"one", "two"}, Interface{}, "rev-1")
	if err != nil {
		t.Fatal(err)
	}
	rev2, err := r.eng.ReviseCriteria(ctx, tid, authorActor, c.ID, []string{"one", "two"}, Interface{}, "rev-1")
	if err != nil || rev2.CriteriaHash != rev1.CriteriaHash || len(rev2.Criteria) != 2 {
		t.Fatalf("a retried revise: %+v, %v", rev2, err)
	}
	a1, err := r.eng.AddCriteria(ctx, tid, authorActor, c.ID, []string{"three"}, "add-1")
	if err != nil {
		t.Fatal(err)
	}
	a2, err := r.eng.AddCriteria(ctx, tid, authorActor, c.ID, []string{"three"}, "add-1")
	if err != nil || len(a2.Criteria) != 3 || a2.CriteriaHash != a1.CriteriaHash {
		t.Fatalf("a retried add: %d criteria, %v", len(a2.Criteria), err)
	}
	if _, err := r.eng.ConfirmCriteria(ctx, tid, publisherActor, c.ID, a1.CriteriaHash); err != nil {
		t.Fatal(err)
	}
	// After the confirmation the retry still says "it happened", and does not
	// run into the frozen case or add a flagged copy.
	a3, err := r.eng.AddCriteria(ctx, tid, authorActor, c.ID, []string{"three"}, "add-1")
	if err != nil || len(a3.Criteria) != 3 {
		t.Fatalf("a retried add after the confirmation: %d criteria, %v", len(a3.Criteria), err)
	}
	if _, err := r.eng.ReviseCriteria(ctx, tid, authorActor, c.ID, []string{"one", "two"}, Interface{}, "rev-1"); err != nil {
		t.Errorf("a retried revise after the confirmation: %v", err)
	}
	s1, err := r.eng.SubmitScenarios(ctx, tid, authorActor, c.ID, []*scenario.Scenario{okScenario("a")}, "sub-1")
	if err != nil {
		t.Fatal(err)
	}
	s2, err := r.eng.SubmitScenarios(ctx, tid, authorActor, c.ID, []*scenario.Scenario{okScenario("a")}, "sub-1")
	if err != nil || len(s2.Scenarios) != len(s1.Scenarios) {
		t.Fatalf("a retried submit: %d scenarios, %v", len(s2.Scenarios), err)
	}
	// Without a key the same submit is the duplicate it looks like.
	if _, err := r.eng.SubmitScenarios(ctx, tid, authorActor, c.ID, []*scenario.Scenario{okScenario("a")}, ""); !errors.Is(err, ErrInvalid) {
		t.Errorf("the same scenario without a key: %v", err)
	}
	// A key belongs to one case.
	other := r.openCase(authorActor)
	if _, err := r.eng.AddCriteria(ctx, tid, authorActor, other.ID, []string{"x"}, "add-1"); !errors.Is(err, ErrState) {
		t.Errorf("a key used on another case: %v", err)
	}
}

func TestAuthoring_ConcurrentOpenWithOneKeyIsOneCase(t *testing.T) {
	r := newRig(t, nil)
	ctx, tid := context.Background(), r.tenant.ID
	spec := caseSpec("wf")
	spec.IdempotencyKey = "same"
	var wg sync.WaitGroup
	ids := make([]string, 8)
	for i := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := r.eng.OpenCase(ctx, tid, authorActor, spec)
			if err != nil {
				t.Errorf("open: %v", err)
				return
			}
			ids[i] = c.ID
		}()
	}
	wg.Wait()
	for _, id := range ids {
		if id != ids[0] {
			t.Fatalf("ids = %v, want one", ids)
		}
	}
	if n := r.count(`SELECT count(*) FROM authoring_cases`); n != 1 {
		t.Errorf("%d cases", n)
	}
}

// What a person decided does not hang on the signal that tells a workflow
// about it, and no outside sender can take the engine's names.
func TestAuthoring_ConfirmDoesNotDependOnDelivery(t *testing.T) {
	r := newRig(t, nil)
	ctx, tid := context.Background(), r.tenant.ID
	r.defineWF("owner", `return signal("authoring.criteria");`)
	// No worker runs, so the instance never waits: a signal for it is only
	// buffered, and the buffer can be filled.
	inst := r.startInstance("owner", `null`)
	helper := r.defineAgent("helper", "m")
	caller := Actor{Name: agentActorPrefix + r.childOf(inst, helper), Roles: []string{AuthorRole}}
	c, err := r.eng.OpenCase(ctx, tid, caller, caseSpec("wf"))
	if err != nil {
		t.Fatal(err)
	}

	for _, spec := range []SignalSpec{
		{InstanceID: inst.ID, Name: "authoring.criteria"},
		{InstanceID: inst.ID, Name: "authoring.criteria", Source: "webhook"},
		{InstanceID: inst.ID, Name: "authoring.criteria", Source: SourceEngine},
		{InstanceID: inst.ID, Name: "authoring.criteria", IdempotencyKey: "authoring:" + c.ID + ":criteria"},
	} {
		if _, err := r.eng.Signal(ctx, tid, spec); !errors.Is(err, ErrInvalid) {
			t.Errorf("%+v: err = %v, want ErrInvalid", spec, err)
		}
	}
	// A key under the prefix is refused even with another name, so nobody can
	// pre-empt the engine's key with a conflicting message.
	r.defineWF("noisy", `return signal("noise");`)
	if _, err := r.eng.Signal(ctx, tid, SignalSpec{InstanceID: inst.ID, Name: "noise", IdempotencyKey: "authoring:x"}); !errors.Is(err, ErrInvalid) {
		t.Errorf("a reserved key: %v", err)
	}

	// Fill the buffer with signals the instance has not taken.
	for i := range maxBufferedSignals {
		if _, err := r.pool.Exec(ctx,
			`INSERT INTO signals (tenant_id, agent_id, name, payload, payload_hash, source, sent_by) VALUES ($1, $2, 'authoring.criteria', '{}', $3, 'api', 'x')`,
			tid, inst.ID, []byte{byte(i)}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := r.eng.ConfirmCriteria(ctx, tid, publisherActor, c.ID, c.CriteriaHash)
	if err != nil || got.Status != CaseConfirmed {
		t.Fatalf("confirm with a full buffer: %v, %s", err, got.Status)
	}
	if n := r.count(`SELECT count(*) FROM signals WHERE agent_id = $1 AND source = 'engine'`, inst.ID); n != 0 {
		t.Errorf("%d engine signals went into a full buffer", n)
	}
}

func TestAuthoring_ConfirmSignalSaysItIsTheEngines(t *testing.T) {
	r := newRig(t, nil)
	ctx, tid := context.Background(), r.tenant.ID
	r.defineWF("owner", `return signal("authoring.criteria");`)
	inst := r.startInstance("owner", `null`)
	helper := r.defineAgent("helper", "m")
	caller := Actor{Name: agentActorPrefix + r.childOf(inst, helper), Roles: []string{AuthorRole}}
	c, err := r.eng.OpenCase(ctx, tid, caller, caseSpec("wf"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.eng.ConfirmCriteria(ctx, tid, publisherActor, c.ID, c.CriteriaHash); err != nil {
		t.Fatal(err)
	}
	sigs := r.signals(inst.ID)
	if len(sigs) != 1 || sigs[0].Source != SourceEngine || sigs[0].SentBy != "pat" {
		t.Fatalf("signals = %+v", sigs)
	}
}

// A key names one request. Another kind of write, another body or another case
// is refused, and the engine does it so that the assistant's own calls get it
// too.
func TestAuthoring_KeyBoundToKindAndBody(t *testing.T) {
	r := newRig(t, nil)
	ctx, tid := context.Background(), r.tenant.ID
	c := r.openCase(authorActor)

	if _, err := r.eng.AddCriteria(ctx, tid, authorActor, c.ID, []string{"x"}, "k"); err != nil {
		t.Fatal(err)
	}
	if got, err := r.eng.AddCriteria(ctx, tid, authorActor, c.ID, []string{"x"}, "k"); err != nil || len(got.Criteria) != 3 {
		t.Fatalf("retry: %d criteria, %v", len(got.Criteria), err)
	}
	if _, err := r.eng.AddCriteria(ctx, tid, authorActor, c.ID, []string{"y"}, "k"); !errors.Is(err, ErrIdempotencyReuse) || !errors.Is(err, ErrState) {
		t.Errorf("other body: %v", err)
	}
	if _, err := r.eng.ReviseCriteria(ctx, tid, authorActor, c.ID, []string{"x"}, Interface{}, "k"); !errors.Is(err, ErrIdempotencyReuse) {
		t.Errorf("other kind: %v", err)
	}
	if _, err := r.eng.SubmitScenarios(ctx, tid, authorActor, c.ID, []*scenario.Scenario{okScenario("a")}, "k"); !errors.Is(err, ErrIdempotencyReuse) {
		t.Errorf("scenarios on an add key: %v", err)
	}

	spec := caseSpec("wf")
	spec.IdempotencyKey = "open-k"
	if _, err := r.eng.OpenCase(ctx, tid, authorActor, spec); err != nil {
		t.Fatal(err)
	}
	spec.Intent = "another intent"
	if _, err := r.eng.OpenCase(ctx, tid, authorActor, spec); !errors.Is(err, ErrIdempotencyReuse) {
		t.Errorf("open with another body: %v", err)
	}
	// A row from before the fingerprints (null columns) matches by case alone.
	if _, err := r.pool.Exec(ctx, `UPDATE authoring_writes SET kind = NULL, body_hash = NULL WHERE idem_key = 'k'`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.eng.AddCriteria(ctx, tid, authorActor, c.ID, []string{"y"}, "k"); err != nil {
		t.Errorf("an old key row: %v", err)
	}
}
