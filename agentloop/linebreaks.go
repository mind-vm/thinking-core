package agentloop

import (
	"fmt"
	"strings"
)

// lineBreakNotice tells of the one mistake in writing source code from
// JavaScript that no error reports: "x\n" inside a template literal arrives in
// the file as an open quote and a new line. It is about JavaScript only, so it
// holds for whatever language the file is in. Of 245 recorded scripts that wrote
// Go files it flags 20, all of them broken, and misses 16. It is a remark and not
// a refusal because the mix can be meant
// (docs/bench/09-writing-code-from-javascript.md).
const lineBreakNotice = "a template literal in this script has line breaks and also \\n, and each \\n became a line break in the text. " +
	"Where source code needs the two characters, write \\\\n, or put the text between <<<END and a line that is only END. Check the file you wrote."

// mixesLineBreaks reports whether a template literal of the script has both a
// real line break and a \n. A scanner like the sandbox's own, with its limit: a
// regular expression with a quote in it can hide what follows.
func mixesLineBreaks(code string) bool {
	// Each open template is one entry: what it has so far, and the brace
	// depth its current ${ began at.
	type template struct {
		breaks, escapes, raw bool
		depth                int
	}
	var open []template
	inText := false // in the text of the innermost template, not in its ${}
	depth := 0
	for i := 0; i < len(code); i++ {
		c := code[i]
		if inText {
			t := &open[len(open)-1]
			switch {
			case c == '\\' && i+1 < len(code):
				i++
				t.escapes = t.escapes || code[i] == 'n'
			case c == '\n':
				t.breaks = true
			case c == '$' && i+1 < len(code) && code[i+1] == '{':
				i++
				t.depth, inText = depth, false
			case c == '`':
				if t.breaks && t.escapes && !t.raw {
					return true
				}
				open = open[:len(open)-1]
				inText = false
			}
			continue
		}
		switch c {
		case '\'', '"':
			for i++; i < len(code) && code[i] != c && code[i] != '\n'; i++ {
				if code[i] == '\\' {
					i++
				}
			}
		case '/':
			end := ""
			if strings.HasPrefix(code[i:], "//") {
				end = "\n"
			} else if strings.HasPrefix(code[i:], "/*") {
				end = "*/"
			}
			if end == "" {
				continue
			}
			n := strings.Index(code[i+2:], end)
			if n < 0 {
				return false
			}
			i += 2 + n + len(end) - 1
		case '`':
			open = append(open, template{raw: strings.HasSuffix(code[:i], "String.raw")})
			inText = true
		case '{':
			depth++
		case '}':
			if n := len(open); n > 0 && open[n-1].depth == depth {
				inText = true
			} else if depth > 0 {
				depth--
			}
		}
	}
	return false
}

// maxEffects bounds the list in a message; a loop may have written hundreds.
const maxEffects = 10

func listEffects(effects []string) string {
	more := ""
	if n := len(effects) - maxEffects; n > 0 {
		effects, more = effects[:maxEffects], fmt.Sprintf("; and %d more", n)
	}
	return strings.Join(effects, "; ") + more
}
