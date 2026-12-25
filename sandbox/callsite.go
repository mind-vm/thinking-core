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

// maxCapture is how many stack frames callSites looks at. Native frames
// (Array.map and friends) sit between script frames, so it is a good deal
// more than maxSites.
const maxCapture = 64

// siteBase is what callSites needs to turn goja's wrapped-program positions
// back into positions in the code the host handed over.
type siteBase struct {
	lines int // lines in the code; a frame past them is the wrapper's own
	// A line whose leading text autoReturn rewrote: columns on it are shifted
	// by fixDelta (0 on lines autoReturn left alone).
	fixLine, fixDelta int
}

// countLines counts lines the way goja does, because a frame is judged
// against it: \n, \r\n (one), a lone \r, U+2028 and U+2029 all end a line,
// string literals included. Counting only \n would leave a script with a
// lone \r looking one line long, and every call after it positionless.
func countLines(code string) int {
	n := 1
	for i := 0; i < len(code); i++ {
		switch code[i] {
		case '\r':
			if i+1 < len(code) && code[i+1] == '\n' {
				i++
			}
			n++
		case '\n':
			n++
		case 0xE2: // U+2028 and U+2029 are E2 80 A8 / E2 80 A9
			if i+2 < len(code) && code[i+1] == 0x80 && (code[i+2] == 0xA8 || code[i+2] == 0xA9) {
				i += 2
				n++
			}
		}
	}
	return n
}

// SetCallSites says where the calls that follow are made, for a script the
// runtime does not run itself: a language that calls the bound functions from
// Go (ADR-0041) has no frame of its own there. Positions are as callSites
// reports them, innermost first. Nil goes back to the runtime's frames; a
// language sets the sites before a call and nil after it.
func (s *Sandbox) SetCallSites(sites []Pos) { s.givenSites = sites }

// GivenCallSites are the sites SetCallSites set, for a function bound without
// the gate.
func (s *Sandbox) GivenCallSites() []Pos { return s.givenSites }

// callSites reports where in the running script the current gated call was
// made, innermost first: element 0 is the call itself, the rest are the
// callers' open calls (a helper's caller, and so on).
//
// For an ordinary call goja records the opening parenthesis, so a position
// names the "(" of f(...), which is what separates two calls on one line.
// That is not universal: a tagged template reports the start of the
// expression, and a getter (a gated function reached by property access)
// the access. A gated Go function is not a constructor, so `new f()` never
// reaches a call at all. Callers that map a position to a call expression
// should match on the expression's span, not only on its "(". Frames are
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
	if s.givenSites != nil {
		return append([]Pos(nil), s.givenSites[:min(len(s.givenSites), maxSites)]...)
	}
	// Only the innermost maxCapture frames are copied: an unbounded capture
	// costs memory proportional to the recursion depth on every gated call,
	// and only sixteen sites are kept anyway. A script frame deeper than that
	// window is not reported. The buffer is reused; this runs on the JS
	// goroutine, one call at a time.
	frames := s.runtime.CaptureCallStack(maxCapture, s.siteBuf[:0])
	s.siteBuf = frames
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
	b := siteBase{lines: countLines(code)}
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
