package cli

import (
	"context"
	"testing"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/agentloopmem"
	"github.com/mind-vm/thinking-core/llm"
)

// A CLI run works in a workspace, so a reply that only describes the fix
// must not end the run as if it were the answer: before RequireScript was
// on, glm-5.3-flash "solved" 8 of 9 coding tasks this way without touching
// a file. The model is asked again and the script it then writes decides.
func TestCLICorrectsAReplyWithNoScript(t *testing.T) {
	fake := &fakeLLM{resp: []llm.CompletionResponse{
		{Content: "I would open add.go and change the minus to a plus."},
		script(`answer("fixed")`),
	}}
	loop := agentloop.New(new(options).loopConfig(fake, nil, agentloopmem.NewSessionStore(nil), agentloopmem.NewStepStore(), nil))

	res, err := loop.Run(context.Background(), agentloop.RunRequest{SessionID: "s1", Message: "make the tests pass"})
	if err != nil {
		t.Fatal(err)
	}
	if res.FinalText != "fixed" {
		t.Errorf("FinalText = %q, want %q: the prose reply was taken as the answer", res.FinalText, "fixed")
	}
	if len(fake.resp) != 0 {
		t.Errorf("%d scripted replies left unread: the model was not asked again", len(fake.resp))
	}
}
