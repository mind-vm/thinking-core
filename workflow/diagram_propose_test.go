package workflow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/workflow/diagram"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// A case that carries nothing hashes as it did before diagram cases existed:
// a confirmation read under the old formula must still hold.
func TestCaseHash_CodeCaseIsByteIdentical(t *testing.T) {
	crit := []CaseCriterion{{ID: "K1", Text: "Über 10 000 EUR wird nie ohne Freigabe gebucht."}}
	iface := Interface{Roles: []string{"finance"}}
	b, err := json.Marshal(struct {
		Criteria  []CaseCriterion `json:"criteria"`
		Interface Interface       `json:"interface"`
	}{crit, iface})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(b)
	legacy := hex.EncodeToString(sum[:])
	const pinned = "3f51a555f239320a21e884d0bf964e2535e8cd3f26fbc3dfe3c01683a94ddbfc"
	if got := criteriaHash(crit, iface); got != legacy || got != pinned {
		t.Errorf("hash %s, legacy formula %s, pinned %s", got, legacy, pinned)
	}
	c := Case{Origin: OriginCode, Criteria: crit, Interface: iface, Scenarios: []CaseScenario{{Carried: true, Scenario: checkScenario(t, "x", 1, "klein")}}}
	if caseHash(c) != legacy {
		t.Error("a code case's hash changed because of a scenario")
	}
	// A diagram case with nothing carried is the same case.
	c.Origin, c.Scenarios = OriginDiagram, nil
	if caseHash(c) != legacy {
		t.Error("a diagram case with no carried scenario must hash as before")
	}
	c.Scenarios = []CaseScenario{{Carried: true, Scenario: checkScenario(t, "x", 1, "klein")}}
	if caseHash(c) == legacy {
		t.Error("a carried scenario is not in the hash")
	}
}

// diagramFlow is the edit of the fixture's threshold made by the admin, who
// holds no author role, with the case confirmed by a publisher.
type diagramFlow struct {
	*editRig
	res DiagramEditResult
}

func newDiagramFlow(t *testing.T) *diagramFlow {
	t.Helper()
	er := newEditRig(t)
	res, err := er.eng.EditDiagram(context.Background(), er.tenant.ID, rootActor, er.spec())
	if err != nil {
		t.Fatal(err)
	}
	return &diagramFlow{editRig: er, res: res}
}

func (f *diagramFlow) confirm() Case {
	f.t.Helper()
	c, err := f.eng.ConfirmCriteria(context.Background(), f.tenant.ID, publisherActor, f.res.Case.ID, f.res.Case.CriteriaHash)
	if err != nil {
		f.t.Fatal(err)
	}
	return c
}

func (f *diagramFlow) proposeEdit() Proposal {
	f.t.Helper()
	p, err := f.eng.ProposeDiagramDraft(context.Background(), f.tenant.ID, proposer, f.res.Case.ID, f.res.Edit.CodeHash, "")
	if err != nil {
		f.t.Fatal(err)
	}
	return p
}

func TestEditDiagram_NextNamesTheMissingStepAndWhoTakesIt(t *testing.T) {
	f := newDiagramFlow(t)
	want := "a publisher other than root confirms the criteria of case " + f.res.Case.ID + " (hash " + f.res.Case.CriteriaHash + "); carried scenarios this edit makes false are withdrawn before that, and an author who wrote none of the scenarios proposes the edit afterwards"
	if f.res.Next != want || f.res.Proposal != nil {
		t.Errorf("next = %q, proposal %v", f.res.Next, f.res.Proposal)
	}
}

func TestProposeDiagramDraft(t *testing.T) {
	f := newDiagramFlow(t)
	ctx, tid := context.Background(), f.tenant.ID

	// Nothing the case's rules ask is waived for an edit.
	if _, err := f.eng.ProposeDiagramDraft(ctx, tid, proposer, f.res.Case.ID, f.res.Edit.CodeHash, ""); !errors.Is(err, ErrState) || !strings.Contains(err.Error(), "not confirmed") {
		t.Errorf("unconfirmed case: %v", err)
	}
	f.confirm()
	if _, err := f.eng.ProposeDiagramDraft(ctx, tid, publisherActor, f.res.Case.ID, f.res.Edit.CodeHash, ""); !errors.Is(err, ErrForbidden) {
		t.Errorf("a publisher proposes: %v", err)
	}
	// bob wrote the carried scenarios, so bob does not propose the code they judge.
	if _, err := f.eng.ProposeDiagramDraft(ctx, tid, bobActor, f.res.Case.ID, f.res.Edit.CodeHash, ""); !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), `bob wrote scenario "gross"`) {
		t.Errorf("the scenario writer proposes: %v", err)
	}
	if _, err := f.eng.ProposeDiagramDraft(ctx, tid, proposer, f.res.Case.ID, "deadbeef", ""); !errors.Is(err, ErrState) || !strings.Contains(err.Error(), "holds a newer draft than the one you read") || regexp.MustCompile(`[0-9a-f]{64}`).MatchString(err.Error()) {
		t.Errorf("wrong hash: %v", err)
	}
	if _, err := f.eng.ProposeDiagramDraft(ctx, tid, proposer, f.res.Case.ID, "", ""); !errors.Is(err, ErrInvalid) {
		t.Errorf("no hash: %v", err)
	}

	p, err := f.eng.ProposeDiagramDraft(ctx, tid, proposer, f.res.Case.ID, f.res.Edit.CodeHash, "k1")
	if err != nil {
		t.Fatal(err)
	}
	if p.DiagramEdit != f.res.Edit.ID || p.CodeHash != f.res.Edit.CodeHash || p.BaseVersion != 2 || p.Agents["klassifizieren"] != 1 {
		t.Errorf("proposal = %+v", p)
	}
	again, err := f.eng.ProposeDiagramDraft(ctx, tid, proposer, f.res.Case.ID, f.res.Edit.CodeHash, "k1")
	if err != nil || again.ID != p.ID {
		t.Errorf("a retry: %v, %s vs %s", err, again.ID, p.ID)
	}
	if n := f.count(`SELECT count(*) FROM proposals WHERE case_id = $1`, f.res.Case.ID); n != 1 {
		t.Errorf("%d proposals, want 1", n)
	}

	// A draft someone wrote in the same case is an ordinary proposal.
	hand, err := f.eng.Propose(ctx, tid, proposer, f.res.Case.ID, draftJSON(t, checkCode, nil), "")
	if err != nil {
		t.Fatal(err)
	}
	var edit *string
	if err := f.pool.QueryRow(ctx, `SELECT diagram_edit::text FROM proposals WHERE id = $1`, hand.ID).Scan(&edit); err != nil || edit != nil {
		t.Errorf("a hand-written proposal's diagram_edit = %v (%v), want NULL", edit, err)
	}
	rv, err := f.eng.Review(ctx, tid, publisherActor, hand.ID)
	if err != nil || rv.Origin != DraftOriginCode || !rv.EditsNotInDraft || len(rv.Edits) != 1 {
		t.Errorf("review of the hand-written draft: origin %q edits %v (%v)", rv.Origin, rv.Edits, err)
	}
}

// A confirmed case with scenarios is ready the moment the edit is made, so the
// follow-up edit is proposed in its own request.
func TestEditDiagram_FollowUpOnAReadyCaseProposesInTheSameRequest(t *testing.T) {
	f := newDiagramFlow(t)
	f.confirm()
	s := f.spec(diagramEditAt(16))
	s.CaseID, s.CodeHash = f.res.Case.ID, f.res.Edit.CodeHash
	res := f.mustEdit(s)
	if res.Proposal == nil || res.Proposal.ProposedBy != "erin" || res.Proposal.DiagramEdit != res.Edit.ID || res.Proposal.Status != ProposalChecking {
		t.Fatalf("proposal = %+v", res.Proposal)
	}
	want := "proposal " + res.Proposal.ID + " is being checked; when it is ready, a publisher who did not edit or propose it reads the review and publishes it"
	if res.Next != want {
		t.Errorf("next = %q", res.Next)
	}
}

// The edit's author is not among the scenario writers when the scenarios are
// theirs: then the edit is recorded and the answer says what is missing.
func TestEditDiagram_FollowUpByAScenarioWriterIsNotProposed(t *testing.T) {
	f := newDiagramFlow(t)
	f.confirm()
	s := f.spec(diagramEditAt(16))
	s.CaseID, s.CodeHash = f.res.Case.ID, f.res.Edit.CodeHash
	res, err := f.eng.EditDiagram(context.Background(), f.tenant.ID, bobActor, s)
	if err != nil {
		t.Fatal(err)
	}
	want := "an author who wrote none of the scenarios of case " + f.res.Case.ID + " proposes the edit; bob wrote some of them and cannot"
	if res.Proposal != nil || res.Next != want {
		t.Errorf("proposal %v, next %q", res.Proposal, res.Next)
	}
}

const selfPublishMsg = "a principal that edited this workflow in the diagram does not publish it; ask another publisher"

// ADR-0034 keeps an author from publishing. An admin holds no author role,
// so without this an admin who made the edit could publish what another
// author proposed.
func TestPublish_TheEditorOfADiagramCaseDoesNotPublishIt(t *testing.T) {
	f := newDiagramFlow(t)
	ctx, tid := context.Background(), f.tenant.ID
	f.confirm()
	p := f.proposeEdit()

	_, err := f.eng.PublishProposal(ctx, tid, rootActor, p.ID)
	if !errors.Is(err, ErrForbidden) || !strings.HasSuffix(err.Error(), selfPublishMsg) {
		t.Errorf("the admin who edited publishes: %v, want ...%s", err, selfPublishMsg)
	}
	// Whatever state the proposal is in, the refusal is the same.
	p = f.checked(p)
	_, err = f.eng.PublishProposal(ctx, tid, rootActor, p.ID)
	if !errors.Is(err, ErrForbidden) || !strings.HasSuffix(err.Error(), selfPublishMsg) {
		t.Errorf("after the check: %v", err)
	}
	// The author rule still holds for the author who edited.
	_, err = f.eng.PublishProposal(ctx, tid, Actor{Name: "erin", Roles: []string{AuthorRole, PublisherRole}}, p.ID)
	if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "a principal that writes workflows does not publish them") {
		t.Errorf("the author who edited publishes: %v", err)
	}
	// Another publisher is not stopped by this rule: the proposal is blocked
	// (carried scenario "gross" fails at the new threshold), so it says so.
	_, err = f.eng.PublishProposal(ctx, tid, publisherP2, p.ID)
	if !errors.Is(err, ErrState) || !strings.Contains(err.Error(), "only a ready proposal is published") {
		t.Errorf("another publisher: %v", err)
	}
}

func TestReview_ShowsEditsRegressionsAndWithdrawn(t *testing.T) {
	f := newDiagramFlow(t)
	ctx, tid := context.Background(), f.tenant.ID
	f.confirm()
	p := f.checked(f.proposeEdit())
	if p.Status != ProposalBlocked {
		t.Fatalf("proposal is %s, want blocked: threshold 15 makes the scenario for 11 fail", p.Status)
	}
	rv, err := f.eng.Review(ctx, tid, publisherActor, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rv.Origin != DraftOriginDiagram || len(rv.Edits) != 1 || rv.Edits[0].Text != "Schwelle 10 → 15" || rv.Edits[0].By != "root" || rv.Edits[0].Via != ViaAPI {
		t.Errorf("origin %q edits %+v", rv.Origin, rv.Edits)
	}
	if len(rv.Regressions) != 1 || rv.Regressions[0].Scenario != "gross" || rv.Regressions[0].Story == "" {
		t.Errorf("regressions = %+v", rv.Regressions)
	}
	if len(rv.Changes.Edited) != 1 || len(rv.Withdrawn) != 0 {
		t.Errorf("changes %+v withdrawn %v", rv.Changes, rv.Withdrawn)
	}
}

func TestWithdrawScenarios(t *testing.T) {
	f := newDiagramFlow(t)
	ctx, tid, cid := context.Background(), f.tenant.ID, f.res.Case.ID
	before := f.res.Case.CriteriaHash

	if _, err := f.eng.WithdrawScenarios(ctx, tid, publisherActor, cid, []string{"gross"}); !errors.Is(err, ErrForbidden) {
		t.Errorf("a publisher withdraws: %v", err)
	}
	if _, err := f.eng.WithdrawScenarios(ctx, tid, editor, cid, nil); !errors.Is(err, ErrInvalid) {
		t.Errorf("no names: %v", err)
	}
	_, err := f.eng.WithdrawScenarios(ctx, tid, editor, cid, []string{"nope"})
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), `has no carried scenario "nope"; it has: gross, grenze, klein`) {
		t.Errorf("unknown name: %v", err)
	}
	// A scenario written for this case is not carried and is not withdrawn.
	if _, err := f.pool.Exec(ctx, `UPDATE authoring_cases SET scenarios = jsonb_set(scenarios::jsonb, '{0,carried}', 'false')::json WHERE id = $1`, cid); err != nil {
		t.Fatal(err)
	}
	_, err = f.eng.WithdrawScenarios(ctx, tid, editor, cid, []string{"gross"})
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "not carried from an earlier one") {
		t.Errorf("a scenario of the case's own: %v", err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE authoring_cases SET scenarios = jsonb_set(scenarios::jsonb, '{0,carried}', 'true')::json WHERE id = $1`, cid); err != nil {
		t.Fatal(err)
	}

	c, err := f.eng.WithdrawScenarios(ctx, tid, editor, cid, []string{"gross"})
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Scenarios) != 2 || len(c.Withdrawn) != 1 || c.Withdrawn[0].Name != "gross" || c.Withdrawn[0].By != "erin" || c.Withdrawn[0].At.IsZero() {
		t.Errorf("case = %+v", c)
	}
	if c.CriteriaHash == before || c.CriteriaHash != caseHash(c) {
		t.Errorf("hash %s after, %s before", c.CriteriaHash, before)
	}
	// A retry is the same withdrawal.
	again, err := f.eng.WithdrawScenarios(ctx, tid, editor, cid, []string{"gross"})
	if err != nil || len(again.Withdrawn) != 1 || again.CriteriaHash != c.CriteriaHash {
		t.Errorf("retry: %v %+v", err, again.Withdrawn)
	}

	// What a person read before the withdrawal is not what they confirm.
	if _, err := f.eng.ConfirmCriteria(ctx, tid, publisherActor, cid, before); !errors.Is(err, ErrCriteriaChanged) {
		t.Errorf("confirm with the old hash: %v", err)
	}
	if _, err := f.eng.ConfirmCriteria(ctx, tid, publisherActor, cid, c.CriteriaHash); err != nil {
		t.Fatal(err)
	}
	_, err = f.eng.WithdrawScenarios(ctx, tid, editor, cid, []string{"grenze"})
	if !errors.Is(err, ErrState) || !strings.Contains(err.Error(), "is confirmed; carried scenarios are withdrawn while the criteria are open") {
		t.Errorf("withdraw after confirmation: %v", err)
	}

	// The review says what no longer judges the draft.
	rp := f.checked(f.proposeEdit())
	rv, err := f.eng.Review(ctx, tid, publisherActor, rp.ID)
	if err != nil || len(rv.Withdrawn) != 1 || rv.Withdrawn[0].Name != "gross" || rv.Withdrawn[0].By != "erin" {
		t.Errorf("review withdrawn = %+v (%v)", rv.Withdrawn, err)
	}
	if len(rv.Regressions) != 0 {
		t.Errorf("a withdrawn scenario is a regression: %+v", rv.Regressions)
	}
}

func diagramEditAt(v int) diagram.Edit {
	return diagram.Edit{Op: "set_threshold", Node: "a/branch:groß", Value: json.RawMessage(strconv.Itoa(v))}
}

// With every carried scenario withdrawn nothing judges the draft, and a draft
// is checked by what scenarios show of it.
func TestProposeDiagramDraft_NeedsScenarios(t *testing.T) {
	f := newDiagramFlow(t)
	ctx, tid := context.Background(), f.tenant.ID
	c, err := f.eng.WithdrawScenarios(ctx, tid, editor, f.res.Case.ID, []string{"gross", "grenze", "klein"})
	if err != nil {
		t.Fatal(err)
	}
	if c.CriteriaHash != criteriaHash(c.Criteria, c.Interface) {
		t.Error("with nothing carried the hash is the plain one")
	}
	if _, err := f.eng.ConfirmCriteria(ctx, tid, publisherActor, c.ID, c.CriteriaHash); err != nil {
		t.Fatal(err)
	}
	_, err = f.eng.ProposeDiagramDraft(ctx, tid, proposer, c.ID, f.res.Edit.CodeHash, "")
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "has no scenarios yet") {
		t.Errorf("propose without scenarios: %v", err)
	}
}

// followUp is a second edit of the case, made on the code the first left.
func (f *diagramFlow) followUp(by Actor, last DiagramEdit, edit diagram.Edit) DiagramEditResult {
	f.t.Helper()
	s := f.spec(edit)
	s.CaseID, s.CodeHash = f.res.Case.ID, last.CodeHash
	res, err := f.eng.EditDiagram(context.Background(), f.tenant.ID, by, s)
	if err != nil {
		f.t.Fatal(err)
	}
	return res
}

// A revision holds the edits up to its own, and a newer edit replaces it:
// published later, the older draft would drop the newer edit.
func TestReview_AnOlderRevisionHoldsOnlyItsEditsAndIsSuperseded(t *testing.T) {
	f := newDiagramFlow(t)
	ctx, tid := context.Background(), f.tenant.ID
	f.confirm()
	rev1 := f.proposeEdit()
	res2 := f.followUp(editor, f.res.Edit, diagramEditAt(16))
	if res2.Proposal == nil {
		t.Fatalf("the follow-up on a confirmed case was not proposed: %s", res2.Next)
	}
	got, err := f.eng.Proposal(ctx, tid, rootActor, rev1.ID)
	if err != nil || got.Status != ProposalStale || got.Failure != "a newer diagram edit on this case replaced this draft" {
		t.Errorf("revision 1 is %s (%q), want stale with the reason (%v)", got.Status, got.Failure, err)
	}
	rv1, err := f.eng.Review(ctx, tid, publisherActor, rev1.ID)
	if err != nil || len(rv1.Edits) != 1 || rv1.Edits[0].Text != "Schwelle 10 → 15" {
		t.Errorf("review of revision 1: %+v (%v), want its one edit", rv1.Edits, err)
	}
	rv2, err := f.eng.Review(ctx, tid, publisherActor, res2.Proposal.ID)
	if err != nil || len(rv2.Edits) != 2 || rv2.Edits[1].Text != "Schwelle 15 → 16" {
		t.Errorf("review of revision 2: %+v (%v)", rv2.Edits, err)
	}
}

func TestConfirmCriteria_WhoShapedADiagramCaseDoesNotConfirmIt(t *testing.T) {
	er := newEditRig(t)
	ctx, tid := context.Background(), er.tenant.ID
	res := er.mustEdit(er.spec())
	// root follows up on erin's case: not its opener, so only the edit record
	// stands between root and confirming what root changed.
	s := er.spec(addControlling)
	s.CaseID, s.CodeHash = res.Case.ID, res.Edit.CodeHash
	res2, err := er.eng.EditDiagram(ctx, tid, rootActor, s)
	if err != nil {
		t.Fatal(err)
	}
	_, err = er.eng.ConfirmCriteria(ctx, tid, rootActor, res2.Case.ID, res2.Case.CriteriaHash)
	if !errors.Is(err, ErrForbidden) || !strings.HasSuffix(err.Error(), "root edited this workflow in the diagram or withdrew scenarios of this case; another person confirms its criteria") {
		t.Errorf("root confirms what root edited: %v", err)
	}
	// An admin who only withdrew a scenario shaped the case as well.
	if _, err := er.eng.WithdrawScenarios(ctx, tid, rootActor, res2.Case.ID, []string{"klein"}); err != nil {
		t.Fatal(err)
	}
	if _, err := er.pool.Exec(ctx, `DELETE FROM diagram_edits WHERE case_id = $1 AND by_name = 'root'`, res2.Case.ID); err != nil {
		t.Fatal(err)
	}
	c, _ := er.eng.Case(ctx, tid, rootActor, res2.Case.ID)
	if _, err := er.eng.ConfirmCriteria(ctx, tid, rootActor, c.ID, c.CriteriaHash); !errors.Is(err, ErrForbidden) {
		t.Errorf("root confirms after withdrawing: %v", err)
	}
	if _, err := er.eng.ConfirmCriteria(ctx, tid, publisherActor, c.ID, c.CriteriaHash); err != nil {
		t.Errorf("another publisher: %v", err)
	}
}

// The edit was valid; only the proposal of its draft was refused.
func TestEditDiagram_RefusedDraftStillStoresTheEdit(t *testing.T) {
	er := newEditRig(t)
	ctx, tid := context.Background(), er.tenant.ID
	// The base calls a pack the host no longer lists for proposals.
	if _, err := er.pool.Exec(ctx, `UPDATE definitions SET packs = '{markdown}' WHERE tenant_id = $1 AND id = 'wf' AND version = 2`, tid); err != nil {
		t.Fatal(err)
	}
	er.eng.opts.Authoring = &Authoring{Packs: []string{"other"}}
	res0, err := er.eng.EditDiagram(ctx, tid, rootActor, er.spec())
	if err != nil {
		t.Fatal(err)
	}
	f := &diagramFlow{editRig: er, res: res0}
	f.confirm()
	res := f.followUp(editor, f.res.Edit, diagramEditAt(16))
	if res.Proposal != nil || res.Edit.Seq != 2 {
		t.Fatalf("proposal %v, edit seq %d", res.Proposal, res.Edit.Seq)
	}
	if !strings.Contains(res.Next, `the pack "markdown" is not one a proposal may name; the host allows: other`) || !strings.HasPrefix(res.Next, "the edit is stored") {
		t.Errorf("next = %q", res.Next)
	}
	if n := f.count(`SELECT count(*) FROM diagram_edits WHERE case_id = $1`, f.res.Case.ID); n != 2 {
		t.Errorf("%d edits stored, want 2", n)
	}
}

func TestReview_AHandWrittenDraftShowsTheCasesEditsAndSaysTheyAreNotIn(t *testing.T) {
	f := newDiagramFlow(t)
	ctx, tid := context.Background(), f.tenant.ID
	f.confirm()
	hand, err := f.eng.Propose(ctx, tid, proposer, f.res.Case.ID, draftJSON(t, checkCode, nil), "")
	if err != nil {
		t.Fatal(err)
	}
	rv, err := f.eng.Review(ctx, tid, publisherActor, hand.ID)
	if err != nil || rv.Origin != DraftOriginCode || !rv.EditsNotInDraft || len(rv.Edits) != 1 || rv.Edits[0].Text != "Schwelle 10 → 15" {
		t.Errorf("origin %q, not in draft %v, edits %+v (%v)", rv.Origin, rv.EditsNotInDraft, rv.Edits, err)
	}
	ed := f.proposeEdit()
	if rv, err = f.eng.Review(ctx, tid, publisherActor, ed.ID); err != nil || rv.EditsNotInDraft {
		t.Errorf("an edit's own draft is flagged as not containing its edits: %v", err)
	}
}

func TestProposeDiagramDraft_OneProposalPerDraftAndFailsFastOnAStaleBase(t *testing.T) {
	f := newDiagramFlow(t)
	ctx, tid := context.Background(), f.tenant.ID
	f.confirm()
	first := f.proposeEdit()
	second, err := f.eng.ProposeDiagramDraft(ctx, tid, proposer, f.res.Case.ID, f.res.Edit.CodeHash, "")
	if err != nil || second.ID != first.ID {
		t.Errorf("a second request: %v, %s vs %s", err, second.ID, first.ID)
	}
	// Version 3 appears behind the case's back.
	if _, err := f.eng.PutDefinition(ctx, tid, Definition{ID: "wf", Kind: KindWorkflow, Code: baseCode, Agents: map[string]int{"klassifizieren": 1}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE proposals SET status = 'blocked' WHERE id = $1`, first.ID); err != nil {
		t.Fatal(err)
	}
	_, err = f.eng.ProposeDiagramDraft(ctx, tid, proposer, f.res.Case.ID, f.res.Edit.CodeHash, "")
	if !errors.Is(err, ErrState) || !strings.HasSuffix(err.Error(), "version 3 of wf was published since you loaded version 2; reload the diagram and edit again") {
		t.Errorf("stale base: %v", err)
	}
}

func TestSubmitScenarios_AWithdrawnNameIsNotReused(t *testing.T) {
	f := newDiagramFlow(t)
	ctx, tid, cid := context.Background(), f.tenant.ID, f.res.Case.ID
	c, err := f.eng.WithdrawScenarios(ctx, tid, editor, cid, []string{"gross"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.eng.ConfirmCriteria(ctx, tid, publisherActor, cid, c.CriteriaHash); err != nil {
		t.Fatal(err)
	}
	_, err = f.eng.SubmitScenarios(ctx, tid, bobActor, cid, []*scenario.Scenario{checkScenario(t, "gross", 11, "gross", "K1")}, "")
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), `scenario "gross": a scenario of that name was withdrawn from this case; pick another name for a new one`) {
		t.Errorf("resubmitting a withdrawn name: %v", err)
	}
}

func TestPublish_AnOpenerWithoutEditsGetsTheirOwnRefusal(t *testing.T) {
	f := newDiagramFlow(t)
	ctx, tid := context.Background(), f.tenant.ID
	f.confirm()
	p := f.proposeEdit()
	if _, err := f.pool.Exec(ctx, `UPDATE diagram_edits SET by_name = 'someone' WHERE case_id = $1`, f.res.Case.ID); err != nil {
		t.Fatal(err)
	}
	_, err := f.eng.PublishProposal(ctx, tid, rootActor, p.ID)
	if !errors.Is(err, ErrForbidden) || !strings.HasSuffix(err.Error(), "a principal that opened this diagram case does not publish it; ask another publisher") {
		t.Errorf("opener: %v", err)
	}
}

func TestCaseAndReviewTimesAreUTC(t *testing.T) {
	f := newDiagramFlow(t)
	ctx, tid, cid := context.Background(), f.tenant.ID, f.res.Case.ID
	// pgx returns timestamptz in time.Local, a zone distinct from UTC even on
	// a UTC host, so comparing the location catches the unnormalized value.
	wc, err := f.eng.WithdrawScenarios(ctx, tid, editor, cid, []string{"gross"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.eng.ConfirmCriteria(ctx, tid, publisherActor, cid, wc.CriteriaHash); err != nil {
		t.Fatal(err)
	}
	p := f.checked(f.proposeEdit())
	rv, err := f.eng.Review(ctx, tid, publisherActor, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rv.Edits) == 0 || len(rv.Withdrawn) == 0 {
		t.Fatalf("edits %d withdrawn %d", len(rv.Edits), len(rv.Withdrawn))
	}
	zone := func(name string, at time.Time) {
		if at.Location() != time.UTC {
			t.Errorf("%s is in zone %s, want UTC", name, at.Location())
		}
	}
	zone("edits[0].at", rv.Edits[0].At)
	zone("withdrawn[0].at", rv.Withdrawn[0].At)
	c, err := f.eng.Case(ctx, tid, publisherActor, cid)
	if err != nil {
		t.Fatal(err)
	}
	zone("case.created_at", c.CreatedAt)
	zone("case.updated_at", c.UpdatedAt)
	zone("case.confirmed_at", *c.ConfirmedAt)
	zone("withdrawn.at", c.Withdrawn[0].At)
	zone("proposal.created_at", rv.Proposal.CreatedAt)
	if rv.Proposal.CheckedAt == nil {
		t.Fatal("the checked proposal has no checked_at")
	}
	zone("proposal.checked_at", *rv.Proposal.CheckedAt)
	zone("edit.created_at", f.res.Edit.CreatedAt)
	for _, ev := range rv.Timeline {
		zone("timeline "+ev.Kind, ev.At)
	}
}
