package workflow

import (
	"context"
	"testing"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/agentlooptest"
)

// The overlay is a StepStore like any other, and the loop that runs on it
// must not be able to tell it from Postgres: the same contract holds it.
func TestOverlayStepStore_Contract(t *testing.T) {
	agentlooptest.StepStoreContract(t, agentlooptest.StepStoreHarness{
		NewStore: func() agentloop.StepStore { return newOverlayStepStore() },
	})
}

// What the overlay adds to the contract: the steps it was seeded with keep
// their Seqs (a suspended script is named by its step's Seq, and the call
// cache is keyed by it), and what it appends comes after all of them.
func TestOverlayStepStore_KeepsSeqsAndAppendsAfterThem(t *testing.T) {
	ctx := context.Background()
	s := newOverlayStepStore()
	s.seed("s", []agentloop.RunStep{
		{SessionID: "s", Seq: 41, StepType: "user", Content: "u", ToolArgs: []byte(`{}`)},
		{SessionID: "s", Seq: 57, StepType: "execute_js", Content: "c", ToolArgs: []byte(`{}`)},
	})
	got, err := s.LastN(ctx, "s", 10)
	if err != nil || len(got) != 2 || got[0].Seq != 41 || got[1].Seq != 57 {
		t.Fatalf("seeded rows = %+v, %v", got, err)
	}
	seq, err := s.Append(ctx, agentloop.RunStep{SessionID: "s", StepType: "suspend", ToolArgs: []byte(`{}`)})
	if err != nil || seq != 58 {
		t.Fatalf("Append = %d, %v, want 58", seq, err)
	}
	// Nothing the overlay holds reaches the rows it was seeded from.
	rows := []agentloop.RunStep{{SessionID: "s", Seq: 1, StepType: "user", Content: "orig", ToolArgs: []byte(`{}`)}}
	s2 := newOverlayStepStore()
	s2.seed("s", rows)
	rows[0].Content = "changed"
	got, _ = s2.LastN(ctx, "s", 1)
	if got[0].Content != "orig" {
		t.Errorf("the overlay aliases its seed: %q", got[0].Content)
	}
}
