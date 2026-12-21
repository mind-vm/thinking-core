package agentloop_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/llm"
	"github.com/mind-vm/thinking-core/sandbox"
)

// readFileBuilder builds a sandbox declaring readFile(path, opts) and
// recording every path it was called with.
type readFileBuilder struct {
	mu    sync.Mutex
	paths []string
}

func (b *readFileBuilder) Build(_ context.Context, _ agentloop.Session, _ agentloop.Scope, onEvent sandbox.OnEvent) (*sandbox.Sandbox, func(), error) {
	sb := sandbox.New(sandbox.Pack{
		Name:   "files",
		Prompt: `declare function readFile(path: string, opts?: { limit?: number }): string;`,
		Funcs: []sandbox.FuncSpec{{
			Name: "readFile", Class: sandbox.Read,
			Handler: func(c sandbox.Call) (any, error) {
				b.mu.Lock()
				b.paths = append(b.paths, c.String(0))
				b.mu.Unlock()
				return "contents of " + c.String(0), nil
			},
		}},
	})
	if onEvent != nil {
		sb.SetOnEvent(onEvent)
	}
	return sb, func() {}, nil
}

const dsmlReadFile = "<｜DSML｜ calls>\n<｜DSML｜ invoke name=\"readFile\">\n<｜DSML｜ parameter name=\"path\" string=\"true\">a.go</｜DSML｜ parameter>\n</｜DSML｜ invoke>\n</｜DSML｜ calls>"

// A DSML reply runs as the call it names, through the gate; the next prompt
// replays the rewritten turn, not the markup; the markup is kept on the step.
func TestRun_ReplyAdapterRunsANativeToolCall(t *testing.T) {
	fake := newFakeLLM("fake",
		llm.CompletionResponse{Content: dsmlReadFile},
		llm.CompletionResponse{Content: "DONE\nok"},
	)
	sessions := newMemorySessions()
	sessions.put("s1", agentloop.Session{ID: "s1"})
	steps := newMemorySteps()
	b := &readFileBuilder{}
	loop := agentloop.New(agentloop.Config{
		LLM: fake, Sessions: sessions, Steps: steps, SandboxBuilder: b,
		RequireScript: true, ReplyAdapter: agentloop.NativeToolCalls,
	})
	var adapted []agentloop.RunEvent
	if _, err := loop.Run(context.Background(), agentloop.RunRequest{
		SessionID: "s1", Message: "read a.go",
		OnEvent: func(e agentloop.RunEvent) {
			if e.Type == "reply_adapted" {
				adapted = append(adapted, e)
			}
		},
	}); err != nil {
		t.Fatalf("run: %v", err)
	}

	if len(b.paths) != 1 || b.paths[0] != "a.go" {
		t.Fatalf("readFile called with %q, want exactly [a.go]", b.paths)
	}
	const script = `log(readFile("a.go"));`
	if len(adapted) != 1 || adapted[0].Content != script || adapted[0].Args["reply"] != dsmlReadFile {
		t.Fatalf("reply_adapted events = %+v, want one carrying the script and the original", adapted)
	}

	second := fake.Calls()[1].Messages
	var replayed string
	for _, m := range second {
		if m.Role == "assistant" {
			replayed = m.Content
		}
	}
	if !strings.Contains(replayed, "```javascript\n"+script+"\n```") || strings.Contains(replayed, "DSML") {
		t.Errorf("replayed assistant turn = %q, want the rewritten script and no markup", replayed)
	}
	for _, m := range second {
		if strings.Contains(m.Content, "DSML") {
			t.Errorf("a %s message still carries the markup: %q", m.Role, m.Content)
		}
	}

	rows, _ := steps.LastN(context.Background(), "s1", 100)
	var found bool
	for _, r := range rows {
		if r.StepType != "execute_js" {
			continue
		}
		found = true
		var a struct {
			Reply       string `json:"reply"`
			AdaptedFrom string `json:"adapted_from"`
		}
		if err := json.Unmarshal(r.ToolArgs, &a); err != nil {
			t.Fatalf("ToolArgs: %v", err)
		}
		if r.Content != script || a.AdaptedFrom != dsmlReadFile || strings.Contains(a.Reply, "DSML") {
			t.Errorf("execute_js step: content %q, reply %q, adapted_from %q", r.Content, a.Reply, a.AdaptedFrom)
		}
	}
	if !found {
		t.Fatal("no execute_js step stored")
	}
}

// Without an adapter the same reply is still corrected, not run: the seam is
// opt-in, and a host that leaves it nil sees the loop it always had.
func TestRun_NoReplyAdapterLeavesTheMarkupToTheCorrection(t *testing.T) {
	fake := newFakeLLM("fake",
		llm.CompletionResponse{Content: dsmlReadFile},
		llm.CompletionResponse{Content: "DONE\nok"},
	)
	sessions := newMemorySessions()
	sessions.put("s1", agentloop.Session{ID: "s1"})
	b := &readFileBuilder{}
	loop := agentloop.New(agentloop.Config{
		LLM: fake, Sessions: sessions, Steps: newMemorySteps(), SandboxBuilder: b, RequireScript: true,
	})
	if _, err := loop.Run(context.Background(), agentloop.RunRequest{SessionID: "s1", Message: "read a.go"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(b.paths) != 0 {
		t.Fatalf("readFile ran %q without an adapter", b.paths)
	}
	msgs := fake.Calls()[1].Messages
	if last := msgs[len(msgs)-1].Content; !strings.Contains(last, "tool call to `readFile`") {
		t.Errorf("correction = %q, want it to name readFile", last)
	}
}
