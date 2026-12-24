package agentloop

import (
	"encoding/json"
	"regexp"
	"strings"

	"github.com/mind-vm/thinking-core/llm"
)

// scriptStreamer turns the argument deltas of a native call into
// "script_chunk" events carrying the script as it is written.
//
// It is a preview and errs on the side of silence. It follows only the first
// call, the one that runs, and only arguments that start with "code", which
// is what the tool's schema leads to. Everything fromToolCalls accepts beyond
// that still runs; it just is not seen being typed.
type scriptStreamer struct {
	onEvent func(RunEvent)
	tool    string // the language's tool, besides the usual names
	pending string // JSON text not yet emitted
	open    bool   // inside the code string
	done    bool
}

var codeStringRe = regexp.MustCompile(`^\s*\{\s*"code"\s*:\s*"`)

func (s *scriptStreamer) onCall(d llm.ToolCallDelta) {
	if s.done || d.Index != 0 || (!isScriptTool(d.Name) && cleanToolName(d.Name) != s.tool) {
		return
	}
	s.pending += d.Arguments
	if !s.open {
		loc := codeStringRe.FindStringIndex(s.pending)
		if loc == nil {
			return
		}
		s.open, s.pending = true, s.pending[loc[1]:]
	}
	n, closed := stringPrefix(s.pending)
	s.done = closed
	if n == 0 {
		return
	}
	var text string
	if json.Unmarshal([]byte(`"`+s.pending[:n]+`"`), &text) != nil {
		// Not JSON after all, so the call will not parse either.
		s.done = true
		return
	}
	s.pending = s.pending[n:]
	s.onEvent(RunEvent{Type: "script_chunk", Content: text})
}

// stringPrefix is how much of a JSON string's inside can be decoded now, and
// whether its closing quote follows. A delta can end inside an escape, or
// between the two halves of a surrogate pair, where decoding would put a
// replacement character on the screen that the script does not contain.
func stringPrefix(s string) (n int, closed bool) {
	for n < len(s) {
		switch {
		case s[n] == '"':
			return n, true
		case s[n] != '\\':
			n++
			continue
		case n+1 >= len(s):
			return n, false
		case s[n+1] != 'u':
			n += 2
			continue
		case n+6 > len(s):
			return n, false
		}
		if isHighSurrogate(s[n+2 : n+6]) {
			rest := s[n+6:]
			if len(rest) < 6 && strings.HasPrefix(rest, `\u`[:min(2, len(rest))]) {
				return n, false
			}
		}
		n += 6
	}
	return n, false
}

// isHighSurrogate reports whether four hex digits are D800 to DBFF.
func isHighSurrogate(hex string) bool {
	return strings.ContainsAny(hex[:1], "dD") && strings.ContainsAny(hex[1:2], "89abAB")
}
