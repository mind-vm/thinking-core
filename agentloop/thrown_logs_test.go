package agentloop_test

import (
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/llm"
)

// What a script read before it threw is often what explains the throw: the
// file whose text an edit did not find. Without it a small model wrote "I
// cannot see the output" and tried the same edit again.
func TestAThrownScriptStillShowsWhatItLogged(t *testing.T) {
	r := toolRig(
		llm.CompletionResponse{ToolCalls: call("a", `{"code":"log('line one'); throw new Error('no such text');"}`)},
		llm.CompletionResponse{ToolCalls: call("b", `{"code":"answer('done')"}`)},
	)
	r.run(t, "go")
	msgs := r.last()
	got := msgs[len(msgs)-1].Content
	if !strings.HasPrefix(got, "Error: ") || !strings.Contains(got, "no such text") {
		t.Errorf("the result does not start with the error:\n%s", got)
	}
	if !strings.Contains(got, "Logged before the error:\nline one") {
		t.Errorf("the log is gone:\n%s", got)
	}
}

// A script that reads and forgets log() gets told so, on either channel; an
// empty result made a small model guess what the file said.
func TestASilentScriptIsToldThatOnlyLogComesBack(t *testing.T) {
	const want = "(the script logged nothing; only what you pass to log() comes back)"
	r := toolRig(
		llm.CompletionResponse{ToolCalls: call("a", `{"code":"const a = 1"}`)},
		llm.CompletionResponse{ToolCalls: call("b", `{"code":"answer('done')"}`)},
	)
	r.run(t, "go")
	if msgs := r.last(); msgs[len(msgs)-1].Content != want {
		t.Errorf("tool channel: %q", msgs[len(msgs)-1].Content)
	}

	_, fake := runScripted(t, script(`const a = 1`), script(`answer("done")`))
	msgs := fake.Calls()[1].Messages
	found := false
	for _, m := range msgs {
		found = found || strings.Contains(m.Content, want)
	}
	if !found {
		t.Errorf("text channel: no hint in %+v", msgs)
	}
}
