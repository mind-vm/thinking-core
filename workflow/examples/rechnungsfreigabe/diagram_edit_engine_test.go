package rechnungsfreigabe_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/workflow"
	"github.com/mind-vm/thinking-core/workflow/diagram"
	"github.com/mind-vm/thinking-core/workflow/examples/rechnungsfreigabe/host"
	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
	"github.com/mind-vm/thinking-core/workflow/internal/pgtest"
	"github.com/mind-vm/thinking-core/workflow/scenario"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mind-vm/thinking-core/llm"
)

var (
	alice = workflow.Actor{Name: "alice", Roles: []string{workflow.AuthorRole}}
	bob   = workflow.Actor{Name: "bob", Roles: []string{workflow.PublisherRole}}
	carol = workflow.Actor{Name: "carol", Roles: []string{workflow.AuthorRole}}
	sven  = workflow.Actor{Name: "sven", Roles: []string{workflow.AuthorRole}}
	root  = workflow.Actor{Name: "root", Admin: true}
)

// edited is the example as version 2, published through a case that sven wrote
// the scenarios of and carol proposed, so that a diagram edit of it carries
// them. Version 1 came in by definition put, with a cron trigger a publish
// must not lose.
type edited struct {
	t      *testing.T
	eng    *workflow.Engine
	pool   *pgxpool.Pool
	tenant string
	v2     workflow.Definition
}

func readFile(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// exampleDefinition is a definition file of the example with its code inline.
func exampleDefinition(t *testing.T, file string) json.RawMessage {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(readFile(t, file), &m); err != nil {
		t.Fatal(err)
	}
	if f, ok := m["code_file"].(string); ok {
		m["code"] = string(readFile(t, f))
		delete(m, "code_file")
	}
	b, _ := json.Marshal(m)
	return b
}

func newEdited(t *testing.T) *edited {
	t.Helper()
	pool := pgtest.New(t)
	srv := fakellm.New(t)
	client, err := llm.NewOpenAI(llm.Config{APIKey: "k", BaseURL: srv.URL, ChatModel: "m", MaxRetries: -1})
	if err != nil {
		t.Fatal(err)
	}
	caps, effects := host.New(host.Backend{})
	eng, err := workflow.New(workflow.Options{Pool: pool, LLM: client, Workers: 4, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Capabilities: caps, Effects: effects, Authoring: &workflow.Authoring{Packs: []string{"createInvoice", "notify"}}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	ten, _, err := eng.CreateTenant(ctx, "acme")
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.StartWorker(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = eng.StopAndCancel(c)
	})
	for name, role := range map[string]string{"fiona": "finance", "conny": "controlling"} {
		if _, _, err := eng.CreatePrincipal(ctx, ten.ID, name, []string{role}); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"klassifizieren.json", "anschreiben.json"} {
		def, err := workflow.ParseDraft(exampleDefinition(t, f))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := eng.PutDefinition(ctx, ten.ID, def); err != nil {
			t.Fatal(err)
		}
	}
	e := &edited{t: t, eng: eng, pool: pool, tenant: ten.ID}
	def, err := workflow.ParseDraft(exampleDefinition(t, "rechnungsfreigabe.json"))
	if err != nil {
		t.Fatal(err)
	}
	def.Triggers = workflow.Triggers{Cron: []workflow.CronTrigger{{Name: "monatsende", Schedule: "0 6 1 * *", Input: json.RawMessage(`{"auftrag":"Dauerauftrag"}`)}}}
	if _, err := eng.PutDefinition(ctx, ten.ID, def); err != nil {
		t.Fatal(err)
	}

	// The case that publishes version 2: the code of version 1 again, judged by
	// the shipped scenarios.
	c, err := eng.OpenCase(ctx, ten.ID, sven, workflow.OpenCaseSpec{DefinitionID: "rechnungsfreigabe",
		Intent: "Die Rechnungsfreigabe mit ihren Szenarien festhalten.", Criteria: criteriaTexts(),
		Interface: workflow.Interface{Agents: []string{"klassifizieren", "anschreiben"}, Stages: []string{"prüfung", "rechnung", "versand", "zahlung"}, Roles: []string{"finance"}, Effects: []string{"notify"}}})
	if err != nil {
		t.Fatal(err)
	}
	if c, err = eng.ConfirmCriteria(ctx, ten.ID, bob, c.ID, c.CriteriaHash); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.SubmitScenarios(ctx, ten.ID, sven, c.ID, shippedScenarios(t), ""); err != nil {
		t.Fatal(err)
	}
	p, err := eng.Propose(ctx, ten.ID, carol, c.ID, exampleDefinition(t, "rechnungsfreigabe.json"), "")
	if err != nil {
		t.Fatal(err)
	}
	if p = e.settle(p.ID); p.Status != workflow.ProposalReady {
		t.Fatalf("the example's own proposal is %s: %v %+v", p.Status, p.Failure, p.Check)
	}
	if _, err := eng.PublishProposal(ctx, ten.ID, bob, p.ID); err != nil {
		t.Fatal(err)
	}
	if e.v2, err = eng.GetDefinition(ctx, ten.ID, "rechnungsfreigabe", 2); err != nil {
		t.Fatal(err)
	}
	return e
}

func criteriaTexts() []string {
	out := make([]string, len(exampleCriteria))
	for i, k := range exampleCriteria {
		out[i] = k.Text
	}
	return out
}

func shippedScenarios(t *testing.T) []*scenario.Scenario {
	t.Helper()
	files, err := filepath.Glob("scenarios/*.yaml")
	if err != nil || len(files) == 0 {
		t.Fatalf("no scenarios: %v", err)
	}
	var out []*scenario.Scenario
	for _, f := range files {
		sc, err := scenario.Parse(readFile(t, f))
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, sc)
	}
	return out
}

// settle waits for the check job on the simulation queue to leave "checking".
func (e *edited) settle(id string) workflow.Proposal {
	e.t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for {
		p, err := e.eng.Proposal(context.Background(), e.tenant, root, id)
		if err != nil {
			e.t.Fatal(err)
		}
		if p.Status != workflow.ProposalChecking {
			return p
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("proposal %s still checking", id)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (e *edited) edit(by workflow.Actor, file string) workflow.DiagramEditResult {
	e.t.Helper()
	var edits []diagram.Edit
	if err := json.Unmarshal(readFile(e.t, filepath.Join("edits", file+".json")), &edits); err != nil {
		e.t.Fatal(err)
	}
	res, err := e.eng.EditDiagram(context.Background(), e.tenant, by, workflow.DiagramEditSpec{DefinitionID: "rechnungsfreigabe", BaseVersion: 2,
		CodeHash: e.v2.CodeHash, Edits: edits, Via: workflow.ViaAPI})
	if err != nil {
		e.t.Fatal(err)
	}
	return res
}

// proposeEdit is what follows an edit: another person confirms the copied
// criteria, and an author who wrote no scenario proposes.
func (e *edited) proposeEdit(res workflow.DiagramEditResult) (workflow.Proposal, workflow.Review) {
	e.t.Helper()
	ctx := context.Background()
	if _, err := e.eng.ConfirmCriteria(ctx, e.tenant, bob, res.Case.ID, res.Case.CriteriaHash); err != nil {
		e.t.Fatal(err)
	}
	p, err := e.eng.ProposeDiagramDraft(ctx, e.tenant, carol, res.Case.ID, res.Edit.CodeHash, "")
	if err != nil {
		e.t.Fatal(err)
	}
	p = e.settle(p.ID)
	rv, err := e.eng.Review(ctx, e.tenant, bob, p.ID)
	if err != nil {
		e.t.Fatal(err)
	}
	return p, rv
}

func regressionNames(rv workflow.Review) []string {
	out := []string{}
	for _, r := range rv.Regressions {
		out = append(out, r.Scenario)
	}
	return out
}

// Above 15 000 EUR instead of 10 000: the three scenarios that pin 12 500 EUR
// as "needs finance" now fail, and the review says so by name.
func TestDiagramEdit_ThresholdIsBlockedWithItsRegressions(t *testing.T) {
	e := newEdited(t)
	res := e.edit(alice, "schwelle_15000")
	if len(res.Changes.Edited) != 1 || len(res.Changes.Added) != 0 || res.Changes.Edited[0].Was != "10000" || res.Changes.Edited[0].Now != "15000" {
		t.Errorf("preview = %+v", res.Changes)
	}
	p, rv := e.proposeEdit(res)
	if p.Status != workflow.ProposalBlocked {
		t.Fatalf("proposal is %s, want blocked", p.Status)
	}
	if got, want := strings.Join(regressionNames(rv), ","), "freigabe_laeuft_ab,ueber_limit_abgelehnt,ueber_limit_freigegeben"; got != want {
		t.Errorf("regressions = %s, want %s", got, want)
	}
	if len(rv.Edits) != 1 || rv.Edits[0].Text != "Schwelle 10 000 → 15 000" || rv.Edits[0].By != "alice" || rv.Edits[0].Via != "api" {
		t.Errorf("edits = %+v", rv.Edits)
	}
	if len(rv.Changes.Edited) != 1 || rv.Origin != workflow.DraftOriginDiagram {
		t.Errorf("changes %+v origin %s", rv.Changes, rv.Origin)
	}
}

// The deadline is the only thing that moves, and every carried scenario still
// holds: the proposal is ready for a publisher.
func TestDiagramEdit_MahnfristIsReady(t *testing.T) {
	e := newEdited(t)
	res := e.edit(alice, "mahnfrist_45d")
	p, rv := e.proposeEdit(res)
	if p.Status != workflow.ProposalReady || len(rv.Blockers) != 0 || len(rv.Regressions) != 0 {
		t.Fatalf("proposal %s, blockers %q, regressions %v", p.Status, rv.Blockers, rv.Regressions)
	}
	if len(rv.Edits) != 1 || rv.Edits[0].Text != "Mahnfrist (Standard) 30d → 45d" || rv.Edits[0].By != "alice" || rv.Edits[0].Via != "api" {
		t.Errorf("edits = %+v", rv.Edits)
	}
	if len(rv.Changes.Edited) != 1 || rv.Changes.Edited[0].Field != "timeout" {
		t.Errorf("changes = %+v", rv.Changes)
	}

	// A draft someone wrote in the same case is an ordinary proposal: no edit
	// behind it, and the review says it is code.
	hand, err := e.eng.Propose(context.Background(), e.tenant, carol, res.Case.ID, exampleDefinition(t, "rechnungsfreigabe.json"), "")
	if err != nil {
		t.Fatal(err)
	}
	var edit *string
	if err := e.pool.QueryRow(context.Background(), `SELECT diagram_edit::text FROM proposals WHERE id = $1`, hand.ID).Scan(&edit); err != nil || edit != nil {
		t.Errorf("diagram_edit of an ordinary proposal = %v (%v), want NULL", edit, err)
	}
	if hrv, err := e.eng.Review(context.Background(), e.tenant, bob, hand.ID); err != nil || hrv.Origin != workflow.DraftOriginCode || !hrv.EditsNotInDraft || len(hrv.Edits) != 1 {
		t.Errorf("review of the ordinary proposal: origin %q edits %v (%v)", hrv.Origin, hrv.Edits, err)
	}
}

// A third approval the carried scenarios know nothing of: finance's yes is no
// longer the last word, and nobody has shown what controlling's no does.
func TestDiagramEdit_ControllingIsBlockedWithItsUncoveredArms(t *testing.T) {
	e := newEdited(t)
	res := e.edit(alice, "controlling")
	p, rv := e.proposeEdit(res)
	if p.Status != workflow.ProposalBlocked {
		t.Fatalf("proposal is %s, want blocked", p.Status)
	}
	var arms []string
	for _, o := range rv.Obligations {
		arms = append(arms, o.Label)
	}
	if got, want := strings.Join(arms, "|"), "Freigabe durch controlling: approved|Freigabe durch controlling: rejected"; got != want {
		t.Errorf("obligations = %s, want %s", got, want)
	}
	if got := strings.Join(regressionNames(rv), ","); got != "ueber_limit_freigegeben" {
		t.Errorf("regressions = %s", got)
	}
	if len(rv.Edits) != 1 || rv.Edits[0].Text != "Freigabe durch controlling nach finance" {
		t.Errorf("edits = %+v", rv.Edits)
	}
}

// The admin made the edit and holds no author role; without a rule of its own
// the author rule would not stop the admin publishing what carol proposed.
func TestDiagramEdit_TheAdminWhoEditedDoesNotPublish(t *testing.T) {
	e := newEdited(t)
	ctx := context.Background()
	res := e.edit(root, "mahnfrist_45d")
	p, _ := e.proposeEdit(res)
	if p.Status != workflow.ProposalReady {
		t.Fatalf("proposal is %s", p.Status)
	}
	_, err := e.eng.PublishProposal(ctx, e.tenant, root, p.ID)
	const want = "a principal that edited this workflow in the diagram does not publish it; ask another publisher"
	if err == nil || !strings.HasSuffix(err.Error(), want) {
		t.Fatalf("the admin who edited publishes: %v, want ...%s", err, want)
	}
	if _, err := e.eng.PublishProposal(ctx, e.tenant, bob, p.ID); err != nil {
		t.Fatalf("bob: %v", err)
	}
	v3, err := e.eng.GetDefinition(ctx, e.tenant, "rechnungsfreigabe", 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(v3.Triggers.Cron) != 1 || v3.Triggers.Cron[0].Name != "monatsende" || !strings.Contains(v3.Code, `ms("45d")`) || v3.Agents["klassifizieren"] != 1 {
		t.Errorf("version 3: triggers %+v, agents %v, code has 45d: %v", v3.Triggers, v3.Agents, strings.Contains(v3.Code, `ms("45d")`))
	}
}

// A second edit replaces the draft of the first: published afterwards, the
// older one would silently drop it.
func TestDiagramEdit_AnOlderReadyRevisionCannotBePublishedAfterAFollowUp(t *testing.T) {
	e := newEdited(t)
	ctx := context.Background()
	res := e.edit(alice, "mahnfrist_45d")
	rev1, _ := e.proposeEdit(res)
	if rev1.Status != workflow.ProposalReady {
		t.Fatalf("revision 1 is %s", rev1.Status)
	}
	follow, err := e.eng.EditDiagram(ctx, e.tenant, alice, workflow.DiagramEditSpec{CaseID: res.Case.ID, CodeHash: res.Edit.CodeHash, Via: workflow.ViaAPI,
		Edits: []diagram.Edit{{Op: "set_deadline", Node: "rechnung/fork:1", Value: json.RawMessage(`"15m"`)}}})
	if err != nil {
		t.Fatal(err)
	}
	if follow.Proposal == nil {
		t.Fatalf("the follow-up was not proposed: %s", follow.Next)
	}
	_, err = e.eng.PublishProposal(ctx, e.tenant, bob, rev1.ID)
	if err == nil || !strings.Contains(err.Error(), "proposal "+rev1.ID+" is stale; only a ready proposal is published") {
		t.Errorf("publishing the superseded revision: %v", err)
	}
	rv, err := e.eng.Review(ctx, e.tenant, bob, rev1.ID)
	if err != nil || len(rv.Edits) != 1 || rv.Edits[0].Text != "Mahnfrist (Standard) 30d → 45d" {
		t.Errorf("review of revision 1 lists %+v (%v)", rv.Edits, err)
	}
	p2 := e.settle(follow.Proposal.ID)
	rv2, _ := e.eng.Review(ctx, e.tenant, bob, p2.ID)
	if len(rv2.Edits) != 2 {
		t.Errorf("review of revision 2 lists %d edits, want 2", len(rv2.Edits))
	}
}
