package workflow

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"testing"

	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
)

var updateEngineGolden = flag.Bool("update-engine-golden", false, "rewrite testdata/engine_prompts.golden.json from the current engine")

const engineGoldenPath = "testdata/engine_prompts.golden.json"

// What the model is shown is the one interface an agent has, and the engine
// assembles it from a definition, its packs and the stored session. Workflow
// definitions change buildLoop and the definition loader; this pins that a
// plain agent's requests did not move by a byte while they did.
func TestEnginePromptsAreGolden(t *testing.T) {
	r := newRig(t, nil,
		fakellm.Script(`log("looking"); state.n = 2;`),
		fakellm.Script(`answer("done " + state.n)`))
	d, err := r.eng.PutDefinition(t.Context(), r.tenant.ID, Definition{
		ID: "plain", Model: "m", SystemPrompt: "You are a careful clerk.", Packs: []string{"markdown"},
	})
	if err != nil {
		t.Fatal(err)
	}
	r.run()
	ag := r.start(d.ID, "hello")
	r.waitStatus(ag.ID, StatusCompleted, wait)

	var bodies []json.RawMessage
	for _, b := range r.llm.Requests() {
		bodies = append(bodies, json.RawMessage(b))
	}
	got, err := json.MarshalIndent(bodies, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	if *updateEngineGolden {
		if err := os.WriteFile(engineGoldenPath, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(engineGoldenPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("the requests an agent's model sees changed; if on purpose, rerun with -update-engine-golden and review the diff\n got: %s\nwant: %s", got, want)
	}
}
