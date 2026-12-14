package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mind-vm/thinking-core/llm"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// hostAI is a function named ai that is not the engine's: a backend nobody
// meters. A shadow run must never free it just because of its name.
func hostAI(r *simRig, name string) {
	r.caps.add(name, sandbox.FuncSpec{Name: "ai", Class: sandbox.Compute, NoSimulation: "host backend, unmetered",
		Handler: func(sandbox.Call) (any, error) { return "from-host-backend", nil }})
}

// modelServer answers the loop's streamed turn with the script and ai()'s
// plain completion with a fixed text: fakellm only streams.
func modelServer(t *testing.T, script string) (llm.Client, *atomic.Int64) {
	t.Helper()
	var n atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		n.Add(1)
		if bytes.Contains(body, []byte(`"stream":true`)) {
			w.Header().Set("Content-Type", "text/event-stream")
			chunk, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": script}}}})
			fmt.Fprintf(w, "data: %s\n\ndata: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", chunk)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "from-the-model"}, "finish_reason": "stop"}}})
	}))
	t.Cleanup(srv.Close)
	c, err := llm.NewOpenAI(llm.Config{APIKey: "k", BaseURL: srv.URL, MaxRetries: -1})
	if err != nil {
		t.Fatal(err)
	}
	return c, &n
}

const aiScript = `let s; try { s = ai("q") } catch (e) { s = "refused:" + e } answer(String(s))`

// (a) The engine's own ai() runs on the metered client of a shadow run.
func TestShadow_OwnAIRunsOnTheMeteredClient(t *testing.T) {
	r := newSimRig(t)
	client, reqs := modelServer(t, fakellm.Script(aiScript))
	sc := shadowScenario(t, "name: s\nagent: sh\ninput: go\nshadow: {}\n")
	res := r.shadow(sc, shadowDef("ai"), "", &shadowRun{Client: client})
	if res.Status != scenario.StatusCompleted || !strings.Contains(res.Answer, "from-the-model") {
		t.Fatalf("status %s answer %q (%s) gaps %+v", res.Status, res.Answer, res.Failure, res.Gaps)
	}
	if n := int(reqs.Load()); n != 2 || res.Model.Calls != 2 {
		t.Errorf("requests %d, metered calls %d: want the loop's turn and ai() both on the metered client", n, res.Model.Calls)
	}
}

// (b) A host capability under "ai" replaces the engine's: its call is a gap
// and its backend is never reached.
func TestShadow_HostAICapabilityIsNotFreed(t *testing.T) {
	r := newSimRig(t)
	hostAI(r, "ai")
	client, reqs := modelServer(t, fakellm.Script(aiScript))
	sc := shadowScenario(t, "name: s\nagent: sh\ninput: go\nshadow: {}\n")
	res := r.shadow(sc, shadowDef("ai"), "", &shadowRun{Client: client})
	if res.Status != scenario.StatusCompleted || !strings.HasPrefix(res.Answer, "refused") {
		t.Fatalf("status %s answer %q (%s)", res.Status, res.Answer, res.Failure)
	}
	if n := r.caps.real["ai"].Load(); n != 0 {
		t.Errorf("host ai backend called %d times", n)
	}
	if n := int(reqs.Load()); n != 1 || gapFor(res, "ai") == nil {
		t.Errorf("requests %d gaps %+v: want one turn and an ai gap", n, res.Gaps)
	}
}

// (c) A function named ai from another capability, the definition not
// enabling the engine's ai pack: the name alone frees nothing.
func TestShadow_AIFunctionOfAnotherCapabilityIsNotFreed(t *testing.T) {
	r := newSimRig(t)
	hostAI(r, "mytools")
	client, reqs := modelServer(t, fakellm.Script(aiScript))
	sc := shadowScenario(t, "name: s\nagent: sh\ninput: go\nshadow: {}\n")
	res := r.shadow(sc, shadowDef("mytools"), "", &shadowRun{Client: client})
	if res.Status != scenario.StatusCompleted || !strings.HasPrefix(res.Answer, "refused") {
		t.Fatalf("status %s answer %q (%s)", res.Status, res.Answer, res.Failure)
	}
	if n := r.caps.real["mytools"].Load(); n != 0 {
		t.Errorf("host backend called %d times", n)
	}
	if n := int(reqs.Load()); n != 1 || gapFor(res, "ai") == nil {
		t.Errorf("requests %d gaps %+v", n, res.Gaps)
	}
}

// (e) The case the flag's argument rests on: the engine's ai pack and a host
// capability exposing ai (or aiJSON) enabled together are two bindings of one
// name. The sandbox refuses to build, so no run gets a name that is both the
// engine's and a host's, and nothing reaches either backend.
func TestShadow_EngineAIAndAHostAINamedTheSameFailTheBuild(t *testing.T) {
	for _, name := range []string{"ai", "aiJSON"} {
		t.Run(name, func(t *testing.T) {
			r := newSimRig(t)
			r.caps.add("mytools", sandbox.FuncSpec{Name: name, Class: sandbox.Compute, NoSimulation: "host backend, unmetered",
				Handler: func(sandbox.Call) (any, error) { return "from-host-backend", nil }})
			client, reqs := modelServer(t, fakellm.Script(aiScript))
			sc := shadowScenario(t, "name: s\nagent: sh\ninput: go\nshadow: {}\n")
			res := r.shadow(sc, shadowDef("ai", "mytools"), "", &shadowRun{Client: client})
			if res.Status == scenario.StatusCompleted || !strings.Contains(res.Failure, errBoundTwice.Error()) {
				t.Fatalf("status %s failure %q: want the build to fail with %q", res.Status, res.Failure, errBoundTwice)
			}
			if n := r.caps.real["mytools"].Load(); n != 0 {
				t.Errorf("host backend called %d times", n)
			}
			if n := int(reqs.Load()); n != 0 {
				t.Errorf("the real client saw %d requests from a run that could not be built", n)
			}
		})
	}
}

// (d) The ordering pin: Simulation.Real is consulted while the sandbox binds
// a pack's functions, after the capability's Build set the flag, and every
// sandbox has its own flag. A child agent of a workflow gets its own sandbox,
// so its ai() is freed by its own flag and not by the parent's.
func TestShadow_OwnAIFlagHoldsForAChildSandbox(t *testing.T) {
	r := newSimRig(t)
	client, reqs := modelServer(t, fakellm.Script(aiScript))
	sc := shadowScenario(t, `
name: s
definition:
  id: flow
  kind: workflow
  agents: [thinker]
  code: |
    return { a: agent("thinker", "think") };
input: {}
shadow: {}
`)
	defs := map[string]Definition{"thinker": simDef("thinker")}
	res := simulateRunWith(context.Background(), withSimDefaults(r.opts),
		SimulationInput{Scenario: sc, Definition: draftOf(t, sc), Agents: defs, shadowRun: &shadowRun{TenantID: shadowTenant, Client: client}}, 1, simHooks{})
	a := agentNamed(res, "thinker")
	if res.Status != scenario.StatusCompleted || a == nil || !strings.Contains(a.Answer, "from-the-model") {
		t.Fatalf("status %s (%s) agents %+v gaps %+v", res.Status, res.Failure, res.Agents, res.Gaps)
	}
	if n := int(reqs.Load()); n != 2 {
		t.Errorf("real client saw %d requests, want the child's turn and its ai()", n)
	}
}
