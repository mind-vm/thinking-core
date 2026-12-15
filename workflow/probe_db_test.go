package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// The probe on the server, over a shadowAPI: its engine's model is a scripted
// endpoint that reports 11 tokens in and 7 out, priced a micro a token, so a
// call costs callMicros.

var (
	probeActor = Actor{Name: "sam", Roles: []string{"simulator"}}
	// rightAnswer is what the probe scenario expects.
	rightAnswer = fakellm.Script(`answer(JSON.stringify({kunde: "A"}))`)
)

func serverProbe(runs, pass int) string {
	return fmt.Sprintf("name: p\nagent: priced\ninput: x\nmodel: real\nprobe: { runs: %d, pass: %d }\nexpect:\n  status: completed\n  answer: { json: { kunde: A } }\n", runs, pass)
}

func (s *shadowAPI) probeBudget(micros int64) {
	s.t.Helper()
	if _, err := s.pool.Exec(context.Background(), `UPDATE tenants SET probe_budget_micros_month = $2 WHERE id = $1`, s.tenant.ID, micros); err != nil {
		s.t.Fatal(err)
	}
}

func (s *shadowAPI) startProbe(actor Actor, yaml string) (SimulationRecord, error) {
	s.t.Helper()
	sc, err := scenario.Parse([]byte(yaml))
	if err != nil {
		s.t.Fatal(err)
	}
	return s.eng.StartSimulation(context.Background(), s.tenant.ID, actor, SimulationRequest{Scenario: sc})
}

func (s *shadowAPI) awaitProbe(id string) SimulationRecord {
	s.t.Helper()
	var rec SimulationRecord
	eventually(s.t, "probe "+id+" to be done", 30*time.Second, func() bool {
		var err error
		if rec, err = s.eng.Simulation(context.Background(), s.tenant.ID, id); err != nil {
			s.t.Fatal(err)
		}
		return rec.Status == SimDone
	})
	return rec
}

func (s *shadowAPI) used(kind string) int64 {
	s.t.Helper()
	return int64(s.count(`SELECT coalesce(sum(used_micros), 0) FROM simulation_usage WHERE kind = $1`, kind))
}

// (a) No budget is a refusal that names the command; with one, N jobs run and
// the record carries the verdict.
func TestProbeServer_NeedsABudgetThenRunsToAVerdict(t *testing.T) {
	s := newShadowAPI(t, nil, repeatReply(5, rightAnswer)...)
	s.run()
	if _, err := s.startProbe(probeActor, serverProbe(5, 5)); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "workflow tenant probe-budget") {
		t.Fatalf("no budget: %v", err)
	}
	if n := s.count(`SELECT count(*) FROM simulations`); n != 0 {
		t.Errorf("%d rows after a refused probe", n)
	}
	s.probeBudget(100000)
	rec, err := s.startProbe(probeActor, serverProbe(5, 5))
	if err != nil {
		t.Fatal(err)
	}
	if rec.Runs != 5 || rec.Probe == nil || rec.Probe.Required != 5 {
		t.Fatalf("queued record = %+v probe %+v", rec, rec.Probe)
	}
	if n := s.count(`SELECT count(*) FROM river_job WHERE kind = 'simulation_run'`); n != 5 {
		t.Errorf("%d jobs, want 5", n)
	}
	done := s.awaitProbe(rec.ID)
	if done.Probe.Verdict != scenario.ProbeMet || done.Result.Summary.Probe == nil || done.Result.Summary.Probe.Passed != 5 ||
		done.Result.Summary.Probe.CostMicros != 5*callMicros || done.Result.Summary.Probe.Model != "m" {
		t.Fatalf("done = %+v probe %+v", done.Probe, done.Result.Summary.Probe)
	}
	// A request that disagrees with the file is refused, as offline.
	sc, _ := scenario.Parse([]byte(serverProbe(5, 5)))
	if _, err := s.eng.StartSimulation(context.Background(), s.tenant.ID, probeActor, SimulationRequest{Scenario: sc, Runs: 3}); !errors.Is(err, ErrInvalid) {
		t.Errorf("runs 3 against a probe of 5: %v", err)
	}
	// The list shows the verdict without loading a report.
	list, err := s.eng.Simulations(context.Background(), s.tenant.ID, 10)
	if err != nil || len(list) != 1 || list[0].Probe == nil || list[0].Probe.Verdict != scenario.ProbeMet {
		t.Errorf("list = %+v (%v)", list, err)
	}
}

// (b) The two kinds share a ledger table and nothing else: a probe spends the
// probe budget and a shadow run the shadow budget.
func TestProbeServer_OwnLedgerRowAndOwnBudget(t *testing.T) {
	s := newShadowAPI(t, nil, repeatReply(8, rightAnswer)...)
	s.run()
	s.probeBudget(100000)
	rec, err := s.startProbe(probeActor, serverProbe(2, 2))
	if err != nil {
		t.Fatal(err)
	}
	s.awaitProbe(rec.ID)
	if p, sh := s.used("probe"), s.used("shadow"); p != 2*callMicros || sh != 0 {
		t.Fatalf("after a probe: probe %d shadow %d, want %d and 0", p, sh, 2*callMicros)
	}
	// A spent shadow budget does not stop a probe, and the reverse.
	if _, err := s.pool.Exec(context.Background(), `UPDATE tenants SET shadow_budget_micros_month = 0 WHERE id = $1`, s.tenant.ID); err != nil {
		t.Fatal(err)
	}
	rec2, err := s.startProbe(probeActor, serverProbe(2, 2))
	if err != nil {
		t.Fatal(err)
	}
	if v := s.awaitProbe(rec2.ID).Probe.Verdict; v != scenario.ProbeMet {
		t.Errorf("a probe with a zero shadow budget: %s", v)
	}
	if _, err := s.pool.Exec(context.Background(), `UPDATE tenants SET shadow_budget_micros_month = 1000000, probe_budget_micros_month = 0 WHERE id = $1`, s.tenant.ID); err != nil {
		t.Fatal(err)
	}
	sh := s.mustStart(agentShadow("priced"), s.instance("priced", "hi"))
	if res := s.awaitShadow(sh.ID).Result.Runs[0]; res.Model.CostMicros == 0 {
		t.Errorf("a shadow run with a zero probe budget spent nothing: %+v", res)
	}
	if p, shd := s.used("probe"), s.used("shadow"); p != 4*callMicros || shd == 0 {
		t.Errorf("probe %d shadow %d: the shadow run must land in its own row", p, shd)
	}
}

// (c) What was in the ledger before the migration is shadow spend, and the
// shadow upsert still adds to it: the conflict target names the new key.
func TestProbeServer_ExistingLedgerRowIsShadowAndStillUpserts(t *testing.T) {
	s := newShadowAPI(t, nil, fakellm.Script(doneScript))
	s.run()
	ctx := context.Background()
	if _, err := s.pool.Exec(ctx, `INSERT INTO simulation_usage (tenant_id, period_start, used_micros) VALUES ($1, $2, 100)`,
		s.tenant.ID, periodStart(time.Now())); err != nil {
		t.Fatal(err)
	}
	var kind string
	if err := s.pool.QueryRow(ctx, `SELECT kind FROM simulation_usage WHERE tenant_id = $1`, s.tenant.ID).Scan(&kind); err != nil || kind != "shadow" {
		t.Fatalf("pre-existing row kind %q (%v)", kind, err)
	}
	s.awaitShadow(s.mustStart(agentShadow("priced"), s.instance("priced", "hi")).ID)
	if got := s.used("shadow"); got != 100+callMicros {
		t.Errorf("shadow ledger %d, want %d: the upsert did not add to the existing row", got, 100+callMicros)
	}
	if n := s.count(`SELECT count(*) FROM simulation_usage`); n != 1 {
		t.Errorf("%d ledger rows, want the one", n)
	}
}

// (d) A probe whose budget runs out ends its later runs in error without
// asking the model, and says incomplete, not missed.
func TestProbeServer_BudgetExhaustedMidProbeIsIncomplete(t *testing.T) {
	s := newShadowAPI(t, nil, repeatReply(10, rightAnswer)...)
	s.run()
	s.probeBudget(2 * callMicros)
	rec, err := s.startProbe(probeActor, serverProbe(6, 6))
	if err != nil {
		t.Fatal(err)
	}
	done := s.awaitProbe(rec.ID)
	p := done.Result.Summary.Probe
	if done.Probe.Verdict != scenario.ProbeIncomplete || p.Errors == 0 || p.Passed >= 6 {
		t.Fatalf("verdict %s, probe %+v", done.Probe.Verdict, p)
	}
	if n := len(s.srv.Requests()); n >= 6 {
		t.Errorf("the model was asked %d times for 6 runs on a budget of 2 calls", n)
	}
	for _, r := range done.Result.Runs {
		if r.Status == scenario.StatusError && !strings.Contains(r.Failure, "could not be asked") {
			t.Errorf("error run says %q", r.Failure)
		}
	}
}

// (e, f) The role is the engine's: the tenant token and the simulator role
// start a probe, nobody else does, and the assistant's actor never does.
func TestProbeServer_RoleIsEnforcedInTheEngine(t *testing.T) {
	s := newShadowAPI(t, nil, repeatReply(3, rightAnswer)...)
	s.probeBudget(100000)
	for name, a := range map[string]Actor{
		"no roles":  {Name: "nora"},
		"author":    {Name: "ann", Roles: []string{AuthorRole}},
		"publisher": {Name: "pat", Roles: []string{PublisherRole}},
	} {
		if _, err := s.startProbe(a, serverProbe(1, 1)); !errors.Is(err, ErrForbidden) {
			t.Errorf("%s: %v, want ErrForbidden", name, err)
		}
	}
	for name, a := range map[string]Actor{
		"assistant":       {Name: "agent:author-1", Roles: []string{"simulator", AuthorRole}},
		"assistant admin": {Name: "agent:author-1", Admin: true},
	} {
		if _, err := s.startProbe(a, serverProbe(1, 1)); !errors.Is(err, ErrForbidden) {
			t.Errorf("%s: %v, want ErrForbidden", name, err)
		}
	}
	if n := s.count(`SELECT count(*) FROM simulations`); n != 0 {
		t.Errorf("%d rows written by refused probes", n)
	}
	for name, a := range map[string]Actor{"simulator": probeActor, "tenant": {Name: "root", Admin: true}} {
		if _, err := s.startProbe(a, serverProbe(1, 1)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// (h) The proposal check stays deterministic: a probe is not evidence.
func TestProbeServer_ProposalPathsRefuseAProbeScenario(t *testing.T) {
	sc, err := scenario.Parse([]byte(serverProbe(3, 3)))
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckScenario(sc, ""); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "probe") {
		t.Errorf("CheckScenario: %v", err)
	}
	ar := newAuthoringRig(t)
	c := ar.confirmedCase()
	if _, err := ar.eng.SubmitScenarios(context.Background(), ar.tenant.ID, bobActor, c.ID, []*scenario.Scenario{sc}, ""); !errors.Is(err, ErrInvalid) {
		t.Errorf("SubmitScenarios with a probe: %v", err)
	}
}

// (i) The review names, for each pinned agent version, the latest finished
// non-draft probe, and says none when there is none.
func TestProbeServer_ReviewListsTheLatestProbePerPinnedAgent(t *testing.T) {
	ar := newAuthoringRig(t)
	ctx, tid := context.Background(), ar.tenant.ID
	p := ar.checked(ar.propose(checkCode, nil))
	rv, err := ar.eng.Review(ctx, tid, publisherActor, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rv.Probes) != 1 || rv.Probes[0].Agent != "klassifizieren" || rv.Probes[0].Version != 1 || rv.Probes[0].Verdict != ProbeNone {
		t.Fatalf("probes before any probe = %+v", rv.Probes)
	}
	insert := func(version int, draft bool, passed, required int, ago time.Duration) string {
		doc, _ := json.Marshal(definitionDoc{ID: "klassifizieren", Version: version, Model: "m", Packs: []string{}, AllowIrreversible: []string{}, Draft: draft})
		var id string
		if err := ar.pool.QueryRow(ctx,
			`INSERT INTO simulations (tenant_id, created_by, scenario, definition, policy, runs, status, passed, finished_at, pass_required)
			 VALUES ($1, 'sam', '{"name":"p"}', $2::json, '{}', 10, 'done', $3, now() - $5 * interval '1 second', $4) RETURNING id::text`,
			tid, string(doc), passed, required, int(ago.Seconds())).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	insert(1, false, 10, 10, 3*time.Hour)       // older
	newest := insert(1, false, 7, 9, time.Hour) // the one to show: missed
	insert(1, true, 10, 10, time.Minute)        // a draft is not the published text
	insert(2, false, 10, 10, time.Minute)       // another version
	rv, err = ar.eng.Review(ctx, tid, publisherActor, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	got := rv.Probes[0]
	if got.Simulation != newest || got.Passed != 7 || got.Required != 9 || got.Runs != 10 || got.Verdict != scenario.ProbeMissed || got.FinishedAt == nil {
		t.Errorf("probe = %+v, want the newest finished non-draft probe of klassifizieren@1", got)
	}
	if got.FinishedAt.Location() != time.UTC {
		t.Errorf("finished_at is in zone %s, want UTC", got.FinishedAt.Location())
	}
	// A probe of a draft or another version never shows; the probe is not a
	// gate either: the proposal's status did not move.
	if rv.Proposal.Status != ProposalReady {
		t.Errorf("status %s", rv.Proposal.Status)
	}
}

// (j) A probe is an ordinary scenario simulation to whoever reads those.
func TestProbeServer_SimulationReadsAreTheOrdinaryOnes(t *testing.T) {
	s := newShadowAPI(t, nil, repeatReply(2, rightAnswer)...)
	s.run()
	s.probeBudget(100000)
	rec, err := s.startProbe(probeActor, serverProbe(2, 2))
	if err != nil {
		t.Fatal(err)
	}
	done := s.awaitProbe(rec.ID)
	if done.CreatedBy != "sam" || done.Result == nil {
		t.Errorf("record = %+v", done)
	}
	// And a shadow reader still does not see it, as for every scenario.
	if _, err := s.eng.ShadowRun(context.Background(), s.tenant.ID, s.shadowActor(), rec.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("a probe through the shadow door: %v", err)
	}
}

// (k) Unpriced definitions are refused: the call would be the one the ledger
// does not count.
func TestProbeServer_RefusesUnpricedDefinitions(t *testing.T) {
	s := newShadowAPI(t, nil)
	s.probeBudget(100000)
	ctx := context.Background()
	if _, err := s.eng.PutDefinition(ctx, s.tenant.ID, Definition{ID: "free", Model: "m"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.startProbe(probeActor, strings.Replace(serverProbe(2, 2), "agent: priced", "agent: free", 1)); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "no pricing") {
		t.Errorf("unpriced agent: %v", err)
	}
	wf := Definition{ID: "boss", Kind: KindWorkflow, Agents: map[string]int{"free": 0}, Code: `return agent("free", "x");`}
	if _, err := s.eng.PutDefinition(ctx, s.tenant.ID, wf); err != nil {
		t.Fatal(err)
	}
	yaml := "name: w\nworkflow: boss\ninput: null\nmodel: real\nprobe: { runs: 2 }\nexpect:\n  status: completed\n"
	if _, err := s.startProbe(probeActor, yaml); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "free") {
		t.Errorf("unpriced child: %v", err)
	}
}

// (l) A worker with no model client says so, and the worker turns that into an
// error run on the last attempt (the same path as every simulation job), not a
// miss. Options.LLM is required to start a worker, so the job is called directly.
func TestProbeServer_EngineWithoutAModelClientGivesTheErrorText(t *testing.T) {
	s := newShadowAPI(t, nil)
	s.probeBudget(100000)
	rec, err := s.startProbe(probeActor, serverProbe(1, 1))
	if err != nil {
		t.Fatal(err)
	}
	var scJSON, defJSON, polJSON string
	if err := s.pool.QueryRow(context.Background(), `SELECT scenario::text, definition::text, policy::text FROM simulations WHERE id = $1`, rec.ID).
		Scan(&scJSON, &defJSON, &polJSON); err != nil {
		t.Fatal(err)
	}
	s.eng.opts.LLM = nil
	_, err = s.eng.probeJob(context.Background(), SimulationRunArgs{SimulationID: rec.ID, Run: 1}, scJSON, defJSON, polJSON, s.tenant.ID)
	if err == nil || !strings.Contains(err.Error(), "no model client") {
		t.Errorf("probeJob without a client: %v", err)
	}
	if n := len(s.srv.Requests()); n != 0 {
		t.Errorf("%d requests", n)
	}
}

// A draft sets its own pricing, and the budget is counted in it: only the
// tenant token may probe one, whatever the simulator role allows.
func TestProbeServer_DraftNeedsTheTenantToken(t *testing.T) {
	s := newShadowAPI(t, nil, repeatReply(2, rightAnswer)...)
	s.run()
	s.probeBudget(100000)
	ctx := context.Background()
	draft := Definition{ID: "mine", Model: "m", Pricing: json.RawMessage(`{"input_micros_per_mtok":1,"output_micros_per_mtok":1}`)}
	sc, _ := scenario.Parse([]byte(strings.Replace(serverProbe(2, 2), "agent: priced", "agent: mine", 1)))

	_, err := s.eng.StartSimulation(ctx, s.tenant.ID, probeActor, SimulationRequest{Scenario: sc, Definition: &draft})
	if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "needs the tenant token") {
		t.Fatalf("simulator + request draft: %v", err)
	}
	inline := serverProbe(2, 2) + "definition: {id: mine, model: m, pricing: {input_micros_per_mtok: 1, output_micros_per_mtok: 1}}\n"
	inline = strings.Replace(inline, "agent: priced\n", "", 1)
	if isc, perr := scenario.Parse([]byte(inline)); perr != nil {
		t.Fatal(perr)
	} else if _, err := s.eng.StartSimulation(ctx, s.tenant.ID, probeActor, SimulationRequest{Scenario: isc}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("simulator + inline draft: %v", err)
	}
	if n := s.count(`SELECT count(*) FROM simulations`); n != 0 || len(s.srv.Requests()) != 0 {
		t.Fatalf("%d rows, %d model calls after refused drafts", n, len(s.srv.Requests()))
	}
	if _, err := s.eng.StartSimulation(ctx, s.tenant.ID, Actor{Name: "root", Admin: true}, SimulationRequest{Scenario: sc, Definition: &draft}); err != nil {
		t.Errorf("admin + draft: %v", err)
	}
	if _, err := s.startProbe(probeActor, serverProbe(2, 2)); err != nil {
		t.Errorf("simulator + published: %v", err)
	}
}
