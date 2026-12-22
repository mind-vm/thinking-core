package agentloop_test

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/llm"
	"github.com/mind-vm/thinking-core/redact"
)

func toolRig(replies ...llm.CompletionResponse) *stepRig {
	r := newStepRig(replies...)
	r.cfg.Channel = agentloop.ChannelTool
	return r
}

func (r *stepRig) run(t *testing.T, message string) agentloop.RunResult {
	t.Helper()
	res, err := r.loop().Run(context.Background(), agentloop.RunRequest{SessionID: "s1", Message: message})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	return res
}

// last is the newest request without its system prompt.
func (r *stepRig) last() []llm.Message {
	calls := r.fake.Calls()
	return calls[len(calls)-1].Messages[1:]
}

func call(id, args string) []llm.ToolCall {
	return []llm.ToolCall{{ID: id, Name: "javascript", Arguments: args}}
}

func wantMessages(t *testing.T, got, want []llm.Message) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("messages:\n%s\nwant:\n%s", show(got), show(want))
	}
}

func show(ms []llm.Message) string {
	var b strings.Builder
	for _, m := range ms {
		fmt.Fprintf(&b, "  %s %q calls=%v answers=%q\n", m.Role, m.Content, m.ToolCalls, m.ToolCallID)
	}
	return b.String()
}

// paired fails unless every call is followed by its result and every result
// follows its call, with ids used once: what a host may reject a request for.
func paired(t *testing.T, ms []llm.Message) {
	t.Helper()
	seen := map[string]bool{}
	for i, m := range ms {
		if len(m.ToolCalls) > 0 {
			id := m.ToolCalls[0].ID
			if len(m.ToolCalls) != 1 || seen[id] || len(id) != 9 || i+1 >= len(ms) || ms[i+1].Role != "tool" || ms[i+1].ToolCallID != id {
				t.Fatalf("message %d: a call without its own result:\n%s", i, show(ms))
			}
			seen[id] = true
		}
		if m.Role == "tool" && (i == 0 || len(ms[i-1].ToolCalls) == 0) {
			t.Fatalf("message %d: a result without a call:\n%s", i, show(ms))
		}
	}
}

func TestToolChannel_ScriptsAreCallsAndStayInThePrompt(t *testing.T) {
	r := toolRig(
		toolReply("Looking.", "log('a < b');"),
		toolReply("", "log('two');"),
		toolReply("", "answer('done');"),
	)
	if res := r.run(t, "go"); res.FinalText != "done" {
		t.Fatalf("answer %q", res.FinalText)
	}
	first := r.fake.Calls()[0]
	if len(first.Tools) != 1 || first.Tools[0].Name != "javascript" {
		t.Errorf("tools offered: %+v", first.Tools)
	}
	if sys := first.Messages[0].Content; strings.Contains(sys, "```javascript") || !strings.Contains(sys, "Call the javascript tool with one script") {
		t.Errorf("the prompt still describes a block:\n%s", sys)
	}
	// The first script is there in full on the third call. On the text
	// channel it would be a placeholder by now.
	wantMessages(t, r.last(), []llm.Message{
		{Role: "user", Content: "go"},
		{Role: "assistant", Content: "Looking.", ToolCalls: call("s00000002", `{"code":"log('a < b');"}`)},
		{Role: "tool", ToolCallID: "s00000002", Content: "a < b"},
		{Role: "assistant", ToolCalls: call("s00000004", `{"code":"log('two');"}`)},
		{Role: "tool", ToolCallID: "s00000004", Content: "two"},
	})
	// Each request begins with the one before it: what a prompt cache needs.
	calls := r.fake.Calls()
	for i := 1; i < len(calls); i++ {
		prev := calls[i-1].Messages
		if !reflect.DeepEqual(calls[i].Messages[:len(prev)], prev) {
			t.Errorf("request %d does not extend request %d", i, i-1)
		}
	}
}

// The log must not know the channel: that is what lets a session change it.
func TestToolChannel_TheLogReadsLikeATextRun(t *testing.T) {
	type row struct{ kind, content, reply string }
	rows := func(r *stepRig) []row {
		var out []row
		for _, s := range r.steps.All("s1") {
			var a struct{ Reply string }
			_ = json.Unmarshal(s.ToolArgs, &a)
			out = append(out, row{s.StepType, s.Content, a.Reply})
		}
		return out
	}
	tool := toolRig(toolReply("Looking.", "log(1);"), toolReply("", "answer('x');"))
	tool.run(t, "go")
	text := newStepRig(
		llm.CompletionResponse{Content: "Looking.\n\n```javascript\nlog(1);\n```"}, llm.CompletionResponse{Content: "```javascript\nanswer('x');\n```"})
	text.run(t, "go")
	if a, b := rows(tool), rows(text); !reflect.DeepEqual(a, b) {
		t.Errorf("tool run logged\n%q\ntext run\n%q", a, b)
	}
}

func TestToolChannel_ASessionCanChangeChannel(t *testing.T) {
	r := newStepRig(jsReply("log(1);"), jsReply("answer('first');"),
		toolReply("", "answer('second');"), jsReply("answer('third');"))
	r.run(t, "one")
	r.cfg.Channel = agentloop.ChannelTool
	r.run(t, "two")
	wantMessages(t, r.last(), []llm.Message{
		{Role: "user", Content: "one"},
		{Role: "assistant", ToolCalls: call("s00000002", `{"code":"log(1);"}`)},
		{Role: "tool", ToolCallID: "s00000002", Content: "1"},
		{Role: "assistant", ToolCalls: call("s00000004", `{"code":"answer('first');"}`)},
		{Role: "tool", ToolCallID: "s00000004", Content: "(the script logged nothing; only what you pass to log() comes back)"},
		{Role: "assistant", Content: "first"},
		{Role: "user", Content: "two"},
	})
	r.cfg.Channel = agentloop.ChannelText
	r.run(t, "three")
	for _, m := range r.last() {
		if len(m.ToolCalls) > 0 || m.Role == "tool" {
			t.Fatalf("a native message on the text channel:\n%s", show(r.last()))
		}
	}
	if got := r.last()[7]; got.Content != "```javascript\nanswer('second');\n```" {
		t.Errorf("the native script reads %q on the text channel", got.Content)
	}
}

// A program run stores its script and its answer and nothing between them.
func TestToolChannel_AProgramRunBeforeItHasAResult(t *testing.T) {
	r := toolRig(toolReply("", "answer('ok');"))
	for req := (agentloop.StepRequest{Message: "nightly", Script: "answer('42');"}); ; req = (agentloop.StepRequest{}) {
		res, err := r.step(t, req)
		if err != nil {
			t.Fatal(err)
		}
		if res.Outcome == agentloop.OutcomeAnswered {
			break
		}
	}
	r.run(t, "and now?")
	wantMessages(t, r.last(), []llm.Message{
		{Role: "user", Content: "nightly"},
		{Role: "assistant", ToolCalls: call("s00000002", `{"code":"answer('42');"}`)},
		{Role: "tool", ToolCallID: "s00000002", Content: "(the script ended the task; its answer follows)"},
		{Role: "assistant", Content: "42"},
		{Role: "user", Content: "and now?"},
	})
}

// Every phase in a process of its own must send what one Run sends.
func TestToolChannel_StepsSendTheSamePrompts(t *testing.T) {
	replies := []llm.CompletionResponse{toolReply("Hm.", "state.a = 1; log('x');"), toolReply("", "throw new Error('no');"), toolReply("", "answer('ok');")}
	whole := toolRig(replies...)
	whole.run(t, "go")
	steps := toolRig(replies...)
	res, err := steps.step(t, agentloop.StepRequest{Message: "go"})
	for i := 0; err == nil && res.Outcome == agentloop.OutcomeContinue && i < 10; i++ {
		res, err = steps.step(t, agentloop.StepRequest{})
	}
	if err != nil || res.FinalText != "ok" {
		t.Fatalf("%+v, %v", res, err)
	}
	if !reflect.DeepEqual(whole.fake.Calls(), steps.fake.Calls()) {
		t.Error("a run driven by Step sent other prompts than Run")
	}
}

// A trim cuts between messages. Whatever budget it cuts to, no call may lose
// its result and no result its call.
func TestToolChannel_NoBudgetSplitsACallFromItsResult(t *testing.T) {
	trimmed := 0
	for budget := 700; budget < 2600; budget += 37 {
		var replies []llm.CompletionResponse
		for i := range 8 {
			replies = append(replies, toolReply("", fmt.Sprintf("log('%d %s');", i, strings.Repeat("x", 90+40*(i%3)))))
		}
		r := toolRig(append(replies, toolReply("", "answer('ok');"))...)
		r.cfg.ContextBudget = agentloop.ContextBudget{MaxTokens: budget, Reserve: 200}
		r.run(t, "go")
		for _, c := range r.fake.Calls() {
			paired(t, c.Messages)
			if len(c.Messages) > 2 && strings.Contains(c.Messages[1].Content, "were dropped") {
				trimmed++
			}
		}
	}
	if trimmed == 0 {
		t.Fatal("no budget trimmed anything: this test proves nothing")
	}
}

func TestToolChannel_HistoryWindowAndCompactionKeepPairs(t *testing.T) {
	for window := 1; window <= 12; window++ {
		for keep := 1; keep <= 6; keep++ {
			var replies []llm.CompletionResponse
			for range 4 {
				replies = append(replies, toolReply("", "log('l');"), toolReply("", "answer('a');"))
			}
			summaries := make([]llm.CompletionResponse, 40)
			for i := range summaries {
				summaries[i].Content = "summary"
			}
			r := toolRig(replies...)
			r.cfg.HistoryWindow = window
			r.cfg.Compactor = &agentloop.SummarizingCompactor{LLM: newFakeLLM("sum", summaries...), Trigger: keep + 1, Keep: keep}
			for i := range 4 {
				r.run(t, fmt.Sprint("task ", i))
			}
			for _, c := range r.fake.Calls() {
				paired(t, c.Messages)
			}
		}
	}
}

// A text reply cannot carry a script with a line of backticks: the block
// ends there. An argument can, and it has to survive storage and replay.
func TestToolChannel_AScriptMayHoldAFence(t *testing.T) {
	code := "/* The file will hold:\n```\nx := 1\n```\n*/\nstate.x = 1;\nlog('kept');"
	r := toolRig(toolReply("", code), toolReply("", "answer('x is ' + state.x);"))
	if res := r.run(t, "go"); res.FinalText != "x is 1" {
		t.Errorf("answer %q", res.FinalText)
	}
	var got struct{ Code string }
	if err := json.Unmarshal([]byte(r.last()[1].ToolCalls[0].Arguments), &got); err != nil || got.Code != code {
		t.Errorf("replayed script %q, %v", got.Code, err)
	}
}

func TestToolChannel_WhatCountsAsAScript(t *testing.T) {
	native := func(calls ...llm.ToolCall) llm.CompletionResponse {
		return llm.CompletionResponse{ToolCalls: calls, OutputTokens: 5}
	}
	for name, c := range map[string]struct {
		reply  llm.CompletionResponse
		script string
	}{
		"the first of several": {native(
			llm.ToolCall{Name: "javascript", Arguments: `{"code":"log(1);"}`},
			llm.ToolCall{Name: "javascript", Arguments: `{"code":"log(2);"}`}), "log(1);"},
		"another argument name":        {native(llm.ToolCall{Name: "javascript", Arguments: `{"script":"log(1);"}`}), "log(1);"},
		"bare code, gpt-oss's name":    {native(llm.ToolCall{Name: "javascript<|channel|>commentary", Arguments: "log(1);"}), "log(1);"},
		"sandbox functions as tools":   {native(llm.ToolCall{Name: "log", Arguments: `{"values":"a"}`}, llm.ToolCall{Name: "log", Arguments: `{"values":"b"}`}), "log(\"a\");\nlog(\"b\");"},
		"a block, from a host without": {jsReply("log(1);"), "log(1);"},
	} {
		r := toolRig(c.reply)
		if _, err := r.step(t, agentloop.StepRequest{Message: "go"}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		all := r.steps.All("s1")
		if s := all[len(all)-1]; s.StepType != "execute_js" || s.Content != c.script {
			t.Errorf("%s: stored %s %q, want the script %q", name, s.StepType, s.Content, c.script)
		}
	}
}

func TestToolChannel_ACallWithoutAScriptIsCorrected(t *testing.T) {
	for args, why := range map[string]string{
		`{"code": "log(1`: `Your call to javascript carried no script: its arguments must be a JSON object with the script in "code". Nothing ran.`,
		`{}`:              `Your call to javascript carried no script: its arguments must be a JSON object with the script in "code". Nothing ran.`,
	} {
		// Without RequireScript too: the model meant to act, so this is no answer.
		r := toolRig(llm.CompletionResponse{ToolCalls: call("p", args), OutputTokens: 3}, toolReply("", "answer('ok');"))
		if res := r.run(t, "go"); res.FinalText != "ok" {
			t.Fatalf("answer %q", res.FinalText)
		}
		wantMessages(t, r.last(), []llm.Message{
			{Role: "user", Content: "go"},
			{Role: "assistant", Content: "(called javascript with " + args + ")"},
			{Role: "user", Content: why + " Call the javascript tool with your script, and call answer(result) when you have the result."},
		})
	}
}

// Prose ends a run once something ran; before that it only describes work.
func TestToolChannel_RequireScriptAcceptsProseOnlyAfterAScript(t *testing.T) {
	prose := llm.CompletionResponse{Content: "All tests pass.", OutputTokens: 4}
	r := toolRig(prose, toolReply("", "log('ran');"), prose)
	r.cfg.RequireScript = true
	if res := r.run(t, "go"); res.FinalText != "All tests pass." || len(r.fake.Calls()) != 3 {
		t.Errorf("answer %q after %d calls, want the prose accepted on the third", res.FinalText, len(r.fake.Calls()))
	}

	r = toolRig(prose, prose, prose)
	r.cfg.RequireScript = true
	if _, err := r.loop().Run(context.Background(), agentloop.RunRequest{SessionID: "s1", Message: "go"}); err == nil {
		t.Error("a run that never acted ended as answered")
	}
}

// An answer may show the user a javascript block. It was never a script.
func TestToolChannel_AnAnswerWithABlockIsNotACall(t *testing.T) {
	answer := "Use this:\n```javascript\nalert(1)\n```"
	r := toolRig(toolReply("", "answer("+fmt.Sprintf("%q", answer)+");"), toolReply("", "answer('ok');"))
	r.run(t, "one")
	r.run(t, "two")
	if got := r.last()[3]; got.Content != answer || len(got.ToolCalls) != 0 {
		t.Errorf("the answer is replayed as %+v", got)
	}
}

func TestToolChannel_SecretsStayOutOfReplayedCalls(t *testing.T) {
	r := toolRig(toolReply("key sk-123", "log('sk-123');"), toolReply("", "answer('ok');"))
	r.cfg.Redactor = redact.New([]string{"sk-123"}, []string{"[key]"})
	r.run(t, "go")
	if s := show(r.last()); strings.Contains(s, "sk-123") {
		t.Errorf("a secret went back to the model:\n%s", s)
	}
}

// The script is shown as it is written and before it runs, and not at all
// when a Redactor is set: a secret can be cut in two by a chunk.
func TestToolChannel_StreamsTheScript(t *testing.T) {
	for _, secret := range []string{"", "s3cret-value"} {
		r := toolRig(llm.CompletionResponse{ToolCalls: call("a", `{"code":"answer('hi')"}`)})
		if secret != "" {
			r.cfg.Redactor = redact.FromSecrets(map[string]string{"KEY": secret})
		}
		var got []string
		_, err := r.loop().Run(context.Background(), agentloop.RunRequest{SessionID: "s1", Message: "go", OnEvent: func(e agentloop.RunEvent) {
			if e.Type == "script_chunk" || e.Type == "execute_js" {
				got = append(got, e.Type+" "+e.Content)
			}
		}})
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"script_chunk answer('hi')", "execute_js answer('hi')"}
		if secret != "" {
			want = want[1:]
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("secret %q: events %q, want %q", secret, got, want)
		}
	}
}
