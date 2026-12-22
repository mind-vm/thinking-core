package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/codeit/config"
)

// The point of Prompt is that it is the prompt. Compare it with what a run
// really sends, on both channels.
func TestPromptIsWhatIsSent(t *testing.T) {
	for _, channel := range []string{"text", "tool"} {
		r := newRig(t, ModeAsk, true, `answer("x")`)
		r.SetModel(config.Resolved{ID: "m", Client: r.model, Model: config.Model{Channel: channel}})
		got, err := r.Prompt(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(r.model.reqs) != 0 {
			t.Fatal("looking at the prompt called the model")
		}
		r.say(t, "go")
		req := r.model.reqs[0]
		if !strings.HasPrefix(got, req.Messages[0].Content+"\n") {
			t.Errorf("%s: the prompt shown is not the one sent", channel)
		}
		if tool := strings.Contains(got, "## Tool: javascript"); tool != (channel == "tool") {
			t.Errorf("%s: tool shown: %v", channel, tool)
		}
		if n := len(req.Messages); n != 2 {
			t.Errorf("%s: %d messages, looking left something in the session", channel, n)
		}
	}
}

func TestReviewGivesTheModelTheWholePrompt(t *testing.T) {
	r := newRig(t, ModeAsk, true, "TEXT findings")
	got, used, err := r.ReviewPrompt(context.Background(), r.Model())
	if err != nil || got != "findings" || used.Calls != 1 {
		t.Fatalf("%q, %+v, %v", got, used, err)
	}
	p, _ := r.Prompt(context.Background())
	if sent := r.model.reqs[0].Messages[0].Content; !strings.HasSuffix(sent, p) || !strings.Contains(sent, "JavaScript developer") {
		t.Error("the reviewer did not get the prompt")
	}
}
