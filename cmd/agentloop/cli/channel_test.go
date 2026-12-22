package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/agentloopmem"
	"github.com/mind-vm/thinking-core/llm"
	"github.com/mind-vm/thinking-core/llm/tape"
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

func TestChannelDefaultPerModel(t *testing.T) {
	t.Setenv("OPENAI_CHAT_MODEL", "glm-5.3-flash")
	for model, want := range map[string]string{
		"":                             "tool", // from the environment
		"glm-5.3-flash":                "tool",
		"z-ai/GLM-5.3-Flash:nitro":     "tool",
		"deepseek/deepseek-v4.1-flash": "tool",
		"deepseek-v4.1-flash-1214":     "text",
		"glm-5.3":                      "text",
		"openai/gpt-4o":                "text",
	} {
		if got := (&options{model: model}).defaultChannel(nil); got != want {
			t.Errorf("model %q: channel %q, want %q", model, got, want)
		}
	}
	if got := (&options{jsonStream: true}).defaultChannel(nil); got != "text" {
		t.Errorf("--json-stream: channel %q, want text: the tool channel streams nothing", got)
	}
}

// A recording must stay playable when its model's default changes.
func TestChannelDefaultFollowsTheTape(t *testing.T) {
	for want, line := range map[string]string{
		"text": `{"request":{"messages":[]}}`,
		"tool": `{"request":{"messages":[]}}` + "\n" + `{"request":{"messages":[],"tools":[{"name":"javascript"}]}}`,
	} {
		p, err := tape.Load(strings.NewReader(line))
		if err != nil {
			t.Fatal(err)
		}
		for _, model := range []string{"glm-5.3-flash", "gpt-4o"} {
			if got := (&options{model: model}).defaultChannel(p); got != want {
				t.Errorf("%s on a %s tape: channel %q", model, want, got)
			}
		}
	}
}
