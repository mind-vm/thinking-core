package agentloop_test

import (
	"context"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"testing"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/agentloopmem"
	"github.com/mind-vm/thinking-core/llm"
)

var updateGolden = flag.Bool("update", false, "rewrite testdata/run_prompts.golden.json from the current loop")

const goldenPath = "testdata/run_prompts.golden.json"

// goldenScenario is one scripted conversation whose every LLM request is
// pinned. The prompt is the one interface the model has, so a refactor of
// how the loop assembles it must show up here as a diff rather than as a
// behaviour change nobody noticed.
type goldenScenario struct {
	name    string
	cfg     func(*agentloop.Config)
	seed    []llm.CompletionResponse
	message string
	replies []llm.CompletionResponse
}

func jsReply(code string) llm.CompletionResponse {
	return llm.CompletionResponse{Content: "```javascript\n" + code + "\n```", InputTokens: 11, OutputTokens: 5}
}

func toolReply(prose, code string) llm.CompletionResponse {
	args, _ := json.Marshal(map[string]string{"code": code})
	return llm.CompletionResponse{Content: prose, ToolCalls: []llm.ToolCall{{ID: "provider-id", Name: "javascript", Arguments: string(args)}}, InputTokens: 11, OutputTokens: 5}
}

// goldenScenarios covers every message the loop injects into a prompt that
// is not a persisted turn. Two scenarios because RequireScript allows only
// maxProseRetries prose corrections per run.
func goldenScenarios() []goldenScenario {
	seed := []llm.CompletionResponse{
		jsReply("state.base = { rows: [{ id: 1 }] };\nlog('seeded');"),
		{Content: "DONE\nSeed done.", InputTokens: 3, OutputTokens: 2},
	}
	return []goldenScenario{
		{
			name: "corrections_and_notices",
			cfg: func(c *agentloop.Config) {
				c.RequireScript = true
				c.BudgetNotice = true
				c.MaxIterations = 12
				asked := 0
				c.AnswerCheck = func(_ context.Context, in agentloop.AnswerCheckInput) (string, error) {
					asked++
					if asked == 1 {
						return "state the row count in the answer", nil
					}
					return "", nil
				}
			},
			seed:    seed,
			message: "main task",
			replies: []llm.CompletionResponse{
				{Content: "", InputTokens: 20, OutputTokens: 7, ThoughtSignatures: []string{"sig-empty"}},
				{Content: "", InputTokens: 21, OutputTokens: 0},
				{Content: "Let me look at the files first.", InputTokens: 22, OutputTokens: 6},
				{Content: "```javascript\n// earlier turn, body omitted: its logs are in the next message and what it kept is in state\n```", InputTokens: 23, OutputTokens: 4},
				jsReply("throw new Error('boom');"),
				jsReply("throw new Error('boom');"),
				{Content: "I will count.\n```javascript\nstate.rows = [{ a: 1 }, { a: 2 }];\nlog('counted', state.rows.length);\nanswer('early');\n```", InputTokens: 30, OutputTokens: 9, ThoughtSignatures: []string{"sig-6"}},
				jsReply("answer('x');"),
				jsReply("log('revising');"),
				jsReply("log('still revising');"),
				jsReply("answer('final answer');"),
			},
		},
		{
			name:    "tool_call_and_data_blocks",
			cfg:     func(c *agentloop.Config) { c.RequireScript = true },
			seed:    seed,
			message: "second task",
			replies: []llm.CompletionResponse{
				{Content: "<function=readFile>\n<parameter=path>a.go</parameter>\n</function>", InputTokens: 12, OutputTokens: 8},
				{Content: "```javascript\nstate.text = blocks[0];\nlog(blocks[0]);\n```\n\n```go\nvar re = `^#`\n```", InputTokens: 13, OutputTokens: 9},
				{Content: "```javascript\nanswer(state.text);\n```", InputTokens: 14, OutputTokens: 4},
			},
		},
		{
			name: "tool_channel",
			cfg: func(c *agentloop.Config) {
				c.Channel = agentloop.ChannelTool
				c.RequireScript = true
			},
			seed:    []llm.CompletionResponse{toolReply("", "state.base = 1; log('seeded');"), toolReply("", "answer('seed done');")},
			message: "third task",
			replies: []llm.CompletionResponse{
				{Content: "I would look at the files.", InputTokens: 20, OutputTokens: 7},
				{Content: "", InputTokens: 21, OutputTokens: 7},
				toolReply("Counting.", "state.n = 2;\nlog('n < 3');"),
				toolReply("", "throw new Error('boom');"),
				{Content: "There are two.", InputTokens: 22, OutputTokens: 6},
			},
		},
	}
}

type goldenMessage struct {
	Role              string   `json:"role"`
	Content           string   `json:"content"`
	ThoughtSignatures []string `json:"thought_signatures,omitempty"`

	ToolCalls  []llm.ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
}

type goldenCall struct {
	Model    string          `json:"model"`
	Tools    []llm.Tool      `json:"tools,omitempty"`
	Messages []goldenMessage `json:"messages"`
}

func recordCalls(calls []llm.CompletionRequest) []goldenCall {
	out := make([]goldenCall, 0, len(calls))
	for _, c := range calls {
		g := goldenCall{Model: c.Model, Tools: c.Tools}
		for _, m := range c.Messages {
			g.Messages = append(g.Messages, goldenMessage{Role: m.Role, Content: m.Content, ThoughtSignatures: m.ThoughtSignatures, ToolCalls: m.ToolCalls, ToolCallID: m.ToolCallID})
		}
		out = append(out, g)
	}
	return out
}

// runGoldenScenario seeds a prior run on a fresh session, then drives the
// scenario's run and returns the LLM requests of the second run only.
func runGoldenScenario(t *testing.T, sc goldenScenario) []goldenCall {
	t.Helper()
	sessions := agentloopmem.NewSessionStore(nil)
	steps := agentloopmem.NewStepStore()
	build := func(fake *fakeLLM) agentloop.Loop {
		cfg := agentloop.Config{LLM: fake, Sessions: sessions, Steps: steps, SandboxBuilder: emptyBuilder{}, Model: "golden"}
		sc.cfg(&cfg)
		return agentloop.New(cfg)
	}
	if _, err := build(newFakeLLM("seed", sc.seed...)).Run(context.Background(), agentloop.RunRequest{SessionID: "s", Message: "seed task"}); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	fake := newFakeLLM("golden", sc.replies...)
	if _, err := build(fake).Run(context.Background(), agentloop.RunRequest{SessionID: "s", Message: sc.message}); err != nil {
		t.Fatalf("run: %v", err)
	}
	return recordCalls(fake.Calls())
}

func TestRun_PromptsAreGolden(t *testing.T) {
	got := map[string][]goldenCall{}
	for _, sc := range goldenScenarios() {
		got[sc.name] = runGoldenScenario(t, sc)
	}
	raw, err := json.MarshalIndent(got, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	raw = append(raw, '\n')
	if *updateGolden {
		if err := os.MkdirAll(filepath.Dir(goldenPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(goldenPath, raw, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatalf("read golden (run with -update to create): %v", err)
	}
	if string(want) != string(raw) {
		t.Errorf("prompts differ from %s; inspect with `go test ./agentloop -run PromptsAreGolden -update` and git diff", goldenPath)
	}
}
