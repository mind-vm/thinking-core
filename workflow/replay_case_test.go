package workflow

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/redact"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// exportCase is the file a replay of id exports for its only run.
func (a *replayAPI) exportCase(id string) string {
	a.t.Helper()
	rec := a.mustReplay(replayOf("wf"), id)
	a.awaitReplay(rec.ID)
	b, err := a.eng.ReplayCase(context.Background(), a.tenant.ID, a.actor, rec.ID, 1)
	if err != nil {
		a.t.Fatalf("ReplayCase: %v", err)
	}
	return string(b)
}

// simulateCase runs a case file through the engine's own simulation, as
// `workflow simulate` does, optionally against a draft.
func (a *replayAPI) simulateCase(file string, draft *Definition) scenario.Result {
	a.t.Helper()
	sc, err := scenario.Parse([]byte(file))
	if err != nil {
		a.t.Fatalf("the exported case does not parse: %v\n%s", err, file)
	}
	if err := sc.Validate(); err != nil {
		a.t.Fatalf("the exported case does not validate: %v\n%s", err, file)
	}
	// The server refuses a file that says it came from production (see the
	// guard test); what is tested here is the run, so the block is dropped as
	// the person who owns the file could.
	sc.Case = nil
	rec, err := a.eng.StartSimulation(context.Background(), a.tenant.ID, Actor{Admin: true}, SimulationRequest{Scenario: sc, Definition: draft})
	if err != nil {
		a.t.Fatalf("StartSimulation: %v\n%s", err, file)
	}
	var got SimulationRecord
	eventually(a.t, "the case to run", 30*time.Second, func() bool {
		var err error
		if got, err = a.eng.Simulation(context.Background(), a.tenant.ID, rec.ID); err != nil {
			a.t.Fatal(err)
		}
		return got.Status == SimDone
	})
	if got.Result == nil || len(got.Result.Runs) != 1 {
		a.t.Fatalf("no run in %+v", got)
	}
	return got.Result.Runs[0]
}

// The headline: what production did becomes a file that runs without a
// database, passes against the code that produced it, and carries nothing the
// engine owns (wf.*, sleep, ask are not answers a file can give).
func TestReplayCase_ExportedCaseRunsAndPasses(t *testing.T) {
	a := newReplayAPI(t, fullReplies, nil)
	ag := a.finishedFull()
	file := a.exportCase(ag.ID)

	for _, want := range []string{"WARNING: this file contains production data", "Math.random is not reproduced", "name: case-" + ag.ID[:8]} {
		if !strings.Contains(file, want) {
			t.Errorf("the case lacks %q:\n%s", want, file)
		}
	}
	if strings.Contains(file, "wf.") {
		t.Errorf("an engine-owned call is in the case:\n%s", file)
	}
	res := a.simulateCase(file, nil)
	if res.Status != scenario.StatusCompleted || len(res.Gaps) != 0 {
		t.Fatalf("status %s gaps %+v: %s\n%s", res.Status, res.Gaps, res.Failure, file)
	}
	if res.Expect == nil || !res.Expect.Passed || len(res.Expect.Checks) < 4 {
		t.Fatalf("expect = %+v\n%s", res.Expect, file)
	}
	for _, c := range res.Expect.Checks {
		if !c.Passed {
			t.Errorf("check %s failed: %s", c.Check, c.Detail)
		}
	}
}

// A new version that mails someone else is a regression the case catches,
// because its expectations are what production did, not what the replayed new
// code did: exporting from the replay of the draft must still expect the old
// recipient.
func TestReplayCase_ExpectsWhatProductionDidNotWhatTheNewCodeDoes(t *testing.T) {
	a := newReplayAPI(t, fullReplies, nil)
	ag := a.finishedFull()
	v2 := strings.Replace(fullWorkflow, "mailEffect({ to: input.to })", `mailEffect({ to: "b@example.com" })`, 1)
	draft := Definition{ID: "wf", Kind: KindWorkflow, Code: v2, Agents: map[string]int{"clerk": 0},
		Packs: []string{"crm.lookup", "mailEffect"}, AllowIrreversible: []string{"mailEffect"}}
	rec, err := a.eng.StartReplay(context.Background(), a.tenant.ID, a.actor, ReplayRequest{Scenario: mustScenario(t, replayOf("wf")), Definition: &draft, Instances: []string{ag.ID}})
	if err != nil {
		t.Fatal(err)
	}
	a.awaitReplay(rec.ID)
	b, err := a.eng.ReplayCase(context.Background(), a.tenant.ID, a.actor, rec.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	file := string(b)
	if !strings.Contains(file, "a@example.com") || strings.Contains(file, "b@example.com") {
		t.Fatalf("the case expects the new code's recipient:\n%s", file)
	}
	if !strings.Contains(file, "replay ran a draft") {
		t.Errorf("the header does not say the replay ran a draft:\n%s", file)
	}
	res := a.simulateCase(file, &draft)
	if res.Expect == nil || res.Expect.Passed {
		t.Fatalf("the changed recipient went unnoticed: %+v", res.Expect)
	}
	failed := ""
	for _, c := range res.Expect.Checks {
		if !c.Passed {
			failed += c.Check + " "
		}
	}
	if !strings.Contains(failed, "effect") {
		t.Errorf("failed checks = %q, want the effect", failed)
	}
}

// A Sensitive read leaves no row, so the case has no answer for it: the header
// says so, and the run has exactly that gap (fails closed) until someone
// writes the answer under functions.
func TestReplayCase_SensitiveReadIsAGapNamedInTheHeader(t *testing.T) {
	a := newReplayAPI(t, nil, nil)
	a.sim.add("vault.read", sandbox.FuncSpec{Name: "vault.read", Class: sandbox.Read, Sensitive: true,
		NoSimulation: "the vault is the world's"})
	ctx := context.Background()
	code := `const s = vault.read("key"); const c = crm.lookup("acme"); return { n: s.length, c };`
	if _, err := a.eng.PutDefinition(ctx, a.tenant.ID, Definition{ID: "wf", Kind: KindWorkflow, Code: code, Packs: []string{"vault.read", "crm.lookup"}}); err != nil {
		t.Fatal(err)
	}
	a.run()
	ag := a.startInstance("wf", `null`)
	a.waitStatus(ag.ID, StatusCompleted, wait)

	file := a.exportCase(ag.ID)
	if !strings.Contains(file, "Sensitive calls the record cannot hold: vault.read") {
		t.Fatalf("the header does not list the unrecorded call:\n%s", file)
	}
	if strings.Contains(file, "vault.read:") {
		t.Errorf("the case answers vault.read, which the record cannot hold:\n%s", file)
	}
	res := a.simulateCase(file, nil)
	if len(res.Gaps) != 1 || !strings.Contains(res.Gaps[0].Name, "vault.read") {
		t.Fatalf("gaps = %+v (status %s: %s), want exactly vault.read\n%s", res.Gaps, res.Status, res.Failure, file)
	}
}

// Whatever the redactor knows is masked in every value the file carries: the
// answers come from the raw record, so this is the one place a secret in a
// recorded result could leak into a repository.
func TestReplayCase_MasksSecretsInRecordedResults(t *testing.T) {
	const secret = "s3cr3t-token-xyz"
	a := newReplayAPI(t, nil, func(o *Options) { o.Redactor = redact.New([]string{secret}, []string{"[MASKED]"}) })
	a.sim.add("crm.secret", sandbox.FuncSpec{Name: "crm.secret", Class: sandbox.Read, NoSimulation: "the CRM's own",
		Handler: func(sandbox.Call) (any, error) { return map[string]any{"id": "7", "token": secret}, nil }})
	ctx := context.Background()
	if _, err := a.eng.PutDefinition(ctx, a.tenant.ID, Definition{ID: "wf", Kind: KindWorkflow, Packs: []string{"crm.secret"},
		Code: `const c = crm.secret(); return { id: c.id, t: c.token };`}); err != nil {
		t.Fatal(err)
	}
	a.run()
	ag := a.startInstance("wf", `{"note":"`+secret+`"}`)
	a.waitStatus(ag.ID, StatusCompleted, wait)
	// The engine redacts what it stores, so a secret it does not know yet (one
	// added to the redactor after the instance ran) is written back raw: the
	// export must mask it with the redactor it has now.
	if _, err := a.pool.Exec(ctx, `UPDATE pack_calls SET result = $2::json WHERE session_id = $1 AND name = 'crm.secret'`,
		ag.ID, `{"id":"7","token":"`+secret+`"}`); err != nil {
		t.Fatal(err)
	}

	file := a.exportCase(ag.ID)
	if strings.Contains(file, secret) {
		t.Fatalf("a secret reached the case file:\n%s", file)
	}
	if !strings.Contains(file, "[MASKED]") {
		t.Errorf("no mask in the case file; the value was dropped, not masked:\n%s", file)
	}
}

// Only a principal who may read the replay may export it, in the engine as at
// the route; a run that does not exist is not found.
func TestReplayCase_AccessAndBounds(t *testing.T) {
	a := newReplayAPI(t, fullReplies, nil)
	ag := a.finishedFull()
	rec := a.mustReplay(replayOf("wf"), ag.ID)
	a.awaitReplay(rec.ID)
	ctx := context.Background()
	for _, actor := range []Actor{{Name: "sim", Roles: []string{"simulator"}}, {Name: "nobody"}} {
		if _, err := a.eng.ReplayCase(ctx, a.tenant.ID, actor, rec.ID, 1); !errors.Is(err, ErrForbidden) {
			t.Errorf("ReplayCase as %s: %v, want ErrForbidden", actor.Name, err)
		}
	}
	for _, run := range []int{0, 2, -1} {
		if _, err := a.eng.ReplayCase(ctx, a.tenant.ID, a.actor, rec.ID, run); !errors.Is(err, ErrNotFound) {
			t.Errorf("run %d: %v, want ErrNotFound", run, err)
		}
	}
	if _, err := a.eng.ReplayCase(ctx, a.tenant.ID, a.actor, "00000000-0000-0000-0000-000000000000", 1); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown replay: %v, want ErrNotFound", err)
	}
	if _, err := a.eng.ReplayCase(ctx, "00000000-0000-0000-0000-000000000000", a.actor, rec.ID, 1); !errors.Is(err, ErrNotFound) {
		t.Errorf("other tenant: %v, want ErrNotFound", err)
	}
}
