package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/mind-vm/thinking-core/workflow/diagram"
)

// editRig is the authoring rig with version 2 of wf published through its case
// (so the case carried into an edit exists), approver roles in the tenant, and
// a newer klassifizieren than the one the base calls.
type editRig struct {
	*authoringRig
	v2   Definition
	edit diagram.Edit
}

var editor = Actor{Name: "erin", Roles: []string{AuthorRole}}

func newEditRig(t *testing.T) *editRig {
	t.Helper()
	ar := newAuthoringRig(t)
	ctx, tid := context.Background(), ar.tenant.ID
	for _, role := range []string{"finance", "controlling"} {
		if _, _, err := ar.eng.CreatePrincipal(ctx, tid, "approver-"+role, []string{role}); err != nil {
			t.Fatal(err)
		}
	}
	p := ar.readyProposal()
	if _, err := ar.eng.PublishProposal(ctx, tid, publisherActor, p.ID); err != nil {
		t.Fatal(err)
	}
	v2, err := ar.eng.GetDefinition(ctx, tid, "wf", 2)
	if err != nil {
		t.Fatal(err)
	}
	return &editRig{authoringRig: ar, v2: v2, edit: diagram.Edit{Op: "set_threshold", Node: "a/branch:groß", Value: json.RawMessage(`15`)}}
}

func (er *editRig) spec(edits ...diagram.Edit) DiagramEditSpec {
	if len(edits) == 0 {
		edits = []diagram.Edit{er.edit}
	}
	return DiagramEditSpec{DefinitionID: "wf", BaseVersion: 2, CodeHash: er.v2.CodeHash, Edits: edits, Via: ViaAPI}
}

func (er *editRig) mustEdit(spec DiagramEditSpec) DiagramEditResult {
	er.t.Helper()
	res, err := er.eng.EditDiagram(context.Background(), er.tenant.ID, editor, spec)
	if err != nil {
		er.t.Fatal(err)
	}
	return res
}

var addControlling = diagram.Edit{Op: "add_approval", Node: "/agent:klassifizieren", Position: "after", Role: "controlling", TTL: "2d", OnReject: json.RawMessage(`{"s":"abgelehnt"}`)}

func TestEditDiagram_Refusals(t *testing.T) {
	er := newEditRig(t)
	ctx, tid := context.Background(), er.tenant.ID

	// The assistant's name, with the right role: an edit is a person's.
	as := Actor{Name: agentActorPrefix + "6f9619ff-8b86-d011-b42d-00c04fc964ff", Roles: []string{AuthorRole}}
	if _, err := er.eng.EditDiagram(ctx, tid, as, er.spec()); !errors.Is(err, ErrForbidden) {
		t.Errorf("agent actor: %v, want ErrForbidden", err)
	}
	// A publisher decides, it does not write; a simulator does neither.
	for _, a := range []Actor{publisherActor, simulatorActor} {
		_, err := er.eng.EditDiagram(ctx, tid, a, er.spec())
		if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "editing a diagram needs the role author") {
			t.Errorf("%s: %v", a.Name, err)
		}
	}
	if _, err := er.eng.EditDiagram(ctx, tid, rootActor, er.spec()); err != nil {
		t.Errorf("admin: %v", err)
	}

	// The base moved on while the caller looked at version 1.
	s := er.spec()
	s.BaseVersion = 1
	_, err := er.eng.EditDiagram(ctx, tid, editor, s)
	want := "version 2 of wf was published since you loaded version 1; reload the diagram and edit again"
	if !errors.Is(err, ErrState) || !strings.HasSuffix(err.Error(), want) {
		t.Errorf("stale base: %v, want ...%s", err, want)
	}

	s = er.spec()
	s.CodeHash = CodeHash(baseCode)
	_, err = er.eng.EditDiagram(ctx, tid, editor, s)
	if !errors.Is(err, ErrState) || !strings.Contains(err.Error(), "is not the code you edited") || regexp.MustCompile(`[0-9a-f]{64}`).MatchString(err.Error()) {
		t.Errorf("wrong code hash: %v", err)
	}

	for name, mod := range map[string]func(*DiagramEditSpec){
		"no edits":   func(s *DiagramEditSpec) { s.Edits = nil },
		"no hash":    func(s *DiagramEditSpec) { s.CodeHash = "" },
		"no via":     func(s *DiagramEditSpec) { s.Via = "" },
		"bad via":    func(s *DiagramEditSpec) { s.Via = "mail" },
		"no id":      func(s *DiagramEditSpec) { s.DefinitionID = "" },
		"11 edits":   func(s *DiagramEditSpec) { s.Edits = slices.Repeat([]diagram.Edit{er.edit}, 11) },
		"a long key": func(s *DiagramEditSpec) { s.IdempotencyKey = strings.Repeat("k", maxIdempotencyKey+1) },
	} {
		s := er.spec()
		mod(&s)
		if _, err := er.eng.EditDiagram(ctx, tid, editor, s); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v, want ErrInvalid", name, err)
		}
	}
	s = er.spec()
	s.DefinitionID, s.BaseVersion = "nope", 1
	if _, err := er.eng.EditDiagram(ctx, tid, editor, s); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown workflow: %v", err)
	}
	s = er.spec()
	s.BaseVersion = 3
	if _, err := er.eng.EditDiagram(ctx, tid, editor, s); !errors.Is(err, ErrNotFound) {
		t.Errorf("a version from the future: %v", err)
	}

	// Nothing above left a case behind except the admin's one successful edit.
	if n := er.count(`SELECT count(*) FROM authoring_cases WHERE origin = 'diagram'`); n != 1 {
		t.Errorf("%d diagram cases, want the admin's one", n)
	}
}

func TestEditDiagram_UnknownRoleListsTheRoles(t *testing.T) {
	er := newEditRig(t)
	bad := addControlling
	bad.Role = "nobody"
	_, err := er.eng.EditDiagram(context.Background(), er.tenant.ID, editor, er.spec(bad))
	var ee *diagram.EditError
	if !errors.As(err, &ee) || ee.Code != "unknown_role" || ee.Index != 0 {
		t.Fatalf("err = %v, want an unknown_role EditError at edit 0", err)
	}
	if ee.Message != `there is no role "nobody"; the roles are controlling, finance; pick one of them` {
		t.Errorf("the message must list the roles that exist, got: %s", ee.Message)
	}
	if n := er.count(`SELECT count(*) FROM diagram_edits`); n != 0 {
		t.Errorf("%d edit rows after a refusal", n)
	}
}

// The case an edit opens carries what the base version was published with:
// the criteria with their ids, the interface and the scenarios by their
// writers. The confirmation is not carried.
func TestEditDiagram_CarriesTheBasesCase(t *testing.T) {
	er := newEditRig(t)
	ctx, tid := context.Background(), er.tenant.ID
	src, err := er.eng.Case(ctx, tid, rootActor, er.kase.ID)
	if err != nil || src.Status != CaseClosed || src.ConfirmedBy == "" {
		t.Fatalf("source case = %+v (%v)", src, err)
	}

	res := er.mustEdit(er.spec())
	c := res.Case
	if c.Origin != OriginDiagram || c.Status != CaseCriteria || c.CarriedFrom != src.ID || c.BaseVersion != 2 || c.DefinitionID != "wf" || c.OpenedBy != "erin" {
		t.Fatalf("case = %+v", c)
	}
	if c.ConfirmedBy != "" || c.ConfirmedAt != nil {
		t.Errorf("the confirmation was carried: %s %v", c.ConfirmedBy, c.ConfirmedAt)
	}
	if len(c.Criteria) != 2 || c.Criteria[0].ID != "K1" || c.Criteria[1].ID != "K2" ||
		c.Criteria[0].Text != src.Criteria[0].Text || c.Criteria[1].Text != src.Criteria[1].Text {
		t.Errorf("criteria = %+v, want the source's with their ids", c.Criteria)
	}
	// The criteria and the interface are the source's, and the hash also covers
	// the scenarios carried along, so it is not the source's.
	if c.CriteriaHash != caseHash(c) || c.CriteriaHash == src.CriteriaHash || criteriaHash(c.Criteria, c.Interface) != src.CriteriaHash {
		t.Errorf("hash %s: it covers what the case holds and the carried scenarios' names", c.CriteriaHash)
	}
	if got, want := compactJSON(t, c.Interface), compactJSON(t, src.Interface); got != want {
		t.Errorf("interface = %s, want %s", got, want)
	}
	var names []string
	for _, s := range c.Scenarios {
		names = append(names, s.Scenario.Name)
		if s.By != "bob" || !s.Carried {
			t.Errorf("scenario %s: by %q carried %v, want its writer bob and carried", s.Scenario.Name, s.By, s.Carried)
		}
	}
	if !slices.Equal(names, []string{"gross", "grenze", "klein"}) {
		t.Errorf("scenarios = %v", names)
	}
	if !strings.HasPrefix(c.Intent, "Änderung im Diagramm von wf (Version 2):") {
		t.Errorf("intent = %q", c.Intent)
	}
	if got, want := c.Intent, "Änderung im Diagramm von wf (Version 2):\n- Schwelle (a/branch:groß): 10 → 15"; got != want {
		t.Errorf("intent = %q, want %q", got, want)
	}
	if len(res.Edit.Steps) != 1 || len(res.Edit.Warnings) != 0 || len(res.Changes.Edited) != 1 || len(res.Changes.Added) != 0 {
		t.Errorf("steps %+v, warnings %v, changes %+v", res.Edit.Steps, res.Edit.Warnings, res.Changes)
	}

	// The record: who, through what, which code.
	e := res.Edit
	if e.Seq != 1 || e.By != "erin" || e.Via != ViaAPI || e.BaseCodeHash != er.v2.CodeHash || e.CodeHash == e.BaseCodeHash || e.CaseID != c.ID {
		t.Errorf("edit = %+v", e)
	}
	// The source case is as it was.
	if again, _ := er.eng.Case(ctx, tid, rootActor, src.ID); again.Status != CaseClosed || len(again.Scenarios) != 3 || again.Scenarios[0].Carried {
		t.Errorf("source case changed: %+v", again)
	}
	// Carried scenarios are the case's own, so they join the proposal like any:
	// a second edit of the same base carries them again, not the first copy's.
	res2 := er.mustEdit(er.spec(diagram.Edit{Op: "set_threshold", Node: "a/branch:groß", Value: json.RawMessage(`16`)}))
	if res2.Case.ID == c.ID || res2.Case.CarriedFrom != src.ID {
		t.Errorf("second edit of the base: case %s carried from %s", res2.Case.ID, res2.Case.CarriedFrom)
	}
}

func compactJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A version put without a case has nothing to carry: the case starts empty and
// takes the ordinary loop.
func TestEditDiagram_BaseWithoutACase(t *testing.T) {
	ar := newAuthoringRig(t)
	ctx, tid := context.Background(), ar.tenant.ID
	v1, err := ar.eng.GetDefinition(ctx, tid, "wf", 1)
	if err != nil {
		t.Fatal(err)
	}
	res, err := ar.eng.EditDiagram(ctx, tid, editor, DiagramEditSpec{
		DefinitionID: "wf", BaseVersion: 1, CodeHash: v1.CodeHash, Via: ViaCLI,
		Edits: []diagram.Edit{{Op: "set_threshold", Node: "a/branch:groß", Value: json.RawMessage(`30`)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	c := res.Case
	if len(c.Criteria) != 0 || len(c.Scenarios) != 0 || c.CarriedFrom != "" || c.Status != CaseCriteria || c.Origin != OriginDiagram {
		t.Errorf("case = %+v, want an empty diagram case", c)
	}
	if res.Edit.Via != ViaCLI {
		t.Errorf("via = %s", res.Edit.Via)
	}
}

// The draft calls the agent versions the base calls. Resolving them again
// would take the latest, and a threshold edit would swap the classifier.
func TestEditDiagram_DraftKeepsTheBasesPins(t *testing.T) {
	ar := newAuthoringRig(t)
	ctx, tid := context.Background(), ar.tenant.ID
	if _, err := ar.eng.PutDefinition(ctx, tid, Definition{ID: "klassifizieren", Model: "m", OutputSchema: json.RawMessage(classifierSchema)}); err != nil {
		t.Fatal(err)
	}
	v1, _ := ar.eng.GetDefinition(ctx, tid, "wf", 1)
	res, err := ar.eng.EditDiagram(ctx, tid, editor, DiagramEditSpec{
		DefinitionID: "wf", BaseVersion: 1, CodeHash: v1.CodeHash, Via: ViaAPI,
		Edits: []diagram.Edit{{Op: "set_threshold", Node: "a/branch:groß", Value: json.RawMessage(`30`)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	draft, err := ParseDraft(res.Edit.Definition)
	if err != nil {
		t.Fatal(err)
	}
	if draft.Agents["klassifizieren"] != 1 || len(draft.Agents) != 1 {
		t.Errorf("draft agents = %v, want klassifizieren@1 as the base pins it", draft.Agents)
	}
	if !strings.Contains(draft.Code, "k.n > 30") || draft.Code == v1.Code {
		t.Errorf("draft code = %q", draft.Code)
	}
	var stored string
	if err := ar.pool.QueryRow(ctx, `SELECT definition::text FROM diagram_edits WHERE id = $1`, res.Edit.ID).Scan(&stored); err != nil || !strings.Contains(stored, `klassifizieren@1`) {
		t.Errorf("stored definition = %s (%v)", stored, err)
	}
}

func TestEditDiagram_Idempotent(t *testing.T) {
	er := newEditRig(t)
	ctx, tid := context.Background(), er.tenant.ID
	s := er.spec()
	s.IdempotencyKey = "edit-1"
	first := er.mustEdit(s)
	again, err := er.eng.EditDiagram(ctx, tid, editor, s)
	if err != nil || again.Edit.ID != first.Edit.ID || again.Case.ID != first.Case.ID {
		t.Fatalf("retry: %v, edit %s case %s, want %s %s", err, again.Edit.ID, again.Case.ID, first.Edit.ID, first.Case.ID)
	}
	if n := er.count(`SELECT count(*) FROM diagram_edits`); n != 1 {
		t.Errorf("%d edit rows after a retry", n)
	}
	if n := er.count(`SELECT count(*) FROM authoring_cases WHERE origin = 'diagram'`); n != 1 {
		t.Errorf("%d diagram cases after a retry", n)
	}
	// The retry's answer is yes even after another version came in.
	if _, err := er.eng.PutDefinition(ctx, tid, Definition{ID: "wf", Kind: KindWorkflow, Code: baseCode, Agents: map[string]int{"klassifizieren": 1}}); err != nil {
		t.Fatal(err)
	}
	if again, err = er.eng.EditDiagram(ctx, tid, editor, s); err != nil || again.Edit.ID != first.Edit.ID {
		t.Errorf("retry after a newer version: %v", err)
	}

	other := s
	other.Edits = []diagram.Edit{{Op: "set_threshold", Node: "a/branch:groß", Value: json.RawMessage(`99`)}}
	if _, err := er.eng.EditDiagram(ctx, tid, editor, other); !errors.Is(err, ErrIdempotencyReuse) {
		t.Errorf("same key, other body: %v, want ErrIdempotencyReuse", err)
	}
	if n := er.count(`SELECT count(*) FROM diagram_edits`); n != 1 {
		t.Errorf("%d edit rows after a reused key", n)
	}
}

func TestEditDiagram_FollowUp(t *testing.T) {
	er := newEditRig(t)
	ctx, tid := context.Background(), er.tenant.ID
	first := er.mustEdit(er.spec())
	follow := func(hash string, edits ...diagram.Edit) (DiagramEditResult, error) {
		return er.eng.EditDiagram(ctx, tid, editor, DiagramEditSpec{CaseID: first.Case.ID, CodeHash: hash, Edits: edits, Via: ViaAPI})
	}

	// Naming the base's hash, not the draft's, is an edit to code the caller
	// never saw.
	if _, err := follow(er.v2.CodeHash, er.edit); !errors.Is(err, ErrState) || !strings.Contains(err.Error(), "holds a newer draft than the one you read") || regexp.MustCompile(`[0-9a-f]{64}`).MatchString(err.Error()) {
		t.Errorf("follow-up on the base's hash: %v", err)
	}
	// Before confirmation a new role joins the interface and the hash moves.
	res, err := follow(first.Edit.CodeHash, addControlling)
	if err != nil {
		t.Fatal(err)
	}
	if res.Edit.Seq != 2 || res.Edit.BaseCodeHash != first.Edit.CodeHash || res.Case.ID != first.Case.ID {
		t.Errorf("follow-up = %+v", res.Edit)
	}
	if !slices.Contains(res.Case.Interface.Roles, "controlling") || res.Case.CriteriaHash == first.Case.CriteriaHash {
		t.Errorf("interface roles %v, hash unchanged = %v", res.Case.Interface.Roles, res.Case.CriteriaHash == first.Case.CriteriaHash)
	}
	if res.Case.CriteriaHash != caseHash(res.Case) {
		t.Errorf("the hash does not cover the merged interface")
	}
	// The draft keeps both edits.
	draft, _ := ParseDraft(res.Edit.Definition)
	if !strings.Contains(draft.Code, "k.n > 15") || !strings.Contains(draft.Code, `approve("controlling"`) {
		t.Errorf("draft code = %s", draft.Code)
	}

	// A person confirms; from then on a new role would change what they read.
	c, err := er.eng.ConfirmCriteria(ctx, tid, publisherActor, res.Case.ID, res.Case.CriteriaHash)
	if err != nil || c.Status != CaseConfirmed {
		t.Fatalf("confirm: %v", err)
	}
	_, err = follow(res.Edit.CodeHash, diagram.Edit{Op: "add_approval", Node: "/agent:klassifizieren", Position: "before", Role: "finance", TTL: "1d", OnReject: json.RawMessage(`{"s":"abgelehnt"}`)})
	if !errors.Is(err, ErrInterfaceChanged) || !errors.Is(err, ErrState) || !strings.Contains(err.Error(), "adds the approver role finance") {
		t.Errorf("new role on a confirmed case: %v", err)
	}
	if n := er.count(`SELECT count(*) FROM diagram_edits WHERE case_id = $1`, first.Case.ID); n != 2 {
		t.Errorf("%d edits, want 2: the refused one left nothing", n)
	}
	// An edit that adds no role is fine on a confirmed case.
	if res, err = follow(res.Edit.CodeHash, diagram.Edit{Op: "set_threshold", Node: "a/branch:groß", Value: json.RawMessage(`17`)}); err != nil || res.Edit.Seq != 3 {
		t.Errorf("threshold on a confirmed case: %v", err)
	}

	// Closed, and not a diagram case at all.
	if _, err := er.eng.CloseCase(ctx, tid, rootActor, first.Case.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := follow(res.Edit.CodeHash, er.edit); !errors.Is(err, ErrState) || !strings.Contains(err.Error(), "is closed") {
		t.Errorf("closed case: %v", err)
	}
	code := er.openCase(authorActor)
	_, err = er.eng.EditDiagram(ctx, tid, editor, DiagramEditSpec{CaseID: code.ID, CodeHash: er.v2.CodeHash, Edits: []diagram.Edit{er.edit}, Via: ViaAPI})
	if !errors.Is(err, ErrState) || !strings.Contains(err.Error(), "is not a diagram case") {
		t.Errorf("case of origin code: %v", err)
	}
	_, err = er.eng.EditDiagram(ctx, tid, editor, DiagramEditSpec{CaseID: code.ID, DefinitionID: "other", CodeHash: "x", Edits: []diagram.Edit{er.edit}, Via: ViaAPI})
	if err == nil {
		t.Errorf("a case of another workflow was edited")
	}
}

// The base moving on makes a follow-up as stale as a first edit.
func TestEditDiagram_FollowUpOnAStaleCase(t *testing.T) {
	er := newEditRig(t)
	ctx, tid := context.Background(), er.tenant.ID
	first := er.mustEdit(er.spec())
	if _, err := er.eng.PutDefinition(ctx, tid, Definition{ID: "wf", Kind: KindWorkflow, Code: baseCode, Agents: map[string]int{"klassifizieren": 1}}); err != nil {
		t.Fatal(err)
	}
	_, err := er.eng.EditDiagram(ctx, tid, editor, DiagramEditSpec{CaseID: first.Case.ID, CodeHash: first.Edit.CodeHash, Edits: []diagram.Edit{er.edit}, Via: ViaAPI})
	if !errors.Is(err, ErrState) || !strings.Contains(err.Error(), "version 3 of wf was published since you loaded version 2") {
		t.Errorf("follow-up after a newer version: %v", err)
	}
}

// The scenario writer reads the interface, not the code, so a role the diagram
// gained must already be among its names when the case opens.
func TestEditDiagram_NewRoleJoinsTheInterface(t *testing.T) {
	er := newEditRig(t)
	res := er.mustEdit(er.spec(addControlling))
	if !slices.Contains(res.Case.Interface.Roles, "controlling") {
		t.Errorf("interface roles = %v", res.Case.Interface.Roles)
	}
	if res.Case.CriteriaHash != caseHash(res.Case) {
		t.Errorf("the hash does not cover the merged interface")
	}
	src, _ := er.eng.Case(context.Background(), er.tenant.ID, rootActor, er.kase.ID)
	if res.Case.CriteriaHash == src.CriteriaHash {
		t.Errorf("a case with another interface kept the source's hash")
	}
	if len(res.Changes.Added) != 2 {
		t.Errorf("added = %+v, want the approval and its end", res.Changes.Added)
	}
}

// Apply reads a zero bound as "none", so EditDiagram must hand it the engine's
// real ones; otherwise an approval could be given a ttl the runtime refuses.
func TestEditDiagram_PassesTheEnginesDeadlineBounds(t *testing.T) {
	er := newEditRig(t)
	long := addControlling
	long.TTL = "400d"
	_, err := er.eng.EditDiagram(context.Background(), er.tenant.ID, editor, er.spec(long))
	var ee *diagram.EditError
	if !errors.As(err, &ee) || ee.Code != "bad_duration" {
		t.Fatalf("err = %v, want bad_duration", err)
	}
}

func TestEditDiagram_NewEditNamesItsBaseVersion(t *testing.T) {
	er := newEditRig(t)
	s := er.spec()
	s.BaseVersion = 0
	_, err := er.eng.EditDiagram(context.Background(), er.tenant.ID, editor, s)
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "name the base version you loaded") {
		t.Errorf("err = %v", err)
	}
}

// The copy is confirmed afresh as a whole, so a criterion the source added
// after its freeze is an ordinary criterion of the copy.
func TestEditDiagram_CarriedCriteriaAreNotAddedAfterFreeze(t *testing.T) {
	er := newEditRig(t)
	ctx := context.Background()
	if _, err := er.pool.Exec(ctx, `UPDATE authoring_cases SET criteria = (SELECT json_agg(jsonb_set(k::jsonb, '{added_after_freeze}', 'true'::jsonb)) FROM json_array_elements(criteria) k) WHERE id = $1`, er.kase.ID); err != nil {
		t.Fatal(err)
	}
	src, _ := er.eng.Case(ctx, er.tenant.ID, rootActor, er.kase.ID)
	if !src.Criteria[1].AddedAfterFreeze {
		t.Fatal("fixture: the source criterion is not marked")
	}
	res := er.mustEdit(er.spec())
	for _, k := range res.Case.Criteria {
		if k.AddedAfterFreeze {
			t.Errorf("criterion %s kept added_after_freeze", k.ID)
		}
	}
}

// A follow-up that merges a role goes through the same bounds as any
// interface.
func TestEditDiagram_FollowUpInterfaceStaysBounded(t *testing.T) {
	er := newEditRig(t)
	ctx := context.Background()
	first := er.mustEdit(er.spec())
	roles := make([]string, maxInterfaceNames)
	for i := range roles {
		roles[i] = "r" + strings.Repeat("x", i%5) + string(rune('a'+i%26)) + string(rune('a'+i/26))
	}
	b, _ := json.Marshal(Interface{Agents: []string{}, Signals: []string{}, Stages: []string{}, Roles: roles, Effects: []string{}})
	if _, err := er.pool.Exec(ctx, `UPDATE authoring_cases SET interface = $2::json WHERE id = $1`, first.Case.ID, string(b)); err != nil {
		t.Fatal(err)
	}
	_, err := er.eng.EditDiagram(ctx, er.tenant.ID, editor, DiagramEditSpec{CaseID: first.Case.ID, CodeHash: first.Edit.CodeHash, Edits: []diagram.Edit{addControlling}, Via: ViaAPI})
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "interface.roles lists 101 names, over the 100 allowed") {
		t.Errorf("err = %v", err)
	}
}

func TestDiagramIntent_NeverExceedsTheBound(t *testing.T) {
	base := Definition{ID: "wf", Version: 3}
	var steps []diagram.Step
	for i := 0; i < 10; i++ {
		steps = append(steps, diagram.Step{Op: "set_threshold", Node: strings.Repeat("ä", 150) + "/branch:" + strings.Repeat("x", 300), Label: "Schwelle", Was: "1", Now: "2"})
	}
	got := diagramIntent(base, steps)
	if len(got) > maxIntentBytes || !strings.HasSuffix(got, "\n…") || !utf8.ValidString(got) {
		t.Errorf("intent is %d bytes, ends %q", len(got), got[len(got)-8:])
	}
	huge := diagramIntent(base, []diagram.Step{{Node: strings.Repeat("ä", 5000), Label: "x"}})
	if len(huge) > maxIntentBytes || !utf8.ValidString(huge) {
		t.Errorf("one huge step: %d bytes", len(huge))
	}
}

// An edit names a case of its own tenant: the database refuses the mix.
func TestDiagramEdits_RefuseAnotherTenantsCase(t *testing.T) {
	er := newEditRig(t)
	ctx := context.Background()
	res := er.mustEdit(er.spec())
	other, _, err := er.eng.CreateTenant(ctx, "other")
	if err != nil {
		t.Fatal(err)
	}
	_, err = er.pool.Exec(ctx, `INSERT INTO diagram_edits (tenant_id, case_id, seq, by_name, via, base_code_hash, code_hash, request, applied, definition)
		VALUES ($1, $2, 9, 'x', 'api', 'a', 'b', '{}', '{}', '{}')`, other.ID, res.Case.ID)
	if err == nil {
		t.Fatal("an edit of tenant B named a case of tenant A")
	}
}

// LatestDiagramEdit is the newest edit by seq, for author, publisher and admin;
// a simulator alone, another tenant, a plain case and an empty diagram case each
// get their own answer.
func TestLatestDiagramEdit(t *testing.T) {
	er := newEditRig(t)
	ctx, tid := context.Background(), er.tenant.ID
	first := er.mustEdit(er.spec())
	second := er.mustEdit(DiagramEditSpec{CaseID: first.Case.ID, CodeHash: first.Edit.CodeHash, Via: ViaAPI,
		Edits: []diagram.Edit{{Op: "set_threshold", Node: "a/branch:groß", Value: json.RawMessage(`20`)}}})
	if second.Edit.Seq != 2 || second.Edit.CodeHash == first.Edit.CodeHash {
		t.Fatalf("second edit = seq %d, hash %s", second.Edit.Seq, second.Edit.CodeHash)
	}
	for name, a := range map[string]Actor{"author": editor, "publisher": publisherActor, "admin": {Name: "root", Admin: true}} {
		got, err := er.eng.LatestDiagramEdit(ctx, tid, a, first.Case.ID)
		if err != nil || got.ID != second.Edit.ID || got.CodeHash != second.Edit.CodeHash || got.Seq != 2 {
			t.Errorf("%s: %+v %v, want the second edit", name, got, err)
		}
	}
	_, err := er.eng.LatestDiagramEdit(ctx, tid, simulatorActor, first.Case.ID)
	if !errors.Is(err, ErrForbidden) || err.Error() != "workflow: forbidden: reading a diagram edit needs the role author or publisher" {
		t.Errorf("simulator: %v", err)
	}
	other, _, err := er.eng.CreateTenant(ctx, "other")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := er.eng.LatestDiagramEdit(ctx, other.ID, editor, first.Case.ID); !errors.Is(err, ErrNotFound) || err.Error() != "workflow: not found" {
		t.Errorf("other tenant: %v", err)
	}
	if _, err := er.eng.LatestDiagramEdit(ctx, tid, editor, "00000000-0000-4000-8000-000000000000"); !errors.Is(err, ErrNotFound) || err.Error() != "workflow: not found" {
		t.Errorf("unknown case: %v", err)
	}
	plain, err := er.eng.OpenCase(ctx, tid, authorActor, caseSpec("wf"))
	if err != nil {
		t.Fatal(err)
	}
	want := "workflow: not possible in the current state: case " + plain.ID + " is not a diagram case; propose a draft of your own"
	if _, err := er.eng.LatestDiagramEdit(ctx, tid, editor, plain.ID); !errors.Is(err, ErrState) || err.Error() != want {
		t.Errorf("plain case: %v, want %s", err, want)
	}
	if _, err := er.pool.Exec(ctx, `DELETE FROM diagram_edits WHERE case_id = $1`, first.Case.ID); err != nil {
		t.Fatal(err)
	}
	want = "workflow: not found: case " + first.Case.ID + " has no diagram edit; name the code hash, or edit first"
	if _, err := er.eng.LatestDiagramEdit(ctx, tid, editor, first.Case.ID); !errors.Is(err, ErrNotFound) || err.Error() != want {
		t.Errorf("no edits: %v, want %s", err, want)
	}
}

func TestNextAfterEdit_CriteriaBranches(t *testing.T) {
	carried := Case{ID: "c1", Status: CaseCriteria, OpenedBy: "root", CriteriaHash: "h1", Criteria: []CaseCriterion{{ID: "K1", Text: "x"}}}
	if got, want := nextAfterEdit(carried, "root", nil, ""), "a publisher other than root confirms the criteria of case c1 (hash h1)"; !strings.Contains(got, want) {
		t.Errorf("with criteria: %q lacks %q", got, want)
	}
	none := Case{ID: "c2", Status: CaseCriteria, OpenedBy: "root"}
	const tail = "; an author writes them first (revise_criteria, or PUT /v1/authoring/cases/c2/criteria), a publisher other than root confirms them, then an author other than erin writes the scenarios and an author who wrote none of them proposes the edit"
	if got, want := nextAfterEdit(none, "erin", nil, ""), "case c2 carries no criteria, because the base version was published without a case"+tail; got != want {
		t.Errorf("no case before:\n got %q\nwant %q", got, want)
	}
	// Criteria revised to empty on a case that did have a predecessor: the
	// publication story is not known to be the reason.
	none.CarriedFrom = "c0"
	if got, want := nextAfterEdit(none, "erin", nil, ""), "case c2 carries no criteria"+tail; got != want {
		t.Errorf("carried:\n got %q\nwant %q", got, want)
	}
}
