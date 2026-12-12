package sandbox

import (
	"strings"
	"unicode"
)

// Pos is a position in the script a gated call came from: Line and Col both
// count from 1. Col counts UTF-8 bytes, the way goja does (a line with "ä"
// before a call is one column further along than an editor shows).
type Pos struct {
	Line, Col int
}

// maxSites bounds Call.Sites. A recursive script could otherwise put its
// whole stack into every call event; sixteen frames is deeper than any
// helper chain a workflow diagram needs to attribute a call through.
const maxSites = 16

// siteBase is what callSites needs to turn goja's wrapped-program positions
// back into positions in the code the host handed over.
type siteBase struct {
	lines int // lines in the code; a frame past them is the wrapper's own
	// A line whose leading text autoReturn rewrote: columns on it are shifted
	// by fixDelta (0 on lines autoReturn left alone).
	fixLine, fixDelta int
}

// callSites reports where in the running script the current gated call was
// made, innermost first: element 0 is the call itself, the rest are the
// callers' open calls (a helper's caller, and so on).
//
// goja records a call at its opening parenthesis, so a position names the
// "(" of f(...), which is what separates two calls on one line. Frames are
// kept only when their source name is empty — what RunString gives the
// model's script. A program the host runs under a name (RunScript) is not the
// script and is left out on purpose, as are native frames (Array.map, the
// gated Go function itself), whose positions mean nothing to an author.
// JS pack modules and require() are also unnamed and so also show up; that
// is a known limit, not a feature.
//
// Positions are relative to the code given to ExecuteTurnContext (or
// Execute): the wrapper's first line is subtracted, and a frame outside the
// code (the wrapper's own closing call) is dropped.
func (s *Sandbox) callSites() []Pos {
	frames := s.runtime.CaptureCallStack(0, nil)
	var out []Pos
	for _, f := range frames {
		if f.SrcName() != "" {
			continue
		}
		p := f.Position()
		line := p.Line - 1 // "(function(){\n" put the code on line 2
		if line < 1 || (s.site.lines > 0 && line > s.site.lines) {
			continue
		}
		col := p.Column
		if line == s.site.fixLine {
			col += s.site.fixDelta
		}
		out = append(out, Pos{Line: line, Col: col})
		if len(out) == maxSites {
			break
		}
	}
	return out
}

// autoReturnFix finds the one line autoReturn rewrote. It replaces the line's
// indentation with "return ", so every column on it moves; recording how far
// lets Execute report positions in the code the caller wrote.
func autoReturnFix(code string) siteBase {
	b := siteBase{lines: strings.Count(code, "\n") + 1}
	old := strings.Split(code, "\n")
	now := strings.Split(autoReturn(code), "\n")
	for i := range old {
		if old[i] == now[i] {
			continue
		}
		indent := len(old[i]) - len(strings.TrimLeftFunc(old[i], unicode.IsSpace))
		b.fixLine, b.fixDelta = i+1, indent-len("return ")
		break
	}
	return b
}
