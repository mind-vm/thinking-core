package agentloop_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/llm"
	"github.com/mind-vm/thinking-core/sandbox"
)

// toy is a language of four statements, each a line: "print X", "keep X"
// (into the state), "fail" and "answer X". It answers through the sandbox, as
// a real implementation does.
type toy struct{ states []string }

func (*toy) Name() string { return "Toy" }
func (*toy) Protocol(native bool) string {
	return fmt.Sprintf("PROTOCOL native=%v, finish with answer(result).", native)
}
func (*toy) API(*sandbox.Sandbox) string { return "def answer(result)" }
func (*toy) Extract(reply string) (string, bool) {
	_, rest, ok := strings.Cut(reply, "```toy\n")
	script, _, closed := strings.Cut(rest, "\n```end") // a fence of its own, to see that the language finds it
	return script, ok && closed
}
func (y *toy) Shape(state json.RawMessage) string {
	if string(state) == "{}" {
		return ""
	}
	return "SHAPE " + string(state)
}
func (y *toy) Run(ctx context.Context, sb *sandbox.Sandbox, script string, state json.RawMessage, _ int) (string, json.RawMessage, error) {
	y.states = append(y.states, string(state))
	var logs []string
	for _, line := range strings.Split(script, "\n") {
		verb, arg, _ := strings.Cut(line, " ")
		switch verb {
		case "print":
			logs = append(logs, arg)
		case "keep":
			state = json.RawMessage(`{"kept":"` + arg + `"}`)
		case "answer":
			if _, _, err := sb.ExecuteTurnContext(ctx, "answer("+fmt.Sprintf("%q", arg)+")", nil); err != nil {
				return "", nil, err
			}
		case "fail":
			return strings.Join(logs, "\n"), state, errors.New("ToyError: line 2")
		case "refuse":
			return "", nil, errors.New("not run")
		}
	}
	return strings.Join(logs, "\n"), state, nil
}

func toyBlock(s string) string { return "```toy\n" + s + "\n```end" }

func toyCall(name, args string) llm.CompletionResponse {
	return llm.CompletionResponse{OutputTokens: 1, ToolCalls: []llm.ToolCall{{ID: "x", Name: name, Arguments: args}}}
}

func runToy(t *testing.T, ch agentloop.Channel, replies ...llm.CompletionResponse) (*toy, *fakeLLM, agentloop.RunResult) {
	t.Helper()
	fake, lang := newFakeLLM("fake", replies...), &toy{}
	sessions := newMemorySessions()
	sessions.put("s1", agentloop.Session{ID: "s1"})
	res, err := agentloop.New(agentloop.Config{
		LLM: fake, Sessions: sessions, Steps: newMemorySteps(), SandboxBuilder: emptyBuilder{},
		Channel: ch, Language: lang, RequireScript: true, BudgetNotice: true, MaxIterations: len(replies) + 1,
	}).Run(context.Background(), agentloop.RunRequest{SessionID: "s1", Message: "go"})
	if err != nil {
		t.Fatal(err)
	}
	return lang, fake, res
}

// jsWords mean nothing in another language. A message of the loop that still
// has one needs an entry in say.
var jsWords = regexp.MustCompile(`(?i)javascript|typescript|console\.|\blog\(|\blogs\b|logged|\bstate\b|backtick|undefined`)

func prompts(f *fakeLLM) string {
	var b strings.Builder
	for _, r := range f.calls {
		for _, x := range r.Tools {
			fmt.Fprintf(&b, "tool %s: %s %s\n", x.Name, x.Description, x.Parameters)
		}
		for _, m := range r.Messages {
			fmt.Fprintf(&b, "%s: %s\n", m.Role, m.Content)
			for _, c := range m.ToolCalls {
				fmt.Fprintf(&b, "call %s %s\n", c.Name, c.Arguments)
			}
		}
	}
	return b.String()
}

func check(t *testing.T, text string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(text, w) {
			t.Errorf("the prompts do not have %q", w)
		}
	}
	if bad := jsWords.FindString(text); bad != "" {
		i := strings.Index(text, bad)
		t.Errorf("the prompts speak of %q: …%s…", bad, text[max(0, i-80):min(len(text), i+80)])
	}
}

func TestLanguage_Text(t *testing.T) {
	text := func(s string) llm.CompletionResponse { return llm.CompletionResponse{Content: s, OutputTokens: 1} }
	lang, fake, res := runToy(t, agentloop.ChannelText,
		text("I will do it."),
		text("Now.\n"+toyBlock("keep one\nprint hello")),
		text(toyBlock("keep two\nfail")),
		text(toyBlock("refuse")),
		text(toyBlock("keep three")),
		text(toyBlock("print x\nanswer early")),
		text(toyBlock("answer done")),
	)
	if res.FinalText != "done" {
		t.Errorf("final text %q", res.FinalText)
	}
	// What a failed script returns is kept, what a refused one had is not.
	want := `[{} {"kept":"one"} {"kept":"two"} {"kept":"two"} {"kept":"three"} {"kept":"three"}]`
	if got := fmt.Sprint(lang.states); got != want {
		t.Errorf("states %s\nwant   %s", got, want)
	}
	check(t, prompts(fake), "PROTOCOL native=false", "def answer(result)", "no ```toy block", "Now.\n\n```toy\nkeep one", "# earlier turn, body omitted",
		"Error: ToyError: line 2\n(variables set before the error are kept", "Error: not run\n(variables are unchanged", "the script printed nothing", "also printed the output above",
		`SHAPE {"kept":"three"}`)
}

func TestLanguage_Tool(t *testing.T) {
	_, fake, res := runToy(t, agentloop.ChannelTool,
		llm.CompletionResponse{Content: "I will do it.", OutputTokens: 1},
		toyCall("readFile", `{"path":"a"}`),
		toyCall("toy", `{"code":"keep one"}`),
		toyCall("toy", `{"code":"print x"}`),
		toyCall("toy", `{"code":"answer done"}`),
	)
	if res.FinalText != "done" {
		t.Errorf("final text %q", res.FinalText)
	}
	check(t, prompts(fake), "PROTOCOL native=true", "tool toy: Run one Toy script in the sandbox. Returns what the script prints.", "did not call the toy tool",
		"There is no tool readFile", `call toy {"code":"keep one"}`, "the script printed nothing")
}

func TestLanguage_Conflicts(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("UserOutput speaks JavaScript and must be refused")
		}
	}()
	agentloop.New(agentloop.Config{LLM: newFakeLLM("f"), Sessions: newMemorySessions(), Steps: newMemorySteps(), SandboxBuilder: emptyBuilder{}, Language: &toy{}, UserOutput: true})
}
