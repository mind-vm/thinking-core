package agentloop_test

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
)

const clockAndDice = "log(JSON.stringify([Date.now(), Math.random(), Math.random()]))"

// Acting the same stored script in two independent logs must read the same
// clock and dice: that is what makes a lost result safe to re-run.
func TestStep_RerunOfStoredScriptSeesSameClockAndRandom(t *testing.T) {
	a := newStepRig(jsReply(clockAndDice))
	if _, err := a.step(t, agentloop.StepRequest{Message: "go"}); err != nil {
		t.Fatal(err)
	}
	stored := a.steps.All("s1")

	// A second log holding the same steps but no result: as if the result
	// write had been lost and another worker picked the run up.
	var results []string
	for i := 0; i < 2; i++ {
		b := newStepRig()
		for _, st := range stored {
			if _, err := b.steps.Append(context.Background(), st); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := b.step(t, agentloop.StepRequest{}); err != nil {
			t.Fatal(err)
		}
		all := b.steps.All("s1")
		last := all[len(all)-1]
		if last.StepType != "execute_js_result" {
			t.Fatalf("last step %q, want execute_js_result", last.StepType)
		}
		results = append(results, last.Content)
	}
	if results[0] != results[1] || !strings.Contains(results[0], "[") {
		t.Fatalf("re-runs differ: %q vs %q", results[0], results[1])
	}
}

func TestStep_ScriptStepRecordsClockAndSeed(t *testing.T) {
	r := newStepRig(jsReply("log(1)"))
	if _, err := r.step(t, agentloop.StepRequest{Message: "go"}); err != nil {
		t.Fatal(err)
	}
	s := string(r.steps.All("s1")[1].ToolArgs)
	if !strings.Contains(s, `"clock_ms"`) || !strings.Contains(s, `"seed"`) {
		t.Errorf("execute_js tool_args %s lack clock_ms/seed", s)
	}
}

// A step stored before clock_ms and seed existed still replays the same way
// twice.
func TestStep_LegacyScriptStepReplaysDeterministically(t *testing.T) {
	var results []string
	for i := 0; i < 2; i++ {
		r := newStepRig()
		ctx := context.Background()
		r.steps.Append(ctx, agentloop.RunStep{SessionID: "s1", RunID: "r", StepType: "user", Content: "go"})
		r.steps.Append(ctx, agentloop.RunStep{SessionID: "s1", RunID: "r", StepType: "execute_js", Content: clockAndDice})
		if _, err := r.step(t, agentloop.StepRequest{}); err != nil {
			t.Fatal(err)
		}
		all := r.steps.All("s1")
		results = append(results, all[len(all)-1].Content)
	}
	if results[0] != results[1] {
		t.Fatalf("legacy replay differs: %q vs %q", results[0], results[1])
	}
}

type seqSpyBuilder struct {
	mu   sync.Mutex
	seqs []int64
}

func (b *seqSpyBuilder) Build(_ context.Context, _ agentloop.Session, _ agentloop.Scope, onEvent sandbox.OnEvent) (*sandbox.Sandbox, func(), error) {
	sb := sandbox.New()
	sb.Func(sandbox.FuncSpec{Name: "probe", Class: sandbox.Compute, Handler: func(sandbox.Call) (any, error) { return 1, nil }})
	return sb, func() {}, nil
}

// policy is installed through Config.Policy: the loop owns the sandbox's
// policy, so one set inside the builder would be replaced.
func (b *seqSpyBuilder) policy() sandbox.Policy {
	return sandbox.PolicyFunc(func(_ context.Context, c sandbox.Call) sandbox.Decision {
		b.mu.Lock()
		b.seqs = append(b.seqs, c.Session.Seq)
		b.mu.Unlock()
		return sandbox.Allow()
	})
}

func TestStep_GateCallCarriesTheScriptStepSeq(t *testing.T) {
	spy := &seqSpyBuilder{}
	r := newStepRig(jsReply("probe()"))
	r.cfg.SandboxBuilder = spy
	r.cfg.Policy = spy.policy()
	if _, err := r.step(t, agentloop.StepRequest{Message: "go"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.step(t, agentloop.StepRequest{}); err != nil {
		t.Fatal(err)
	}
	want := r.steps.All("s1")[1].Seq
	if want == 0 || len(spy.seqs) != 1 || spy.seqs[0] != want {
		t.Fatalf("policy saw seqs %v, want [%d]", spy.seqs, want)
	}
}
