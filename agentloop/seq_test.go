package agentloop_test

import (
	"context"
	"testing"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/llm"
)

// RunResult.Steps is documented as the steps this Run persisted. It used
// to start counting at the size of the history window the Run had just
// read, so a session's second run reported its predecessor's steps as
// its own.
func TestRun_StepsCountsOnlyThisRun(t *testing.T) {
	sessions := newMemorySessions()
	sessions.put("s1", agentloop.Session{ID: "s1"})
	steps := newMemorySteps()
	seedHistory(t, steps, "s1") // four steps from an earlier run

	loop := agentloop.New(agentloop.Config{
		LLM: newFakeLLM("fake",
			llm.CompletionResponse{Content: "DONE\nsecond answer", Model: "m"},
		),
		Sessions:       sessions,
		Steps:          steps,
		SandboxBuilder: emptyBuilder{},
	})
	res, err := loop.Run(context.Background(), agentloop.RunRequest{SessionID: "s1", Message: "again"})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	// user + response
	if res.Steps != 2 {
		t.Errorf("RunResult.Steps = %d, want 2: the four seeded steps belong to an earlier run", res.Steps)
	}
}

// The loop leaves Seq to the store. A step it writes must arrive with
// Seq unset, whatever a capability or an earlier step left behind, so a
// store that trusted a preset Seq still could not be handed a stale one.
func TestRun_LeavesSeqToTheStore(t *testing.T) {
	sessions := newMemorySessions()
	sessions.put("s1", agentloop.Session{ID: "s1"})
	steps := &seqRecordingSteps{memorySteps: newMemorySteps()}

	loop := agentloop.New(agentloop.Config{
		LLM: newFakeLLM("fake",
			llm.CompletionResponse{Content: "```javascript\nstate.n = 1;\nlog('x')\n```", Model: "m"},
			llm.CompletionResponse{Content: "DONE\nok", Model: "m"},
		),
		Sessions:       sessions,
		Steps:          steps,
		SandboxBuilder: emptyBuilder{},
	})
	if _, err := loop.Run(context.Background(), agentloop.RunRequest{SessionID: "s1", Message: "go"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(steps.presets) == 0 {
		t.Fatal("no steps were appended")
	}
	for i, seq := range steps.presets {
		if seq != 0 {
			t.Errorf("append #%d arrived with Seq %d, want 0", i, seq)
		}
	}
	got, _ := steps.LastN(context.Background(), "s1", 0)
	for i := 1; i < len(got); i++ {
		if got[i].Seq <= got[i-1].Seq {
			t.Errorf("stored Seqs not increasing: %d then %d", got[i-1].Seq, got[i].Seq)
		}
	}
}

type seqRecordingSteps struct {
	*memorySteps
	presets []int64
}

func (s *seqRecordingSteps) Append(ctx context.Context, step agentloop.RunStep) (int64, error) {
	s.presets = append(s.presets, step.Seq)
	return s.memorySteps.Append(ctx, step)
}
