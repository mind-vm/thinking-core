//go:build probelive

package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"testing"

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
