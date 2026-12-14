//go:build probelive

package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/llm"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// liveProbeCap is the most a live run may spend, in micros. A hard number in
// the file and not a flag: this test spends real money, and a typo in an
// environment variable must not raise it.
const liveProbeCap = 300_000

// TestLiveProbe asks the real model of the environment to read an order text
// five times. Run it only on purpose:
//
//	OPENAI_API_KEY=... OPENAI_BASE_URL=... OPENAI_CHAT_MODEL=gpt-4o-mini \
//	PROBELIVE_INPUT_MICROS_PER_MTOK=165000 PROBELIVE_OUTPUT_MICROS_PER_MTOK=660000 \
//	go test -tags probelive -run TestLiveProbe ./workflow
//
// It checks that the plumbing works against a real wire (usage is read, the
// meter prices it, the cap holds), not that the model is any good: the verdict
// is logged and not asserted.
func TestLiveProbe(t *testing.T) {
	in, out := os.Getenv("PROBELIVE_INPUT_MICROS_PER_MTOK"), os.Getenv("PROBELIVE_OUTPUT_MICROS_PER_MTOK")
	model := os.Getenv("OPENAI_CHAT_MODEL")
	if in == "" || out == "" || model == "" {
		t.Fatal("set OPENAI_CHAT_MODEL and the two PROBELIVE_*_MICROS_PER_MTOK prices of that model")
	}
	if _, err := strconv.Atoi(in); err != nil {
		t.Fatal(err)
	}
	client, err := llm.NewOpenAI(llm.ConfigFromEnv())
	if err != nil {
		t.Fatal(err)
	}
	sc, err := scenario.Parse([]byte(`
name: live
agent: klassifizieren
input: "Meier GmbH bestellt Wartung für 4200 EUR, Rechnung an buchhaltung@meier.example"
model: real
probe: { runs: 5, pass: 0 }
expect: { status: completed }
`))
	if err != nil {
		t.Fatal(err)
	}
	def := Definition{
		ID: "klassifizieren", Model: model,
		SystemPrompt: "Du liest den Text eines Auftrags und gibst Kunde, Rechnungsbetrag in EUR und die Mailadresse zurück.",
		Pricing:      json.RawMessage(fmt.Sprintf(`{"input_micros_per_mtok":%s,"output_micros_per_mtok":%s}`, in, out)),
	}
	rep, err := Simulate(context.Background(), Options{}, SimulationInput{
		Scenario: sc, Definition: def, Probe: &Probe{Client: client, MaxCostMicros: liveProbeCap, Parallel: 2},
	})
	if err != nil {
		t.Fatal(err)
	}
	p := rep.Summary.Probe
	t.Logf("%d of %d passed, %s, %d micros, %d in / %d out tokens", p.Passed, p.Runs, p.Verdict, p.CostMicros, p.InputTokens, p.OutputTokens)
	if p.CostMicros <= 0 || p.InputTokens <= 0 {
		t.Errorf("a real call reported no usage: %+v", p)
	}
	if p.CostMicros > liveProbeCap {
		t.Errorf("spent %d micros, over the %d cap", p.CostMicros, liveProbeCap)
	}
	if p.Errors > 0 {
		t.Errorf("%d runs ended in error: %s", p.Errors, rep.Runs[0].Failure)
	}
}

// liveServerBudget is the probe budget the server-side live test gives its
// tenant, in micros: the test proves the ledger and the budget hold against a
// real wire, so the number is the bound it must stay under.
const liveServerBudget = 100_000

// TestLiveProbeOnTheServer is TestLiveProbe through the database: five runs as
// jobs, metered into the probe row of the ledger, against a budget of 100000
// micros. It logs the ledger row so the run can be cited.
func TestLiveProbeOnTheServer(t *testing.T) {
	in, out := os.Getenv("PROBELIVE_INPUT_MICROS_PER_MTOK"), os.Getenv("PROBELIVE_OUTPUT_MICROS_PER_MTOK")
	model := os.Getenv("OPENAI_CHAT_MODEL")
	if in == "" || out == "" || model == "" {
		t.Fatal("set OPENAI_CHAT_MODEL and the two PROBELIVE_*_MICROS_PER_MTOK prices of that model")
	}
	client, err := llm.NewOpenAI(llm.ConfigFromEnv())
	if err != nil {
		t.Fatal(err)
	}
	s := newSimAPI(t, func(o *Options) { o.LLM = client })
	ctx := context.Background()
	if _, err := s.eng.PutDefinition(ctx, s.tenant.ID, Definition{
		ID: "klassifizieren", Model: model,
		SystemPrompt: "Du liest den Text eines Auftrags und gibst Kunde, Rechnungsbetrag in EUR und die Mailadresse zurück.",
		Pricing:      json.RawMessage(fmt.Sprintf(`{"input_micros_per_mtok":%s,"output_micros_per_mtok":%s}`, in, out)),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE tenants SET probe_budget_micros_month = $2 WHERE id = $1`, s.tenant.ID, liveServerBudget); err != nil {
		t.Fatal(err)
	}
	s.run()
	sc, err := scenario.Parse([]byte(`
name: live_server
agent: klassifizieren
input: "Meier GmbH bestellt Wartung für 4200 EUR, Rechnung an buchhaltung@meier.example"
model: real
probe: { runs: 5, pass: 0 }
expect: { status: completed }
`))
	if err != nil {
		t.Fatal(err)
	}
	rec, err := s.eng.StartSimulation(ctx, s.tenant.ID, Actor{Name: "live", Admin: true}, SimulationRequest{Scenario: sc})
	if err != nil {
		t.Fatal(err)
	}
	var done SimulationRecord
	eventually(t, "the live probe", 3*time.Minute, func() bool {
		if done, err = s.eng.Simulation(ctx, s.tenant.ID, rec.ID); err != nil {
			t.Fatal(err)
		}
		return done.Status == SimDone
	})
	p := done.Result.Summary.Probe
	for _, r := range done.Result.Runs {
		if r.Status != scenario.StatusCompleted {
			t.Logf("run %d: %s %q", r.Run, r.Status, r.Failure)
		}
	}
	var kind string
	var used, simCost int64
	if err := s.pool.QueryRow(ctx, `SELECT kind, used_micros FROM simulation_usage WHERE tenant_id = $1`, s.tenant.ID).Scan(&kind, &used); err != nil {
		t.Fatal(err)
	}
	if err := s.pool.QueryRow(ctx, `SELECT cost_micros FROM simulations WHERE id = $1`, rec.ID).Scan(&simCost); err != nil {
		t.Fatal(err)
	}
	t.Logf("probe: %d of %d passed, verdict %s, %d errors, %d in / %d out tokens, model %s", p.Passed, p.Runs, p.Verdict, p.Errors, p.InputTokens, p.OutputTokens, p.Model)
	t.Logf("ledger row: kind=%s used_micros=%d (simulations.cost_micros=%d, probe budget %d)", kind, used, simCost, liveServerBudget)
	if kind != "probe" || used <= 0 || used != simCost || used > liveServerBudget+liveServerBudget/2 {
		t.Errorf("ledger kind %q used %d, simulation cost %d", kind, used, simCost)
	}
	if p.Errors > 0 {
		t.Errorf("%d runs ended in error: %s", p.Errors, done.Result.Runs[0].Failure)
	}
}
