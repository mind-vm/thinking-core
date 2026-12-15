package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mind-vm/thinking-core/workflow/scenario"
)

var (
	bobActor    = Actor{Name: "bob", Roles: []string{AuthorRole, "simulator"}}
	proposer    = Actor{Name: "carol", Roles: []string{AuthorRole, "simulator"}}
	publisherP2 = Actor{Name: "pia", Roles: []string{PublisherRole}}
)

// baseCode is version 1 of the fixture workflow; checkCode (proposal_check_test)
// is what gets proposed, with another threshold.
const baseCode = `const k = agent("klassifizieren", { n: input.n });
stage("a");
if (when("groß", k.n > 20)) return { s: "gross" };
stage("b");
return { s: "klein" };
`

func draftJSON(t testing.TB, code string, extra map[string]any) json.RawMessage {
	t.Helper()
	m := map[string]any{"kind": "workflow", "code": code, "agents": []string{"klassifizieren"}}
	for k, v := range extra {
		m[k] = v
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

const classifierSchema = `{"type":"object","required":["n"],"properties":{"n":{"type":"number"}}}`

// authoringRig has the classifier at version 1, a base version of wf with a
// cron trigger and a watch of its own, and a confirmed case with the three
// scenarios of fullSet written by bob.
type authoringRig struct {
	*rig
	kase Case
}

func newAuthoringRig(t *testing.T, mod ...func(*Options)) *authoringRig {
	t.Helper()
	r := newRig(t, func(o *Options) {
		o.Authoring = &Authoring{Packs: []string{"markdown"}}
		for _, m := range mod {
			m(o)
		}
	})
	ctx := context.Background()
	if _, err := r.eng.PutDefinition(ctx, r.tenant.ID, Definition{ID: "klassifizieren", Model: "m", OutputSchema: json.RawMessage(classifierSchema)}); err != nil {
		t.Fatal(err)
	}
	r.defineWF("wf", baseCode, func(d *Definition) {
		d.Agents = map[string]int{"klassifizieren": 1}
		d.WatchCount = 7
		d.Triggers = Triggers{Cron: []CronTrigger{{Name: "nightly", Schedule: "30 3 * * *", Input: json.RawMessage(`{"n":1}`)}}}
	})
	ar := &authoringRig{rig: r}
	ar.kase = r.confirmedCase()
	ar.submit(fullSet(t)...)
	return ar
}

func (ar *authoringRig) submit(sc ...*scenario.Scenario) {
	ar.t.Helper()
	c, err := ar.eng.SubmitScenarios(context.Background(), ar.tenant.ID, bobActor, ar.kase.ID, sc, "")
	if err != nil {
		ar.t.Fatal(err)
	}
	ar.kase = c
}

func (ar *authoringRig) propose(code string, extra map[string]any) Proposal {
	ar.t.Helper()
	p, err := ar.eng.Propose(context.Background(), ar.tenant.ID, proposer, ar.kase.ID, draftJSON(ar.t, code, extra), "")
	if err != nil {
		ar.t.Fatal(err)
	}
	return p
}

// checked runs the check job in line, the way a worker would.
func (ar *authoringRig) checked(p Proposal) Proposal {
	ar.t.Helper()
	ctx := context.Background()
	if err := ar.eng.checkProposalJob(ctx, p.ID, true); err != nil {
		ar.t.Fatal(err)
	}
	got, err := ar.eng.Proposal(ctx, ar.tenant.ID, rootActor, p.ID)
	if err != nil {
		ar.t.Fatal(err)
	}
	return got
}

func (ar *authoringRig) readyProposal() Proposal {
	ar.t.Helper()
	p := ar.checked(ar.propose(checkCode, nil))
	if p.Status != ProposalReady {
		ar.t.Fatalf("proposal is %s: %+v", p.Status, p.Check)
	}
	return p
}

func TestPropose_RefusesWhatTheCaseDoesNotAllow(t *testing.T) {
	ar := newAuthoringRig(t)
	ctx, tid := context.Background(), ar.tenant.ID

	// Before the criteria are confirmed there is nothing to propose against.
	open := ar.openCase(authorActor)
	if _, err := ar.eng.Propose(ctx, tid, proposer, open.ID, draftJSON(t, checkCode, nil), ""); !errors.Is(err, ErrState) || !strings.Contains(err.Error(), "not confirmed") {
		t.Errorf("propose before confirm: %v", err)
	}
	for who, a := range map[string]Actor{"simulator": simulatorActor, "publisher": publisherActor} {
		if _, err := ar.eng.Propose(ctx, tid, a, ar.kase.ID, draftJSON(t, checkCode, nil), ""); !errors.Is(err, ErrForbidden) {
			t.Errorf("%s proposes: %v", who, err)
		}
	}
	// The scenario writer proposing is the one thing the second writer exists
	// to prevent.
	if _, err := ar.eng.Propose(ctx, tid, bobActor, ar.kase.ID, draftJSON(t, checkCode, nil), ""); !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "another writer") {
		t.Errorf("the scenario writer proposes: %v", err)
	}
	// Even an admin that wrote a scenario is that writer.
	if _, err := ar.eng.SubmitScenarios(ctx, tid, rootActor, ar.kase.ID, []*scenario.Scenario{checkScenario(t, "extra", 30, "gross")}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := ar.eng.Propose(ctx, tid, rootActor, ar.kase.ID, draftJSON(t, checkCode, nil), ""); !errors.Is(err, ErrForbidden) {
		t.Errorf("an admin that wrote a scenario proposes: %v", err)
	}

	// No scenarios, no proposal.
	empty := ar.confirmedCase()
	if _, err := ar.eng.Propose(ctx, tid, proposer, empty.ID, draftJSON(t, checkCode, nil), ""); !errors.Is(err, ErrInvalid) {
		t.Errorf("propose without scenarios: %v", err)
	}
	// A draft for another definition, an agent, a broken script.
	for what, raw := range map[string]json.RawMessage{
		"another definition": draftJSON(t, checkCode, map[string]any{"id": "other"}),
		"an agent":           json.RawMessage(`{"kind":"agent","model":"m"}`),
		"no code":            draftJSON(t, "", nil),
		"unknown field":      json.RawMessage(`{"kind":"workflow","code":"return 1;","bogus":1}`),
		"unknown agent":      draftJSON(t, checkCode, map[string]any{"agents": []string{"nobody"}}),
	} {
		if _, err := ar.eng.Propose(ctx, tid, proposer, ar.kase.ID, raw, ""); err == nil {
			t.Errorf("%s was accepted", what)
		}
	}
	if n := ar.count(`SELECT count(*) FROM proposals`); n != 0 {
		t.Errorf("%d proposals stored for refused drafts", n)
	}
}

func TestPropose_PacksStayWithinWhatTheHostAllows(t *testing.T) {
	ar := newAuthoringRig(t)
	ctx, tid := context.Background(), ar.tenant.ID
	for _, packs := range [][]string{{"fetch"}, {"author"}, {"author.scenarios"}, {"markdown", "http"}} {
		_, err := ar.eng.Propose(ctx, tid, proposer, ar.kase.ID, draftJSON(t, checkCode, map[string]any{"packs": packs}), "")
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("packs %v: %v", packs, err)
		}
	}
	if _, err := ar.eng.Propose(ctx, tid, proposer, ar.kase.ID, draftJSON(t, checkCode, map[string]any{"packs": []string{"markdown"}}), ""); err != nil {
		t.Errorf("a pack on the host's list: %v", err)
	}
	// A host that configured nothing allows nothing.
	bare := newRig(t, nil)
	bare.defineAgent("klassifizieren", "m")
	bare.defineWF("wf", baseCode, func(d *Definition) { d.Agents = map[string]int{"klassifizieren": 1} })
	c := bare.confirmedCase()
	if _, err := bare.eng.SubmitScenarios(ctx, bare.tenant.ID, bobActor, c.ID, fullSet(t), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := bare.eng.Propose(ctx, bare.tenant.ID, proposer, c.ID, draftJSON(t, checkCode, map[string]any{"packs": []string{"markdown"}}), ""); !errors.Is(err, ErrInvalid) {
		t.Errorf("a pack with no Authoring configured: %v", err)
	}
}

func TestPropose_SnapshotsAndPinsAgents(t *testing.T) {
	ar := newAuthoringRig(t)
	ctx, tid := context.Background(), ar.tenant.ID
	p := ar.propose(checkCode, nil)
	if p.Status != ProposalChecking || p.Revision != 1 || p.BaseVersion != 1 || p.ProposedBy != proposer.Name || p.CodeHash != CodeHash(checkCode) {
		t.Fatalf("proposal = %+v", p)
	}
	if p.Agents["klassifizieren"] != 1 {
		t.Fatalf("agents = %v, want klassifizieren pinned at 1", p.Agents)
	}
	var stored string
	if err := ar.pool.QueryRow(ctx, `SELECT agents::text FROM proposals WHERE id = $1`, p.ID).Scan(&stored); err != nil || stored != `{"klassifizieren":1}` {
		t.Errorf("stored pins = %s (%v)", stored, err)
	}
	// The check job went in with the row.
	if n := ar.count(`SELECT count(*) FROM river_job WHERE kind = 'proposal_check' AND queue = 'simulations'`); n != 1 {
		t.Errorf("%d check jobs", n)
	}
	// Revisions count up, per case.
	p2 := ar.propose(checkCode, nil)
	if p2.Revision != 2 {
		t.Errorf("second revision = %d", p2.Revision)
	}
	// An agent published after the proposal does not change what it checks.
	if _, err := ar.eng.PutDefinition(ctx, tid, Definition{ID: "klassifizieren", Model: "m", OutputSchema: json.RawMessage(`{"type":"object","required":["n","x"],"properties":{"n":{"type":"number"},"x":{"type":"string"}}}`)}); err != nil {
		t.Fatal(err)
	}
	if got := ar.checked(p); got.Status != ProposalReady {
		t.Errorf("a newer agent changed the check: %s %+v", got.Status, got.Check)
	}
}

func TestPropose_IsIdempotent(t *testing.T) {
	ar := newAuthoringRig(t)
	ctx, tid := context.Background(), ar.tenant.ID
	var wg sync.WaitGroup
	ids := make([]string, 4)
	for i := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p, err := ar.eng.Propose(ctx, tid, proposer, ar.kase.ID, draftJSON(t, checkCode, nil), "key-1")
			if err != nil {
				t.Errorf("propose %d: %v", i, err)
			}
			ids[i] = p.ID
		}()
	}
	wg.Wait()
	for _, id := range ids {
		if id != ids[0] {
			t.Fatalf("one key gave %v", ids)
		}
	}
	if n := ar.count(`SELECT count(*) FROM proposals`); n != 1 {
		t.Errorf("%d proposals", n)
	}
	if n := ar.count(`SELECT count(*) FROM river_job WHERE kind = 'proposal_check'`); n != 1 {
		t.Errorf("%d check jobs", n)
	}
	// A key reused for another case is refused.
	other := ar.confirmedCase()
	if _, err := ar.eng.Propose(ctx, tid, proposer, other.ID, draftJSON(t, checkCode, nil), "key-1"); !errors.Is(err, ErrState) {
		t.Errorf("a key used in another case: %v", err)
	}
}

func TestCheck_ReadyAndBlocked(t *testing.T) {
	ar := newAuthoringRig(t)
	p := ar.checked(ar.propose(checkCode, nil))
	if p.Status != ProposalReady || p.Check == nil || len(p.Check.Blockers) != 0 || p.CheckedAt == nil {
		t.Fatalf("ready proposal = %s %+v", p.Status, p.Check)
	}
	// Without the boundary scenario the check names what nobody noticed.
	ar.kase = ar.confirmedCase()
	ar.submit(fullSet(t)[0], fullSet(t)[2])
	b := ar.checked(ar.propose(checkCode, nil))
	if b.Status != ProposalBlocked || b.Check == nil || !strings.Contains(strings.Join(b.Check.Blockers, "\n"), "Grenze von 'groß'") {
		t.Fatalf("blocked proposal = %s %+v", b.Status, b.Check)
	}
}

// The job is at-least-once. A second run, or two at once, leaves the first
// verdict and one signal.
func TestCheck_JobRetryIsIdempotent(t *testing.T) {
	r := newRig(t, func(o *Options) { o.Authoring = &Authoring{Packs: nil} })
	ctx, tid := context.Background(), r.tenant.ID
	if _, err := r.eng.PutDefinition(ctx, tid, Definition{ID: "klassifizieren", Model: "m", OutputSchema: json.RawMessage(classifierSchema)}); err != nil {
		t.Fatal(err)
	}
	r.defineWF("owner", `const p = signal("authoring.checked"); return p;`)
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
	if _, err := r.eng.SubmitScenarios(ctx, tid, bobActor, c.ID, fullSet(t), ""); err != nil {
		t.Fatal(err)
	}
	p, err := r.eng.Propose(ctx, tid, caller, c.ID, draftJSON(t, checkCode, nil), "")
	if err != nil {
		t.Fatal(err)
	}
	// The worker the engine registered does the check and wakes the owner.
	got := r.waitStatus(inst.ID, StatusCompleted, wait)
	var payload struct {
		Proposal string
		Status   string
		Blockers []string
	}
	if err := json.Unmarshal([]byte(r.outputOf(got)), &payload); err != nil || payload.Proposal != p.ID || payload.Status != ProposalReady || payload.Blockers == nil {
		t.Fatalf("the workflow got %s (%v)", r.outputOf(got), err)
	}
	before, _ := r.eng.Proposal(ctx, tid, rootActor, p.ID)
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := r.eng.checkProposalJob(ctx, p.ID, true); err != nil {
				t.Errorf("rerun: %v", err)
			}
		}()
	}
	wg.Wait()
	after, _ := r.eng.Proposal(ctx, tid, rootActor, p.ID)
	if after.Status != before.Status || !after.CheckedAt.Equal(*before.CheckedAt) {
		t.Errorf("a rerun changed the verdict: %+v -> %+v", before, after)
	}
	if n := r.count(`SELECT count(*) FROM signals WHERE agent_id = $1`, inst.ID); n != 1 {
		t.Errorf("%d signals, want 1", n)
	}
	var src string
	if err := r.pool.QueryRow(ctx, `SELECT source FROM signals WHERE agent_id = $1`, inst.ID).Scan(&src); err != nil || src != SourceEngine {
		t.Errorf("signal source = %q (%v)", src, err)
	}
}

// A check that cannot be carried out on the last attempt ends blocked with its
// reason; it is never ready and never left checking.
func TestCheck_DeadCheckIsBlockedNotReady(t *testing.T) {
	ar := newAuthoringRig(t)
	ctx := context.Background()
	p := ar.propose(checkCode, nil)
	// A snapshot the check cannot read.
	if _, err := ar.pool.Exec(ctx, `UPDATE proposals SET definition = '{"workflow": 3}'::json WHERE id = $1`, p.ID); err != nil {
		t.Fatal(err)
	}
	if err := ar.eng.checkProposalJob(ctx, p.ID, false); err == nil {
		t.Fatal("an early attempt should be retried, not recorded")
	}
	if got, _ := ar.eng.Proposal(ctx, ar.tenant.ID, rootActor, p.ID); got.Status != ProposalChecking {
		t.Fatalf("status %s after a retryable failure", got.Status)
	}
	if err := ar.eng.checkProposalJob(ctx, p.ID, true); err != nil {
		t.Fatal(err)
	}
	got, _ := ar.eng.Proposal(ctx, ar.tenant.ID, rootActor, p.ID)
	if got.Status != ProposalBlocked || !strings.Contains(got.Failure, "could not be carried out") {
		t.Errorf("dead check = %s %q", got.Status, got.Failure)
	}
}

func TestPublish_RolesAndStates(t *testing.T) {
	ar := newAuthoringRig(t)
	ctx, tid := context.Background(), ar.tenant.ID
	p := ar.propose(checkCode, nil)

	// Not ready yet: a check that has not finished is no reason to publish.
	if _, err := ar.eng.PublishProposal(ctx, tid, publisherActor, p.ID); !errors.Is(err, ErrState) {
		t.Errorf("publish while checking: %v", err)
	}
	p = ar.checked(p)

	for who, a := range map[string]Actor{"simulator": simulatorActor, "author": authorActor, "proposer": proposer} {
		if _, err := ar.eng.PublishProposal(ctx, tid, a, p.ID); !errors.Is(err, ErrForbidden) {
			t.Errorf("%s publishes: %v", who, err)
		}
	}
	// A holder of author never publishes, whatever else it holds.
	if _, err := ar.eng.PublishProposal(ctx, tid, Actor{Name: "both", Roles: []string{AuthorRole, PublisherRole}}, p.ID); !errors.Is(err, ErrForbidden) {
		t.Errorf("author+publisher publishes: %v", err)
	}
	// The proposer's own name, with the right role, is still the proposer.
	if _, err := ar.eng.PublishProposal(ctx, tid, Actor{Name: proposer.Name, Roles: []string{PublisherRole}}, p.ID); !errors.Is(err, ErrForbidden) {
		t.Errorf("the proposer publishes as a publisher: %v", err)
	}
	if _, err := ar.eng.PublishProposal(ctx, tid, publisherActor, uuid.NewString()); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown proposal: %v", err)
	}
	if n := ar.count(`SELECT count(*) FROM definitions WHERE id = 'wf'`); n != 1 {
		t.Fatalf("%d versions after refused publishes", n)
	}

	got, err := ar.eng.PublishProposal(ctx, tid, publisherActor, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != ProposalPublished || got.PublishedVersion != 2 || got.DecidedBy != publisherActor.Name {
		t.Errorf("published = %+v", got)
	}
	if c, _ := ar.eng.Case(ctx, tid, rootActor, ar.kase.ID); c.Status != CaseClosed {
		t.Errorf("case is %s after publish", c.Status)
	}
	// Once.
	if _, err := ar.eng.PublishProposal(ctx, tid, publisherP2, p.ID); !errors.Is(err, ErrState) {
		t.Errorf("publish twice: %v", err)
	}
	if n := ar.count(`SELECT count(*) FROM definitions WHERE id = 'wf'`); n != 2 {
		t.Errorf("%d versions", n)
	}
}

func TestPublish_RefusesWhatIsNotReady(t *testing.T) {
	ar := newAuthoringRig(t)
	ctx, tid := context.Background(), ar.tenant.ID
	// A blocked proposal: the boundary scenario is missing.
	thin := ar.confirmedCase()
	ar.kase = thin
	ar.submit(fullSet(t)[0], fullSet(t)[2])
	p := ar.checked(ar.propose(checkCode, nil))
	if p.Status != ProposalBlocked {
		t.Fatalf("status %s", p.Status)
	}
	if _, err := ar.eng.PublishProposal(ctx, tid, publisherActor, p.ID); !errors.Is(err, ErrState) {
		t.Errorf("publish a blocked proposal: %v", err)
	}
	if n := ar.count(`SELECT count(*) FROM definitions WHERE id = 'wf'`); n != 1 {
		t.Errorf("%d versions", n)
	}
}

// A version published since the base is a conflict, and the proposal says so
// for good: it is not tried again against whatever is latest next.
func TestPublish_StaleBaseIsAConflict(t *testing.T) {
	ar := newAuthoringRig(t)
	ctx, tid := context.Background(), ar.tenant.ID
	p := ar.readyProposal()
	ar.defineWF("wf", baseCode+"// edited by hand\n", func(d *Definition) { d.Agents = map[string]int{"klassifizieren": 1} })
	_, err := ar.eng.PublishProposal(ctx, tid, publisherActor, p.ID)
	if !errors.Is(err, ErrState) || !strings.Contains(err.Error(), "propose again") {
		t.Fatalf("stale publish: %v", err)
	}
	got, _ := ar.eng.Proposal(ctx, tid, rootActor, p.ID)
	if got.Status != ProposalStale {
		t.Errorf("status = %s, want stale", got.Status)
	}
	if n := ar.count(`SELECT count(*) FROM definitions WHERE id = 'wf'`); n != 2 {
		t.Errorf("%d versions: the stale proposal published", n)
	}
	if _, err := ar.eng.PublishProposal(ctx, tid, publisherActor, p.ID); !errors.Is(err, ErrState) {
		t.Errorf("second try on a stale proposal: %v", err)
	}
}

// The version a publish makes keeps what the draft cannot carry: the base's
// triggers and its watch, and the agent versions the check ran against.
func TestPublish_CarriesTriggersWatchAndPins(t *testing.T) {
	ar := newAuthoringRig(t)
	ctx, tid := context.Background(), ar.tenant.ID
	p := ar.readyProposal()
	// A newer agent exists by now; the version must still call @1.
	if _, err := ar.eng.PutDefinition(ctx, tid, Definition{ID: "klassifizieren", Model: "m", OutputSchema: json.RawMessage(classifierSchema)}); err != nil {
		t.Fatal(err)
	}
	if _, err := ar.eng.PublishProposal(ctx, tid, publisherActor, p.ID); err != nil {
		t.Fatal(err)
	}
	v2, err := ar.eng.GetDefinition(ctx, tid, "wf", 2)
	if err != nil {
		t.Fatal(err)
	}
	if v2.Agents["klassifizieren"] != 1 {
		t.Errorf("published agents = %v, want the pinned klassifizieren@1", v2.Agents)
	}
	if len(v2.Triggers.Cron) != 1 || v2.Triggers.Cron[0].Name != "nightly" || v2.Triggers.Cron[0].Schedule != "30 3 * * *" {
		t.Errorf("triggers = %+v", v2.Triggers)
	}
	if v2.WatchCount != 7 {
		t.Errorf("watch count = %d, want the base's 7", v2.WatchCount)
	}
	if v2.Code != checkCode || v2.CodeHash != CodeHash(checkCode) {
		t.Errorf("published code differs from the proposal")
	}
	if n := ar.count(`SELECT count(*) FROM cron_triggers WHERE tenant_id = $1 AND definition_id = 'wf' AND source_version = 2`, tid); n != 1 {
		t.Errorf("%d cron rows for version 2", n)
	}
}

func TestPublish_NewDefinitionHasDefaultWatch(t *testing.T) {
	r := newRig(t, nil)
	ctx, tid := context.Background(), r.tenant.ID
	if _, err := r.eng.PutDefinition(ctx, tid, Definition{ID: "klassifizieren", Model: "m", OutputSchema: json.RawMessage(classifierSchema)}); err != nil {
		t.Fatal(err)
	}
	c, err := r.eng.OpenCase(ctx, tid, authorActor, caseSpec("fresh"))
	if err != nil {
		t.Fatal(err)
	}
	if c.BaseVersion != 0 {
		t.Fatalf("base = %d", c.BaseVersion)
	}
	if _, err := r.eng.ConfirmCriteria(ctx, tid, publisherActor, c.ID, c.CriteriaHash); err != nil {
		t.Fatal(err)
	}
	sc := fullSet(t)
	for _, s := range sc {
		s.Workflow = "fresh"
	}
	if _, err := r.eng.SubmitScenarios(ctx, tid, bobActor, c.ID, sc, ""); err != nil {
		t.Fatal(err)
	}
	p, err := r.eng.Propose(ctx, tid, proposer, c.ID, draftJSON(t, checkCode, nil), "")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.eng.checkProposalJob(ctx, p.ID, true); err != nil {
		t.Fatal(err)
	}
	got, err := r.eng.PublishProposal(ctx, tid, publisherActor, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	d, err := r.eng.GetDefinition(ctx, tid, "fresh", got.PublishedVersion)
	if err != nil || d.WatchCount != DefaultWatchCount || got.PublishedVersion != 1 {
		t.Errorf("new definition = %+v (%v)", d, err)
	}
}

func TestDecline(t *testing.T) {
	ar := newAuthoringRig(t)
	ctx, tid := context.Background(), ar.tenant.ID
	p := ar.readyProposal()
	for who, a := range map[string]Actor{"simulator": simulatorActor, "author": authorActor} {
		if _, err := ar.eng.DeclineProposal(ctx, tid, a, p.ID, "no"); !errors.Is(err, ErrForbidden) {
			t.Errorf("%s declines: %v", who, err)
		}
	}
	if _, err := ar.eng.DeclineProposal(ctx, tid, publisherActor, p.ID, "  "); !errors.Is(err, ErrInvalid) {
		t.Errorf("decline without a reason: %v", err)
	}
	got, err := ar.eng.DeclineProposal(ctx, tid, publisherActor, p.ID, "the threshold is wrong")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != ProposalDeclined || got.DeclineReason != "the threshold is wrong" || got.DecidedBy != publisherActor.Name {
		t.Errorf("declined = %+v", got)
	}
	if _, err := ar.eng.PublishProposal(ctx, tid, publisherP2, p.ID); !errors.Is(err, ErrState) {
		t.Errorf("publish a declined proposal: %v", err)
	}
	if _, err := ar.eng.DeclineProposal(ctx, tid, publisherActor, p.ID, "again"); !errors.Is(err, ErrState) {
		t.Errorf("decline twice: %v", err)
	}
	// The case stays open for another revision.
	if c, _ := ar.eng.Case(ctx, tid, rootActor, ar.kase.ID); c.Status != CaseConfirmed {
		t.Errorf("case is %s after a decline", c.Status)
	}
	// A decline that came before the check ends it: the check does not
	// resurrect the proposal.
	q := ar.propose(checkCode, nil)
	if _, err := ar.eng.DeclineProposal(ctx, tid, publisherActor, q.ID, "not now"); err != nil {
		t.Fatal(err)
	}
	if err := ar.eng.checkProposalJob(ctx, q.ID, true); err != nil {
		t.Fatal(err)
	}
	if got, _ := ar.eng.Proposal(ctx, tid, rootActor, q.ID); got.Status != ProposalDeclined {
		t.Errorf("a late check changed a declined proposal to %s", got.Status)
	}
}

func TestReview_ShowsWhatAPersonMustRead(t *testing.T) {
	ar := newAuthoringRig(t)
	ctx, tid := context.Background(), ar.tenant.ID
	// A running instance of the base is information for the publisher.
	ar.startInstance("wf", `{"n":1}`)

	p := ar.checked(ar.propose(checkCode, map[string]any{
		"allow_irreversible": []string{"deleteInvoice"},
		"packs":              []string{"markdown"},
		"limits":             map[string]any{"max_children": 5},
	}))
	if p.Status != ProposalReady {
		t.Fatalf("status %s %+v", p.Status, p.Check)
	}
	if _, err := ar.eng.Review(ctx, tid, simulatorActor, p.ID); !errors.Is(err, ErrForbidden) {
		t.Errorf("simulator reviews: %v", err)
	}
	if _, err := ar.eng.Review(ctx, tid, publisherActor, uuid.NewString()); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown proposal: %v", err)
	}
	rv, err := ar.eng.Review(ctx, tid, publisherActor, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rv.Diff, "-if (when(\"groß\", k.n > 20))") || !strings.Contains(rv.Diff, "+if (when(\"groß\", k.n > 10))") {
		t.Errorf("diff =\n%s", rv.Diff)
	}
	want := map[string]bool{"allow_irreversible: deleteInvoice added": false, "pack markdown added": false}
	for _, w := range rv.Widened {
		if _, ok := want[w]; ok {
			want[w] = true
		}
	}
	for w, seen := range want {
		if !seen {
			t.Errorf("widened = %q, missing %q", rv.Widened, w)
		}
	}
	fields := map[string]bool{}
	for _, f := range rv.Fields {
		fields[f.Field] = true
	}
	if !fields["allow_irreversible"] || !fields["packs"] || fields["agents"] {
		t.Errorf("fields = %+v", rv.Fields)
	}
	if len(rv.Diagram.Diagram.Nodes) == 0 || rv.Diagram.Meta.Workflow != "wf" || rv.Diagram.Meta.CodeHash != CodeHash(checkCode) {
		t.Errorf("diagram meta = %+v, %d nodes", rv.Diagram.Meta, len(rv.Diagram.Diagram.Nodes))
	}
	// The threshold is inside a label-free condition: the boxes are the same,
	// so nothing is added or removed, and the diff carries the change.
	if len(rv.Changes.Added)+len(rv.Changes.Removed) != 0 {
		t.Errorf("changes = %+v", rv.Changes)
	}
	if len(rv.Coverage.Nodes) == 0 || len(rv.Obligations) != 0 || !rv.MutantsRun || len(rv.Mutants) != 2 {
		t.Errorf("coverage %d nodes, obligations %v, mutants %+v", len(rv.Coverage.Nodes), rv.Obligations, rv.Mutants)
	}
	for _, m := range rv.Mutants {
		if m.Outcome != MutantKilled || m.KilledBy == "" {
			t.Errorf("mutant %+v", m)
		}
	}
	if len(rv.Stories) != 3 || rv.Stories[0].By != bobActor.Name || !rv.Stories[0].Passed || !strings.Contains(rv.Stories[1].Story, "a → b; ended completed") {
		t.Errorf("stories = %+v", rv.Stories)
	}
	if len(rv.Criteria) != 2 || !rv.Criteria[0].Confirmed || !rv.Criteria[0].Covered || rv.Criteria[0].Scenarios[0] != "gross" {
		t.Errorf("criteria = %+v", rv.Criteria)
	}
	if rv.LiveInstances != 1 {
		t.Errorf("live instances = %d", rv.LiveInstances)
	}
	kinds := []string{}
	for _, ev := range rv.Timeline {
		kinds = append(kinds, ev.Kind)
	}
	if strings.Join(kinds, ",") != "case_opened,criteria_confirmed,scenario,scenario,scenario,proposal" {
		t.Errorf("timeline = %v", kinds)
	}
	if len(rv.Case.Scenarios) != 0 || rv.Case.ID != ar.kase.ID {
		t.Errorf("case in review = %+v", rv.Case)
	}

	// A change in the shape of the code shows in the diagram too.
	shaped := strings.Replace(checkCode, `stage("b");`, `if (when("riesig", k.n > 100)) return { s: "riesig" };`+"\n"+`stage("b");`, 1)
	q := ar.checked(ar.propose(shaped, nil))
	rq, err := ar.eng.Review(ctx, tid, authorActor, q.ID)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, n := range rq.Changes.Added {
		found = found || n.Label == "riesig"
	}
	if !found || q.Status != ProposalBlocked {
		t.Errorf("a new branch: added %+v, status %s", rq.Changes.Added, q.Status)
	}
	if len(rq.Obligations) == 0 {
		t.Errorf("the new arm is no obligation")
	}
}

func TestReview_ChecksOutstandingAndNewDefinition(t *testing.T) {
	ar := newAuthoringRig(t)
	ctx, tid := context.Background(), ar.tenant.ID
	p := ar.propose(checkCode, nil)
	rv, err := ar.eng.Review(ctx, tid, authorActor, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rv.Proposal.Status != ProposalChecking || rv.Blockers == nil || rv.Obligations == nil || rv.Mutants == nil || rv.Coverage.Nodes == nil {
		t.Errorf("review of an unchecked proposal = %+v", rv)
	}
	b, _ := json.Marshal(rv)
	if strings.Contains(string(b), ":null") {
		t.Errorf("a null in the review: %s", b)
	}
	// Another tenant's proposal is not found.
	other, _, err := ar.eng.CreateTenant(ctx, "other")
	if err != nil {
		t.Fatal(err)
	}
	for what, err := range map[string]error{
		"review":  second(ar.eng.Review(ctx, other.ID, authorActor, p.ID)),
		"read":    second(ar.eng.Proposal(ctx, other.ID, authorActor, p.ID)),
		"publish": second(ar.eng.PublishProposal(ctx, other.ID, publisherActor, p.ID)),
		"decline": second(ar.eng.DeclineProposal(ctx, other.ID, publisherActor, p.ID, "x")),
	} {
		if !errors.Is(err, ErrNotFound) {
			t.Errorf("cross-tenant %s: %v", what, err)
		}
	}
}

func TestCheck_DeadlineIsBelowTheJobTimeout(t *testing.T) {
	r := newRig(t, nil)
	if got := r.eng.proposalCheckDeadline(); got != defaultCheckDeadline || got >= r.eng.opts.JobTimeout {
		t.Errorf("default deadline = %s with a job timeout of %s", got, r.eng.opts.JobTimeout)
	}
	r2 := newRig(t, func(o *Options) {
		o.PhaseWindow = time.Minute
		o.PhaseTimeout = time.Minute
		o.JobTimeout = 5 * time.Minute
		o.RescueStuckJobsAfter = 6 * time.Minute
	})
	if got := r2.eng.proposalCheckDeadline(); got >= 5*time.Minute {
		t.Errorf("deadline = %s, not below a 5m job timeout", got)
	}
}

// The job's own timeout cancels its context; on the last attempt that must
// still end in a verdict, and before it a retry.
func TestCheck_LastAttemptEndsBlockedWhateverTheContextSays(t *testing.T) {
	ar := newAuthoringRig(t)
	ctx0 := context.Background()
	for _, last := range []bool{false, true} {
		p := ar.propose(checkCode, nil)
		ar.eng.hooks.duringProposalCheck = nil
		ctx, cancel := context.WithCancel(ctx0)
		ar.eng.hooks.duringProposalCheck = func(context.Context) { cancel() }
		err := ar.eng.checkProposalJob(ctx, p.ID, last)
		ar.eng.hooks.duringProposalCheck = nil
		cancel()
		got, _ := ar.eng.Proposal(ctx0, ar.tenant.ID, rootActor, p.ID)
		if !last {
			if err == nil || got.Status != ProposalChecking {
				t.Errorf("early attempt: err %v, status %s", err, got.Status)
			}
			continue
		}
		if err != nil || got.Status != ProposalBlocked || !strings.Contains(got.Failure, "could not be carried out") {
			t.Errorf("last attempt: err %v, status %s %q", err, got.Status, got.Failure)
		}
	}
}

// River's rescuer may discard a job whose worker died on its last attempt;
// the sweep is what ends such a check.
func TestCheck_SweepEndsAChecksNobodyWillFinish(t *testing.T) {
	ar := newAuthoringRig(t)
	ctx, tid := context.Background(), ar.tenant.ID
	old := func(id string) {
		if _, err := ar.pool.Exec(ctx, `UPDATE proposals SET created_at = now() - interval '1 day' WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}
	}
	live, lost := ar.propose(checkCode, nil), ar.propose(checkCode, nil)
	old(live.ID)
	old(lost.ID)
	if _, err := ar.pool.Exec(ctx, `DELETE FROM river_job WHERE kind = 'proposal_check' AND args->>'proposal_id' = $1`, lost.ID); err != nil {
		t.Fatal(err)
	}
	fresh := ar.propose(checkCode, nil)
	if _, err := ar.pool.Exec(ctx, `DELETE FROM river_job WHERE kind = 'proposal_check' AND args->>'proposal_id' = $1`, fresh.ID); err != nil {
		t.Fatal(err)
	}
	n, err := ar.eng.sweepProposals(ctx)
	if err != nil || n != 1 {
		t.Fatalf("swept %d (%v), want the one abandoned check", n, err)
	}
	for id, want := range map[string]string{live.ID: ProposalChecking, lost.ID: ProposalBlocked, fresh.ID: ProposalChecking} {
		if got, _ := ar.eng.Proposal(ctx, tid, rootActor, id); got.Status != want {
			t.Errorf("proposal %s is %s, want %s", id, got.Status, want)
		}
	}
	if got, _ := ar.eng.Proposal(ctx, tid, rootActor, lost.ID); got.Failure != "check did not finish" {
		t.Errorf("failure = %q", got.Failure)
	}
}

func TestPublish_RefusesACriterionAddedAfterTheCheck(t *testing.T) {
	ar := newAuthoringRig(t)
	ctx, tid := context.Background(), ar.tenant.ID
	p := ar.readyProposal()
	if _, err := ar.eng.AddCriteria(ctx, tid, authorActor, ar.kase.ID, []string{"never above 1000 without a name"}, ""); err != nil {
		t.Fatal(err)
	}
	_, err := ar.eng.PublishProposal(ctx, tid, publisherActor, p.ID)
	if !errors.Is(err, ErrState) || !strings.Contains(err.Error(), "criterion K3 was added after the check; propose again") {
		t.Fatalf("publish: %v", err)
	}
	if n := ar.count(`SELECT count(*) FROM definitions WHERE id = 'wf'`); n != 1 {
		t.Errorf("%d versions", n)
	}
}

func TestPublish_RefusesAClosedCase(t *testing.T) {
	ar := newAuthoringRig(t)
	ctx, tid := context.Background(), ar.tenant.ID
	p := ar.readyProposal()
	if _, err := ar.eng.CloseCase(ctx, tid, publisherActor, ar.kase.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := ar.eng.PublishProposal(ctx, tid, publisherP2, p.ID); !errors.Is(err, ErrState) {
		t.Errorf("publish in a closed case: %v", err)
	}
	if n := ar.count(`SELECT count(*) FROM definitions WHERE id = 'wf'`); n != 1 {
		t.Errorf("%d versions", n)
	}
}

// An agent reaches through its own packs, so the host's list binds them.
func TestPropose_AgentPacksStayWithinWhatTheHostAllows(t *testing.T) {
	ar := newAuthoringRig(t)
	ctx, tid := context.Background(), ar.tenant.ID
	for name, packs := range map[string][]string{"wide": {"fetch"}, "coder": {"author"}, "writer": {"author.scenarios"}, "mixed": {"markdown", "http"}} {
		if _, err := ar.eng.PutDefinition(ctx, tid, Definition{ID: name, Model: "m", Packs: packs}); err != nil {
			t.Fatal(err)
		}
		_, err := ar.eng.Propose(ctx, tid, proposer, ar.kase.ID, draftJSON(t, checkCode, map[string]any{"agents": []string{"klassifizieren", name}}), "")
		if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "agent "+name) {
			t.Errorf("an agent with packs %v: %v", packs, err)
		}
	}
	if _, err := ar.eng.PutDefinition(ctx, tid, Definition{ID: "fine", Model: "m", Packs: []string{"markdown"}}); err != nil {
		t.Fatal(err)
	}
	p, err := ar.eng.Propose(ctx, tid, proposer, ar.kase.ID, draftJSON(t, checkCode, map[string]any{"agents": []string{"klassifizieren", "fine"}}), "")
	if err != nil {
		t.Fatalf("an agent within the host's packs: %v", err)
	}
	rv, err := ar.eng.Review(ctx, tid, publisherActor, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(rv.Widened, "agent fine@1 added (packs: markdown)") {
		t.Errorf("widened = %q", rv.Widened)
	}
	// A pin moved to another version is named too.
	if _, err := ar.eng.PutDefinition(ctx, tid, Definition{ID: "klassifizieren", Model: "m", Packs: []string{"markdown"}, OutputSchema: json.RawMessage(classifierSchema)}); err != nil {
		t.Fatal(err)
	}
	q, err := ar.eng.Propose(ctx, tid, proposer, ar.kase.ID, draftJSON(t, checkCode, nil), "")
	if err != nil {
		t.Fatal(err)
	}
	rq, _ := ar.eng.Review(ctx, tid, publisherActor, q.ID)
	if !slices.Contains(rq.Widened, "agent klassifizieren changed from @1 to @2 (packs: markdown)") {
		t.Errorf("widened = %q", rq.Widened)
	}
}

func TestPropose_ScenarioWriterAgentDoesNotPropose(t *testing.T) {
	ar := newAuthoringRig(t)
	ctx, tid := context.Background(), ar.tenant.ID
	owner := ar.defineWF("owner", `return 1;`)
	inst := ar.startInstance(owner.ID, `null`)
	writer := ar.defineAgent("scenwriter", "m", "author.scenarios")
	asWriter := Actor{Name: agentActorPrefix + ar.childOf(inst, writer), Roles: []string{AuthorRole}}
	if _, err := ar.eng.Propose(ctx, tid, asWriter, ar.kase.ID, draftJSON(t, checkCode, nil), ""); !errors.Is(err, ErrForbidden) {
		t.Errorf("a scenario-writer agent proposes: %v", err)
	}
}

func TestReview_SaysWhenThePolicyChangedSinceTheCheck(t *testing.T) {
	ar := newAuthoringRig(t)
	ctx, tid := context.Background(), ar.tenant.ID
	p := ar.readyProposal()
	rv, _ := ar.eng.Review(ctx, tid, publisherActor, p.ID)
	if rv.PolicyChanged || len(rv.Widened) != 0 {
		t.Fatalf("unchanged policy: %v %q", rv.PolicyChanged, rv.Widened)
	}
	if _, err := ar.pool.Exec(ctx, `UPDATE tenants SET policy = '{"rules":[]}'::json WHERE id = $1`, tid); err != nil {
		t.Fatal(err)
	}
	// The same policy spelled another way is not a change.
	var cur string
	_ = ar.pool.QueryRow(ctx, `SELECT policy::text FROM tenants WHERE id = $1`, tid).Scan(&cur)
	if _, err := ar.pool.Exec(ctx, `UPDATE proposals SET policy = $2::json WHERE id = $1`, p.ID, cur); err != nil {
		t.Fatal(err)
	}
	if rv, _ = ar.eng.Review(ctx, tid, publisherActor, p.ID); rv.PolicyChanged {
		t.Errorf("respelled policy counted as changed")
	}
	if _, err := ar.pool.Exec(ctx, `UPDATE proposals SET policy = '{"rules":[{"x":1}]}'::json WHERE id = $1`, p.ID); err != nil {
		t.Fatal(err)
	}
	if rv, _ = ar.eng.Review(ctx, tid, publisherActor, p.ID); !rv.PolicyChanged || len(rv.Widened) != 1 {
		t.Errorf("changed policy: %v %q", rv.PolicyChanged, rv.Widened)
	}
}

func TestPropose_KeyBoundToBody(t *testing.T) {
	ar := newAuthoringRig(t)
	ctx, tid := context.Background(), ar.tenant.ID
	if _, err := ar.eng.Propose(ctx, tid, proposer, ar.kase.ID, draftJSON(t, checkCode, nil), "pk"); err != nil {
		t.Fatal(err)
	}
	other := strings.Replace(checkCode, "> 10", "> 11", 1)
	if _, err := ar.eng.Propose(ctx, tid, proposer, ar.kase.ID, draftJSON(t, other, nil), "pk"); !errors.Is(err, ErrIdempotencyReuse) {
		t.Errorf("a key reused for another draft: %v", err)
	}
	if _, err := ar.eng.DeclineProposal(ctx, tid, Actor{Name: "x", Roles: []string{PublisherRole, AuthorRole}}, uuid.NewString(), "no"); !errors.Is(err, ErrForbidden) {
		t.Errorf("decline by an author: %v", err)
	}
}

func TestStoryOf_ApprovalWithoutAnswerOrRole(t *testing.T) {
	r := scenario.Result{Status: "waiting", Approvals: []scenario.ApprovalEntry{
		{Call: "notify", Roles: []string{"approver"}},
		{Call: "pay", Roles: []string{}, Answer: "approve"},
	}}
	want := "approval by approver: no answer, the run waits; approval by (role not readable from the script): approve; ended waiting"
	if got := storyOf(r); got != want {
		t.Errorf("story = %q, want %q", got, want)
	}
}
