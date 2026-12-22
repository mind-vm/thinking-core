package cli

import (
	"context"
	"testing"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/agentloopmem"
	"github.com/mind-vm/thinking-core/llm"
)

func TestChannelToolRunsANativeCall(t *testing.T) {
	fake := &fakeLLM{resp: []llm.CompletionResponse{{ToolCalls: []llm.ToolCall{{ID: "x", Name: "javascript", Arguments: `{"code":"answer('native')"}`}}}}}
	loop := agentloop.New((&options{channel: "tool"}).loopConfig(fake, nil, agentloopmem.NewSessionStore(nil), agentloopmem.NewStepStore(), nil))
	res, err := loop.Run(context.Background(), agentloop.RunRequest{SessionID: "s1", Message: "go"})
	if err != nil || res.FinalText != "native" {
		t.Errorf("FinalText = %q, %v", res.FinalText, err)
	}
}

func TestChannelRefusesAnUnknownName(t *testing.T) {
	if _, err := channelFor("tools"); err == nil || err.Error() != `--channel "tools": want text or tool` {
		t.Errorf("error = %v", err)
	}
}
