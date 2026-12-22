package agentloop

import (
	"testing"

	"github.com/mind-vm/thinking-core/llm"
)

func streamed(deltas ...llm.ToolCallDelta) (text string, chunks int) {
	s := &scriptStreamer{onEvent: func(e RunEvent) {
		if e.Type == "script_chunk" {
			text += e.Content
			chunks++
		}
	}}
	for _, d := range deltas {
		s.onCall(d)
	}
	return text, chunks
}

// A provider cuts the arguments anywhere, so every cut has to give the same
// text: inside the key, an escape, a \u sequence, a surrogate pair.
func TestScriptStreamerDecodesAcrossEveryCut(t *testing.T) {
	const args = `{ "code" : "log(\"a\\n\");\n// \u00fc \ud83d\ude00 \ud83d x ü\\" }`
	const want = "log(\"a\\n\");\n// ü 😀 \uFFFD x ü\\"
	if got, _ := streamed(llm.ToolCallDelta{Name: "javascript", Arguments: args}); got != want {
		t.Fatalf("whole = %q, want %q", got, want)
	}
	for i := range args {
		for j := i; j <= len(args); j++ {
			if (j < len(args) && args[j]&0xC0 == 0x80) || args[i]&0xC0 == 0x80 {
				continue // a JSON frame cannot end inside a character
			}
			got, _ := streamed(
				llm.ToolCallDelta{Name: "javascript", Arguments: args[:i]},
				llm.ToolCallDelta{Name: "javascript", Arguments: args[i:j]},
				llm.ToolCallDelta{Name: "javascript", Arguments: args[j:]})
			if got != want {
				t.Fatalf("cut at %d and %d = %q, want %q", i, j, got, want)
			}
		}
	}
}

// Only what will run is shown.
func TestScriptStreamerStaysSilent(t *testing.T) {
	for name, d := range map[string]llm.ToolCallDelta{
		"a second call":      {Index: 1, Name: "javascript", Arguments: `{"code":"x"}`},
		"another tool":       {Name: "readFile", Arguments: `{"code":"x"}`},
		"another first key":  {Name: "javascript", Arguments: `{"why":"x","code":"y"}`},
		"arguments not JSON": {Name: "javascript", Arguments: `log(1)`},
	} {
		if got, n := streamed(d); n != 0 {
			t.Errorf("%s: streamed %q", name, got)
		}
	}
}
