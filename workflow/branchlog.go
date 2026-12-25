package workflow

import (
	"slices"

	"github.com/mind-vm/goja"

	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// branchFrames is how many stack frames the log looks at to find the script's
// own: the native function, the library's when(), then the author's frame.
const branchFrames = 8

// maxBranchHits bounds the log. It keeps one entry per place and outcome, so
// a loop that evaluates a when() a million times adds nothing after its first
// two; the bound is for a script that builds when() calls dynamically.
const maxBranchHits = 4096

// branchHit is one outcome of a when(), at the position the sandbox reports
// (counted in the wrapped program; branchEntries moves it to the author's).
type branchHit struct {
	line, col int
	label     string
	value     bool
}

// resetBranches starts a new execution's log. A script that was suspended runs
// again from the top, so the last execution is the one that saw every branch.
func (s *effectStage) resetBranches() {
	s.mu.Lock()
	s.branches = s.branches[:0]
	s.mu.Unlock()
}

// noteBranch records a when() from the stack at the call. The script's own
// frame is the first one with no source name: the library is named
// "workflow:lib", and a native frame has no position. That is the rule the
// sandbox applies to the call sites of gated calls, so a when() and a call at
// the same place are comparable. The line is the sandbox's (one past the
// code's first line, as its sites are); AuthorSites moves it to the author's.
func (s *effectStage) noteBranch(frames []goja.StackFrame, label string, value bool) {
	for _, f := range frames {
		if f.SrcName() != "" {
			continue
		}
		p := f.Position()
		if p.Line < 1 {
			continue
		}
		hit := branchHit{line: p.Line - 1, col: p.Column, label: label, value: value}
		s.mu.Lock()
		defer s.mu.Unlock()
		if len(s.branches) >= maxBranchHits {
			return
		}
		for _, h := range s.branches {
			if h == hit {
				return
			}
		}
		s.branches = append(s.branches, hit)
		return
	}
}

// branchEntries is the log as the report carries it, in the author's code. A
// when() whose frame is not in the author's code (the wrapper's own) is left
// out.
func (s *effectStage) branchEntries(code string) []scenario.BranchEntry {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []scenario.BranchEntry
	for _, h := range s.branches {
		at := AuthorSites(code, [][2]int{{h.line, h.col}})
		if len(at) == 0 {
			continue
		}
		out = append(out, scenario.BranchEntry{Line: at[0][0], Col: at[0][1], Label: h.label, Value: h.value})
	}
	return out
}

// branchLabels is the log of a script in another language. Its calls reach
// when() without a position in the author's code, so the entries have none, and
// two places with the same label and outcome are one entry.
func (s *effectStage) branchLabels() []scenario.BranchEntry {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []scenario.BranchEntry
	for _, h := range s.branches {
		if e := (scenario.BranchEntry{Label: h.label, Value: h.value}); !slices.Contains(out, e) {
			out = append(out, e)
		}
	}
	return out
}
