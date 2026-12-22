package tui

import (
	"context"
	"fmt"
	"strings"

	"charm.land/lipgloss/v2"

	"github.com/mind-vm/thinking-core/agentloop"
)

type kind int

const (
	kindUser kind = iota
	kindScript
	kindCall
	kindResult
	kindAnswer
	kindNote
)

// item is one entry of the transcript. It keeps its lines until its text or
// the width changes: a long session is drawn on every key, and only the last
// entry is ever new.
type item struct {
	kind kind
	text string
	// live is a script or an answer still being written, or a command running.
	live bool
	// failed is a call that did not run or an error.
	failed bool

	lines    []string
	width    int
	expanded bool
}

// How much of a script and its output is shown until ctrl+o asks for all.
const (
	scriptLines = 12
	resultLines = 8
)

func (it *item) render(width int, expanded bool) []string {
	if it.lines != nil && it.width == width && it.expanded == expanded {
		return it.lines
	}
	it.width, it.expanded = width, expanded
	inner := width - 2
	switch it.kind {
	case kindUser:
		it.lines = append([]string{""}, prefix(wrap(it.text, inner, bold), accent.Render("› "), "  ")...)
	case kindScript:
		title := "▸ script"
		if it.live {
			title += " …"
		}
		body := wrap(it.text, inner, lipgloss.NewStyle())
		if !expanded {
			// While it is written the end is what is new.
			body = clip(body, scriptLines, it.live)
		}
		it.lines = append([]string{"", dim.Render(title)}, prefix(body, "  ", "  ")...)
	case kindCall:
		mark, style := good.Render("✓"), dim
		switch {
		case it.live:
			mark, style = accent.Render("…"), lipgloss.NewStyle()
		case it.failed:
			mark, style = bad.Render("✗"), lipgloss.NewStyle()
		}
		it.lines = prefix(wrap(it.text, width-4, style), "  "+mark+" ", "    ")
	case kindResult:
		body := wrap(strings.TrimRight(it.text, "\n"), inner, dim)
		if !expanded {
			body = clip(body, resultLines, false)
		}
		it.lines = append([]string{dim.Render("▸ result")}, prefix(body, "  ", "  ")...)
	case kindAnswer:
		it.lines = append([]string{""}, wrap(it.text, width, lipgloss.NewStyle())...)
	case kindNote:
		style := warn
		if it.failed {
			style = bad
		}
		it.lines = prefix(wrap(it.text, inner, style), style.Render("! "), "  ")
	}
	return it.lines
}

// clip keeps n lines, the first or the last ones, and says what is missing.
func clip(lines []string, n int, tail bool) []string {
	if len(lines) <= n {
		return lines
	}
	more := dim.Render(fmt.Sprintf("… %d more lines, ctrl+o", len(lines)-n))
	if tail {
		return append([]string{more}, lines[len(lines)-n:]...)
	}
	return append(lines[:n:n], more)
}

// stream is the transcript and the window into it.
type stream struct {
	items    []*item
	expanded bool
	// up is how many lines the window is above the end. Zero follows what
	// arrives; anything else stays on what is being read.
	up int
	// total is the line count of the last drawing, to keep the window still
	// while lines are added below it.
	total int
}

func (s *stream) add(it *item) { s.items = append(s.items, it) }

// last is the newest item when it is of kind k and still live.
func (s *stream) last(k kind) *item {
	if n := len(s.items); n > 0 && s.items[n-1].kind == k && s.items[n-1].live {
		return s.items[n-1]
	}
	return nil
}

// grow appends a piece to the live item of kind k, starting one if needed.
func (s *stream) grow(k kind, piece string) {
	it := s.last(k)
	if it == nil {
		it = &item{kind: k, live: true}
		s.add(it)
	}
	it.text += piece
	it.lines = nil
}

// settle replaces the live item of kind k by its final text. What was
// streamed is a preview; this is what counts.
func (s *stream) settle(k kind, text string) {
	it := s.last(k)
	if it == nil {
		it = &item{kind: k}
		s.add(it)
	}
	it.text, it.live, it.lines = text, false, nil
}

// drop removes live items: their reply was not accepted, or never finished.
func (s *stream) drop() {
	kept := s.items[:0]
	for _, it := range s.items {
		if !it.live {
			kept = append(kept, it)
		}
	}
	s.items = kept
}

// failed says whether the transcript ends in an error.
func (s *stream) failed() bool {
	n := len(s.items)
	return n > 0 && s.items[n-1].kind == kindNote && s.items[n-1].failed
}

func (s *stream) scroll(lines int) { s.up = max(s.up+lines, 0) }

// view is exactly height lines.
func (s *stream) view(width, height int) []string {
	var all []string
	for _, it := range s.items {
		all = append(all, it.render(width, s.expanded)...)
	}
	if s.up > 0 && s.total > 0 {
		s.up = max(s.up+len(all)-s.total, 0)
	}
	s.total = len(all)
	s.up = min(s.up, max(len(all)-height, 0))
	end := len(all) - s.up
	out := append([]string(nil), all[max(end-height, 0):end]...)
	for len(out) < height {
		out = append(out, "")
	}
	return out
}

// event puts one event of the loop into the transcript.
func (s *stream) event(e agentloop.RunEvent) {
	switch e.Type {
	case "script_chunk":
		s.grow(kindScript, e.Content)
	case "response_chunk":
		s.grow(kindAnswer, e.Content)
	case "execute_js":
		if s.last(kindScript) == nil {
			s.drop() // prose before a script on the text channel
		}
		s.settle(kindScript, e.Content)
	case "execute_js_result":
		if strings.TrimSpace(e.Content) != "" {
			s.add(&item{kind: kindResult, text: e.Content})
		}
	case "response":
		s.settle(kindAnswer, e.Content)
	case "warning", "error":
		if strings.Contains(e.Content, context.Canceled.Error()) {
			return // the end of the run says so once
		}
		s.drop()
		s.add(&item{kind: kindNote, text: e.Content, failed: e.Type == "error"})
	case "compacted":
		s.add(&item{kind: kindNote, text: "the older part of the conversation was summarized"})
	case "budget_trimmed":
		s.add(&item{kind: kindNote, text: "the oldest messages no longer fit and were left out"})
	case "sandbox_event":
		switch e.Args["kind"] {
		case "exec":
			// The one call that can take minutes is shown when it starts.
			s.grow(kindCall, "exec "+strings.TrimPrefix(e.Content, "exec: "))
		case "call":
			s.call(e)
		}
	}
}

func (s *stream) call(e agentloop.RunEvent) {
	p, _ := e.Args["payload"].(map[string]any)
	name, _ := p["name"].(string)
	verdict, _ := p["verdict"].(string)
	failure, _ := p["error"].(string)
	targets, _ := p["targets"].([]string)
	what := ""
	switch {
	case name == "exec" && len(targets) > 1:
		what = targets[1]
	case len(targets) > 0:
		what = targets[0]
	default:
		// A read names no target; its first argument says what was read.
		detail, _ := e.Args["detail"].(string)
		what = firstArg(detail)
	}
	text := strings.TrimSpace(name + " " + what)
	if ms, _ := p["ms"].(int64); ms >= 1000 {
		text += fmt.Sprintf("  %.1fs", float64(ms)/1000)
	}
	switch {
	case failure != "":
		text += "\n" + strings.TrimPrefix(failure, name+": ")
	case verdict == "approved":
		text += "  (approved)"
	}
	s.settle(kindCall, text)
	s.items[len(s.items)-1].failed = failure != ""
}

// history fills the transcript from a stored session.
func (s *stream) history(steps []agentloop.RunStep) {
	for _, st := range steps {
		switch st.StepType {
		case "user":
			s.add(&item{kind: kindUser, text: st.Content})
		case "execute_js":
			s.add(&item{kind: kindScript, text: st.Content})
		case "execute_js_result":
			if strings.TrimSpace(st.Content) != "" {
				s.add(&item{kind: kindResult, text: st.Content})
			}
		case "response":
			s.add(&item{kind: kindAnswer, text: st.Content})
		case "error":
			s.add(&item{kind: kindNote, text: st.Content, failed: true})
		}
	}
}
