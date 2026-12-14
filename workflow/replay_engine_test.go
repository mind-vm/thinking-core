package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
	"github.com/mind-vm/thinking-core/workflow/internal/pgtest"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// replayAPI is a rig whose engine has the simulation packs, one effect and
// agents answered by the model a request names, so a workflow runs for real
// (children included) and a replay of it can be compared with what ran.
type replayAPI struct {
	*rig
	sim     *simCaps
	deliver atomic.Int64
	actor   Actor
}

func newReplayAPI(t *testing.T, replies map[string][]string, mod func(*Options)) *replayAPI {
	t.Helper()
	a := &replayAPI{sim: newSimCaps(), actor: Actor{Name: "ci", Roles: []string{ReplayRole}}}
	a.rig = rigOn(t, pgtest.New(t), fakellm.NewByModel(t, replies), func(o *Options) {
		o.Capabilities = a.sim.caps
		o.Effects = map[string]Effect{"mailEffect": {
			Class: sandbox.Irreversible, Prompt: "declare function mailEffect(to: {to: string}): {id: string, status: string};",
			Targets: firstTo,
			Deliver: func(context.Context, Delivery) error { a.deliver.Add(1); return nil },
		}}
		if mod != nil {
			mod(o)
		}
	})
	if _, err := a.pool.Exec(context.Background(), `UPDATE tenants SET policy = $2::json WHERE id = $1`, a.tenant.ID,
		`{"approvers":[{"functions":["createInvoice"],"roles":["finance"]}]}`); err != nil {
		t.Fatal(err)
	}
	return a
}

func (a *replayAPI) startReplay(actor Actor, yaml string, ids ...string) (ReplayRecord, error) {
	a.t.Helper()
	sc, err := scenario.Parse([]byte(yaml))
	if err != nil {
		a.t.Fatal(err)
	}
	return a.eng.StartReplay(context.Background(), a.tenant.ID, actor, ReplayRequest{Scenario: sc, Instances: ids})
}

func (a *replayAPI) mustReplay(yaml string, ids ...string) ReplayRecord {
	a.t.Helper()
	rec, err := a.startReplay(a.actor, yaml, ids...)
	if err != nil {
		a.t.Fatalf("StartReplay: %v", err)
	}
	return rec
}

func (a *replayAPI) awaitReplay(id string) ReplayRecord {
	a.t.Helper()
	var rec ReplayRecord
	eventually(a.t, "replay "+id+" to be done", 30*time.Second, func() bool {
		var err error
		if rec, err = a.eng.ReplayRun(context.Background(), a.tenant.ID, a.actor, id); err != nil {
			a.t.Fatal(err)
		}
		return rec.Status == SimDone
	})
	return rec
}

// counts is the number of rows production tables hold, which a replay must
// leave exactly as it found them.
func (a *replayAPI) counts() map[string]int {
	out := map[string]int{}
	for _, tbl := range []string{"agents", "approvals", "outbox", "events", "webhook_deliveries", "pack_calls", "steps", "signals"} {
		out[tbl] = a.count(`SELECT count(*) FROM ` + tbl)
	}
	return out
}

const fullWorkflow = `
const c = crm.lookup("acme");
const ok = approve("finance", { n: 1 });
mailEffect({ to: input.to });
const p = signal("go");
const x = agent("clerk", "one");
const y = agent("clerk", "two");
return { c, ok, n: p.n, x, y };`

// finishedFull runs fullWorkflow for real to its end: a pack read, an approval,
// an effect, a signal and a child started twice with different outputs.
func (a *replayAPI) finishedFull() Agent {
	a.t.Helper()
	a.defineAgent("clerk", "clerk-m")
	a.defineParent("wf", fullWorkflow, []string{"clerk"}, "crm.lookup", "mailEffect")
	if _, err := a.eng.PutDefinition(context.Background(), a.tenant.ID, Definition{
		ID: "wf", Kind: KindWorkflow, Code: fullWorkflow, Agents: map[string]int{"clerk": 0},
		Packs: []string{"crm.lookup", "mailEffect"}, AllowIrreversible: []string{"mailEffect"},
	}); err != nil {
		a.t.Fatal(err)
	}
	a.run()
	ag := a.startInstance("wf", `{"to":"a@example.com"}`)
	ap := a.waitApproval("pending")
	if err := a.decide(ap.ID, true, Actor{Name: "fiona", Roles: []string{"finance"}}); err != nil {
		a.t.Fatal(err)
	}
	a.mustSend(ag.ID, "go", `{"n":3}`)
	return a.waitStatus(ag.ID, StatusCompleted, wait)
}

var fullReplies = map[string][]string{"clerk-m": {
	fakellm.Script(`answer("first-answer")`), fakellm.Script(`answer("second-answer")`),
}}

func replayOf(def string) string { return "name: r\nworkflow: " + def + "\nreplay: {}\n" }

func onlyRun(t *testing.T, rec ReplayRecord) scenario.Result {
	t.Helper()
	if rec.Result == nil || len(rec.Result.Runs) != 1 {
		t.Fatalf("no single run in %+v", rec.Result)
	}
	return rec.Result.Runs[0]
}

// The headline: an unchanged workflow replayed from its own record leaves it
// nowhere, and costs production nothing. Pack read, approval, effect, signal and
// two children with different outputs are all answered from what ran.
func TestReplayEngine_UnchangedCodeFollowsTheRecord(t *testing.T) {
	a := newReplayAPI(t, fullReplies, nil)
	ag := a.finishedFull()
	if got := *ag.Output; !strings.Contains(got, "first-answer") || !strings.Contains(got, "second-answer") {
		t.Fatalf("v1 output = %s", got)
	}
	reals, delivered, requests := a.sim.reals(), a.deliver.Load(), len(a.llm.Requests())
	before := a.counts()

	rec := a.mustReplay(replayOf("wf"), ag.ID)
	if rec.Runs != 1 || rec.Sources != 1 || rec.ExpiresAt == nil {
		t.Fatalf("record = %+v", rec)
	}
	res := onlyRun(t, a.awaitReplay(rec.ID))
	if res.Status != scenario.StatusCompleted {
		t.Fatalf("status %s: %s (waiting %+v, gaps %+v)", res.Status, res.Failure, res.WaitingFor, res.Gaps)
	}
	if res.Replay == nil || res.Replay.Divergence != nil {
		t.Fatalf("replay = %+v, want to follow the record", res.Replay)
	}
	if res.Source == nil || res.Source.InstanceID != ag.ID {
		t.Errorf("source = %+v", res.Source)
	}
	d := res.Diff
	if d == nil || !d.CallsSame || len(d.Effects.OnlyReal) != 0 || len(d.Effects.OnlyShadow) != 0 || len(d.Agents) != 0 {
		t.Fatalf("diff = %+v", d)
	}
	if d.Status.Real != "completed" || d.Status.Shadow != scenario.StatusCompleted || len(d.Approvals.Real) != 1 || len(d.Approvals.Shadow) != 1 {
		t.Errorf("diff status/approvals = %+v %+v", d.Status, d.Approvals)
	}
	if d.OutputSame == nil || !*d.OutputSame {
		t.Errorf("output_same = %v, the replay returned something else than production did", d.OutputSame)
	}
	if len(res.Gaps) != 0 {
		t.Errorf("gaps = %+v", res.Gaps)
	}
	if n := len(a.llm.Requests()); n != requests {
		t.Errorf("the replay made %d model requests", n-requests)
	}
	if a.sim.reals() != reals || a.deliver.Load() != delivered {
		t.Errorf("the replay reached the world: reads %d->%d, deliveries %d->%d", reals, a.sim.reals(), delivered, a.deliver.Load())
	}
	after := a.counts()
	for tbl, n := range before {
		if after[tbl] != n {
			t.Errorf("%s rows %d -> %d: a replay writes only its own rows", tbl, n, after[tbl])
		}
	}
}

// A new version that mails someone else is where the record is left: at the
// effect's own index, with the old mail only on the real side.
func TestReplayEngine_ChangedRecipientDivergesAtTheEffect(t *testing.T) {
	a := newReplayAPI(t, fullReplies, nil)
	ag := a.finishedFull()
	v2 := strings.Replace(fullWorkflow, "mailEffect({ to: input.to })", `mailEffect({ to: "b@example.com" })`, 1)
	draft := Definition{ID: "wf", Kind: KindWorkflow, Code: v2, Agents: map[string]int{"clerk": 0},
		Packs: []string{"crm.lookup", "mailEffect"}, AllowIrreversible: []string{"mailEffect"}}
	sc, err := scenario.Parse([]byte(replayOf("wf")))
	if err != nil {
		t.Fatal(err)
	}
	rec, err := a.eng.StartReplay(context.Background(), a.tenant.ID, a.actor, ReplayRequest{Scenario: sc, Definition: &draft, Instances: []string{ag.ID}})
	if err != nil {
		t.Fatal(err)
	}
	res := onlyRun(t, a.awaitReplay(rec.ID))
	if res.Replay == nil || res.Replay.Divergence == nil {
		t.Fatalf("replay = %+v (status %s: %s)", res.Replay, res.Status, res.Failure)
	}
	var want int
	if err := a.pool.QueryRow(context.Background(), `SELECT call_index FROM pack_calls WHERE session_id = $1 AND name = 'mailEffect'`, ag.ID).Scan(&want); err != nil {
		t.Fatal(err)
	}
	dv := res.Replay.Divergence
	if dv.Index != want || !strings.Contains(dv.Was+dv.Now, "mailEffect") || !strings.Contains(dv.Was+dv.Now, "other arguments") {
		t.Errorf("divergence = %+v, want mailEffect with other arguments at index %d", dv, want)
	}
	d := res.Diff
	if d == nil || len(d.Effects.OnlyReal) != 1 || string(d.Effects.OnlyReal[0].Args) != `[{"to":"a@example.com"}]` ||
		len(d.Effects.OnlyShadow) != 1 || string(d.Effects.OnlyShadow[0].Args) != `[{"to":"b@example.com"}]` {
		t.Errorf("effects diff = %+v", d)
	}
}

// What a person is told when an instance cannot be replayed says what to do
// instead, and nothing is queued: a waiting one goes to the migration dry run,
// an agent to a shadow run, a child to its parent, one that continued as new to
// the run it means.
func TestReplayEngine_RefusesWhatItCannotAnswerFrom(t *testing.T) {
	a := newReplayAPI(t, fullReplies, nil)
	ag := a.finishedFull()
	a.defineWorkflow("loop", `if (when("below two", input.n < 2)) { return continueAsNew({ n: input.n + 1 }); } return "done";`)
	a.defineWorkflow("other", `return 1;`)
	a.defineWorkflow("park", `return signal("never");`)
	a.defineAgent("solo", "solo-m")
	ctx := context.Background()

	cont := a.startInstance("loop", `{"n":0}`)
	a.waitStatus(cont.ID, StatusCompleted, wait)
	waiting := a.startInstance("park", `null`)
	a.waitStatus(waiting.ID, StatusWaiting, wait)
	agent, err := a.eng.Start(ctx, a.tenant.ID, StartSpec{Definition: "solo", Message: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	child := a.children(ag.ID)[0]
	oth := a.startInstance("other", `null`)
	a.waitStatus(oth.ID, StatusCompleted, wait)
	foreign, _, err := a.eng.CreateTenant(ctx, "elsewhere")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.eng.PutDefinition(ctx, foreign.ID, Definition{ID: "wf", Kind: KindWorkflow, Code: `return 1;`}); err != nil {
		t.Fatal(err)
	}
	fa, err := a.eng.Start(ctx, foreign.ID, StartSpec{Definition: "wf", Input: json.RawMessage(`null`)})
	if err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct{ name, id, yaml, want string }{
		{"waiting", waiting.ID, replayOf("park"), "migration dry run"},
		{"agent", agent.ID, replayOf("wf"), "shadow run"},
		{"child", child.ID, replayOf("wf"), "child of another instance"},
		{"other definition", oth.ID, replayOf("wf"), "an instance of other, not of wf"},
		{"continued as new", cont.ID, replayOf("loop"), "continued as new"},
	} {
		sc, err := scenario.Parse([]byte(c.yaml))
		if err != nil {
			t.Fatal(err)
		}
		_, err = a.eng.StartReplay(ctx, a.tenant.ID, a.actor, ReplayRequest{Scenario: sc, Instances: []string{c.id}})
		if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want a refusal mentioning %q", c.name, err, c.want)
		}
	}
	// Another tenant's instance does not exist for the caller.
	if _, err := a.startReplay(a.actor, replayOf("wf"), fa.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("another tenant's instance: %v, want ErrNotFound", err)
	}
	if n := a.count(`SELECT count(*) FROM simulations WHERE kind = 'replay'`); n != 0 {
		t.Errorf("%d replays queued by refused requests", n)
	}
	// A replay without a source is a simulation, and one with both is ambiguous.
	if _, err := a.startReplay(a.actor, replayOf("wf")); !errors.Is(err, ErrInvalid) {
		t.Errorf("no source: %v", err)
	}
	if _, err := a.startReplay(a.actor, "name: r\nworkflow: wf\n", ag.ID); !errors.Is(err, ErrInvalid) {
		t.Errorf("no replay block: %v", err)
	}
}

// Replay is a role of its own, shadow implies it, and the simulator, who may
// write scenarios, never reads production data through it.
func TestReplayEngine_Roles(t *testing.T) {
	a := newReplayAPI(t, fullReplies, nil)
	ag := a.finishedFull()
	ctx := context.Background()
	for _, c := range []struct {
		name  string
		actor Actor
		ok    bool
	}{
		{"replay", Actor{Name: "ci", Roles: []string{ReplayRole}}, true},
		{"shadow", Actor{Name: "auditor", Roles: []string{ShadowRole}}, true},
		{"admin", Actor{Name: "root", Admin: true}, true},
		{"simulator", Actor{Name: "assistant", Roles: []string{"simulator"}}, false},
		{"none", Actor{Name: "nobody"}, false},
	} {
		rec, err := a.startReplay(c.actor, replayOf("wf"), ag.ID)
		if c.ok != (err == nil) || (!c.ok && !errors.Is(err, ErrForbidden)) {
			t.Errorf("%s: StartReplay = %v", c.name, err)
		}
		_, e1 := a.eng.ReplayRun(ctx, a.tenant.ID, c.actor, a.firstReplay())
		_, e2 := a.eng.Replays(ctx, a.tenant.ID, c.actor, 10)
		e3 := a.eng.DeleteReplay(ctx, a.tenant.ID, c.actor, "00000000-0000-4000-8000-000000000000")
		if !c.ok {
			for i, e := range []error{e1, e2, e3} {
				if !errors.Is(e, ErrForbidden) {
					t.Errorf("%s: read route %d = %v, want ErrForbidden", c.name, i, e)
				}
			}
		} else if err == nil {
			a.awaitReplay(rec.ID)
		}
	}
}

func (a *replayAPI) firstReplay() string {
	var id string
	_ = a.pool.QueryRow(context.Background(), `SELECT coalesce(min(id::text), '00000000-0000-4000-8000-000000000000') FROM simulations WHERE kind = 'replay'`).Scan(&id)
	return id
}

// A replay is production data: the simulator's reads (and so the coverage and
// the routes built on them) never see one, shadow runs are not replays, and a
// replay is not a shadow run.
func TestReplayEngine_IsInvisibleToTheOtherKinds(t *testing.T) {
	a := newReplayAPI(t, fullReplies, nil)
	ag := a.finishedFull()
	ctx := context.Background()
	rec := a.mustReplay(replayOf("wf"), ag.ID)
	a.awaitReplay(rec.ID)

	if _, err := a.eng.Simulation(ctx, a.tenant.ID, rec.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("Simulation(replay) = %v, want ErrNotFound", err)
	}
	sims, err := a.eng.Simulations(ctx, a.tenant.ID, 50)
	if err != nil || len(sims) != 0 {
		t.Errorf("Simulations = %d, %v: a replay is listed among the simulator's", len(sims), err)
	}
	if _, err := a.eng.ShadowRun(ctx, a.tenant.ID, Actor{Roles: []string{ShadowRole}}, rec.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("ShadowRun(replay) = %v, want ErrNotFound", err)
	}
	if err := a.eng.DeleteShadowRun(ctx, a.tenant.ID, Actor{Admin: true}, rec.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("DeleteShadowRun(replay) = %v, want ErrNotFound", err)
	}
	shadows, err := a.eng.ShadowRuns(ctx, a.tenant.ID, Actor{Admin: true}, 50)
	if err != nil || len(shadows) != 0 {
		t.Errorf("ShadowRuns = %d, %v", len(shadows), err)
	}

	// The other way: a simulation and a shadow row are not the replay's to read.
	var other string
	if err := a.pool.QueryRow(ctx,
		`INSERT INTO simulations (tenant_id, created_by, scenario, definition, policy, runs, status, kind, hosts)
		 SELECT tenant_id, created_by, scenario, definition, policy, runs, 'done', 'shadow', '{}' FROM simulations WHERE id = $1 RETURNING id::text`, rec.ID).Scan(&other); err != nil {
		t.Fatal(err)
	}
	if _, err := a.eng.ReplayRun(ctx, a.tenant.ID, a.actor, other); !errors.Is(err, ErrNotFound) {
		t.Errorf("ReplayRun(shadow) = %v, want ErrNotFound", err)
	}
	rs, err := a.eng.Replays(ctx, a.tenant.ID, a.actor, 50)
	if err != nil || len(rs) != 1 || rs[0].ID != rec.ID {
		t.Errorf("Replays = %+v, %v, want only the replay", rs, err)
	}
}

// The run is stored against the record it was queued for: a record that
// changed after the POST is not the one the person asked about.
func TestReplayEngine_ChangedRecordIsAnErrorRun(t *testing.T) {
	a := newReplayAPI(t, fullReplies, nil)
	ag := a.finishedFull()
	a.eng.hooks.beforeSimulate = func(string, int) {
		if _, err := a.pool.Exec(context.Background(), `UPDATE pack_calls SET err = 'tampered' WHERE session_id = $1 AND call_index = 0`, ag.ID); err != nil {
			panic(err)
		}
	}
	rec := a.mustReplay(replayOf("wf"), ag.ID)
	res := onlyRun(t, a.awaitReplay(rec.ID))
	if res.Status != scenario.StatusError || !strings.Contains(res.Failure, "record changed since the replay was queued") {
		t.Errorf("status %s: %q", res.Status, res.Failure)
	}
}

// A replay holds production data, so the sweep deletes it at its retention.
func TestReplayEngine_ExpiredReplaysArePurged(t *testing.T) {
	now := time.Now()
	var clock atomic.Int64
	clock.Store(now.UnixNano())
	a := newReplayAPI(t, fullReplies, func(o *Options) {
		o.Now = func() time.Time { return time.Unix(0, clock.Load()) }
		o.ReplayRetention = 24 * time.Hour
	})
	ag := a.finishedFull()
	ctx := context.Background()
	rec := a.mustReplay(replayOf("wf"), ag.ID)
	a.awaitReplay(rec.ID)
	if n, err := a.eng.purgeShadowRuns(ctx); err != nil || n != 0 {
		t.Fatalf("purged %d (%v) before the retention passed", n, err)
	}
	clock.Store(now.Add(25 * time.Hour).UnixNano())
	if n, err := a.eng.purgeShadowRuns(ctx); err != nil || n != 1 {
		t.Fatalf("purged %d (%v), want 1", n, err)
	}
	if _, err := a.eng.ReplayRun(ctx, a.tenant.ID, a.actor, rec.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("a purged replay: %v, want ErrNotFound", err)
	}
}

// A replay takes a slot of the same quota as simulations and shadow runs: a
// queued row of any kind blocks it, and a queued replay blocks the others.
func TestReplayEngine_SharesTheQuota(t *testing.T) {
	a := newReplayAPI(t, fullReplies, func(o *Options) { o.MaxActiveSimulations = 1 })
	ag := a.finishedFull()
	ctx := context.Background()
	hold := func(kind string) {
		t.Helper()
		if _, err := a.pool.Exec(ctx,
			`INSERT INTO simulations (tenant_id, created_by, scenario, definition, policy, runs, status, kind, hosts)
			 VALUES ($1, 'x', '{}', '{}', '{}', 1, 'queued', $2, '{}')`, a.tenant.ID, kind); err != nil {
			t.Fatal(err)
		}
	}
	release := func() {
		t.Helper()
		if _, err := a.pool.Exec(ctx, `DELETE FROM simulations`); err != nil {
			t.Fatal(err)
		}
	}
	for _, kind := range []string{"scenario", "shadow", "replay"} {
		hold(kind)
		if _, err := a.startReplay(a.actor, replayOf("wf"), ag.ID); !errors.Is(err, ErrQuota) {
			t.Errorf("StartReplay with a queued %s = %v, want ErrQuota", kind, err)
		}
		release()
	}
	hold("replay")
	if _, err := a.eng.StartSimulation(ctx, a.tenant.ID, Actor{Admin: true}, SimulationRequest{Scenario: mustScenario(t, "name: s\nworkflow: wf\ninput: null\nexpect: {allow_gaps: true}\n")}); !errors.Is(err, ErrQuota) {
		t.Errorf("a simulation beside a queued replay: %v, want ErrQuota", err)
	}
	release()
	a.awaitReplay(a.mustReplay(replayOf("wf"), ag.ID).ID)
}

// A window replays the newest ended instances of the definition, newest first.
func TestReplayEngine_WindowTakesTheNewestEndedInstances(t *testing.T) {
	a := newReplayAPI(t, nil, nil)
	a.defineWorkflow("quick", `return input.n;`)
	a.run()
	var ids []string
	for n := 0; n < 3; n++ {
		ag := a.startInstance("quick", `{"n":`+string(rune('0'+n))+`}`)
		a.waitStatus(ag.ID, StatusCompleted, wait)
		ids = append(ids, ag.ID)
	}
	sc := mustScenario(t, replayOf("quick"))
	now := time.Now()
	rec, err := a.eng.StartReplay(context.Background(), a.tenant.ID, a.actor, ReplayRequest{
		Scenario: sc, Window: &ShadowWindow{Since: now.Add(-time.Hour), Until: now.Add(time.Hour), Limit: 2}})
	if err != nil {
		t.Fatal(err)
	}
	got := a.awaitReplay(rec.ID)
	if got.Runs != 2 || len(got.Result.Runs) != 2 {
		t.Fatalf("runs = %d", got.Runs)
	}
	for i, want := range []string{ids[2], ids[1]} {
		if r := got.Result.Runs[i]; r.Source == nil || r.Source.InstanceID != want || r.Replay == nil || r.Replay.Divergence != nil {
			t.Errorf("run %d = source %+v replay %+v, want %s following its record", i+1, r.Source, r.Replay, want)
		}
	}
}

func mustScenario(t *testing.T, y string) *scenario.Scenario {
	t.Helper()
	sc, err := scenario.Parse([]byte(y))
	if err != nil {
		t.Fatal(err)
	}
	return sc
}

// A webhook-started instance keeps its origin in the replay: what it sent is
// foreign text, so mailing the address it names asks a person, as it did. A
// replay that dropped the origin would send the mail without the question.
func TestReplayEngine_WebhookSourceKeepsItsOrigin(t *testing.T) {
	a := newReplayAPI(t, nil, nil)
	ctx := context.Background()
	if _, err := a.eng.PutDefinition(ctx, a.tenant.ID, Definition{
		ID: "hook", Kind: KindWorkflow, Packs: []string{"mailEffect"}, AllowIrreversible: []string{"mailEffect"},
		Code: `mailEffect({ to: input.to }); return "sent";`,
	}); err != nil {
		t.Fatal(err)
	}
	a.run()
	ag, err := a.eng.Start(ctx, a.tenant.ID, StartSpec{Definition: "hook", Foreign: true, Input: json.RawMessage(`{"to":"x@evil.test"}`)})
	if err != nil {
		t.Fatal(err)
	}
	ap := a.waitApproval("pending")
	if ap.Func != "mailEffect" {
		t.Fatalf("approval %+v: the foreign address must ask a person", ap)
	}
	if err := a.decide(ap.ID, true, Actor{Name: "al", Roles: []string{"approver"}}); err != nil {
		t.Fatal(err)
	}
	a.waitStatus(ag.ID, StatusCompleted, wait)

	rec := a.mustReplay(replayOf("hook"), ag.ID)
	res := onlyRun(t, a.awaitReplay(rec.ID))
	if res.Status != scenario.StatusCompleted || len(res.Approvals) != 1 || res.Approvals[0].Call != "mailEffect" || res.Approvals[0].Answer != "approve" {
		t.Fatalf("status %s approvals %+v (%s): the replay did not ask about the foreign address", res.Status, res.Approvals, res.Failure)
	}
	if res.Replay == nil || res.Replay.Divergence != nil || !contains(res.Replay.Limited, "input_redacted_at_rest") {
		t.Errorf("replay = %+v, want no divergence and the limit named", res.Replay)
	}
	var src string
	if err := a.pool.QueryRow(ctx, `SELECT sources::text FROM simulations WHERE id = $1`, rec.ID).Scan(&src); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(src, `"input"`) || !strings.Contains(src, `"origin":"webhook"`) || !strings.Contains(src, `"fingerprint"`) {
		t.Errorf("stored sources = %s: want the origin and the record's fingerprint, and no input", src)
	}
}

// The recorded winner of a race wins in the replay though the loser is listed
// first: stubbed children all end at once, so the loser must be told apart as
// one that never ended, or the first listed would win (and a killed one would
// make race() throw).
func TestReplayEngine_RaceKeepsProductionsWinner(t *testing.T) {
	a := newReplayAPI(t, map[string][]string{
		"win-m":  {fakellm.Script(`answer("winner")`)},
		"lose-m": {fakellm.Hang},
	}, nil)
	a.defineAgent("loser", "lose-m")
	a.defineAgent("winner", "win-m")
	a.defineParent("wf", `return race([() => agent("loser", "x"), () => agent("winner", "y")]);`, []string{"loser", "winner"})
	a.run()
	ag := a.startInstance("wf", `null`)
	got := a.waitStatus(ag.ID, StatusCompleted, wait)
	if got.Output == nil || *got.Output != `{"index":1,"value":"winner"}` {
		t.Fatalf("production output = %v", got.Output)
	}
	rec := a.mustReplay(replayOf("wf"), ag.ID)
	res := onlyRun(t, a.awaitReplay(rec.ID))
	if res.Status != scenario.StatusCompleted {
		t.Fatalf("status %s: %s", res.Status, res.Failure)
	}
	if res.Diff == nil || res.Diff.OutputSame == nil || !*res.Diff.OutputSame {
		t.Errorf("diff = %+v: the replay's race went to another branch than production's", res.Diff)
	}
	if res.Replay == nil || res.Replay.Divergence != nil {
		t.Errorf("replay = %+v", res.Replay)
	}
}

// A parent killed while it waits for a child never saw the wait decided, so the
// replay of identical code leaves it suspended at the same call: no divergence,
// and no wait resolved on the virtual clock (a child that "never ends" must not
// push time forward).
func TestReplayEngine_ParentKilledWhileWaitingStaysSuspended(t *testing.T) {
	a := newReplayAPI(t, map[string][]string{"hang-m": {fakellm.Hang}}, nil)
	a.defineAgent("hung", "hang-m")
	a.defineParent("wf", `const r = agent("hung", "x"); return r;`, []string{"hung"})
	a.run()
	ag := a.startInstance("wf", `null`)
	a.waitChildren(ag.ID, 1)
	eventually(t, "the child to ask the model", wait, func() bool { return len(a.llm.Requests()) == 1 })
	if err := a.eng.Kill(context.Background(), a.tenant.ID, ag.ID, true); err != nil {
		t.Fatal(err)
	}
	a.waitStatus(ag.ID, StatusKilled, wait)

	rec := a.mustReplay(replayOf("wf"), ag.ID)
	res := onlyRun(t, a.awaitReplay(rec.ID))
	if res.Replay == nil || res.Replay.Divergence != nil {
		t.Fatalf("replay = %+v (status %s: %s): identical code diverged from a killed wait", res.Replay, res.Status, res.Failure)
	}
	if res.Status != scenario.StatusWaiting {
		t.Errorf("status = %s, want waiting at the call production was killed in", res.Status)
	}
	if res.Duration.SimulatedMs > 60_000 {
		t.Errorf("the virtual clock moved %d ms", res.Duration.SimulatedMs)
	}
}

// A child an operator killed while the parent waited with all() is an ended
// child the script was told about, not one the wait never decided: the replay
// delivers it at once, as production did, and the clock stays put.
func TestReplayEngine_ChildKilledByAnOperatorIsDeliveredNotNever(t *testing.T) {
	a := newReplayAPI(t, map[string][]string{
		"ok-m": {fakellm.Script(`answer("fine")`)}, "hang-m": {fakellm.Hang},
	}, nil)
	a.defineAgent("ok", "ok-m")
	a.defineAgent("hung", "hang-m")
	a.defineParent("wf", `
try { all([() => agent("ok", "x"), () => agent("hung", "y")]); return "no error"; }
catch (e) { return "caught: " + e.message; }`, []string{"ok", "hung"})
	a.run()
	ag := a.startInstance("wf", `null`)
	cs := a.waitChildren(ag.ID, 2)
	eventually(t, "both children to ask", wait, func() bool { return len(a.llm.Requests()) == 2 })
	for _, c := range cs {
		if c.DefinitionID == "hung" {
			if err := a.eng.Kill(context.Background(), a.tenant.ID, c.ID, true); err != nil {
				t.Fatal(err)
			}
		}
	}
	a.waitStatus(ag.ID, StatusCompleted, wait)

	res := onlyRun(t, a.awaitReplay(a.mustReplay(replayOf("wf"), ag.ID).ID))
	if res.Status != scenario.StatusCompleted || res.Replay == nil || res.Replay.Divergence != nil {
		t.Fatalf("status %s replay %+v: %s", res.Status, res.Replay, res.Failure)
	}
	if res.Diff == nil || res.Diff.OutputSame == nil || !*res.Diff.OutputSame {
		t.Errorf("diff = %+v: the script was told something else than in production: %s vs %s", res.Diff, *a.agent(ag.ID).Output, res.Output)
	}
	if res.Duration.SimulatedMs > 60_000 {
		t.Errorf("the virtual clock moved %d ms", res.Duration.SimulatedMs)
	}
}

// Naming an instance twice in two spellings is refused without rewriting the
// caller's slice.
func TestResolveSourceIDs_LeavesTheCallersSliceAlone(t *testing.T) {
	in := []string{"AAAAAAAA-0000-4000-8000-000000000000"}
	if _, err := resolveSourceIDs(context.Background(), nil, "", Definition{}, in, nil, 1, false); err != nil {
		t.Fatal(err)
	}
	if in[0] != "AAAAAAAA-0000-4000-8000-000000000000" {
		t.Errorf("the caller's slice became %q", in[0])
	}
}
