package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/codeit/agent"
)

// do presses keys and delivers what the last one loads.
func (s *screen) do(keys ...string) {
	s.t.Helper()
	if cmd := s.press(keys...); cmd != nil {
		s.Update(cmd())
	}
}

func TestTheFilesPane(t *testing.T) {
	s := newScreen(t)
	s.do("ctrl+b")
	s.has("README.md", "▸ cmd/", "▸ src/")
	s.lacks("a.go")
	s.press("down", "down", "enter")
	s.has("▾ src/", "✎ a.go  +1 −1", "▸ deep/")
	s.press("down")
	s.do("enter")
	s.has("src/a.go · changes", "-old", "+new")
	s.do("d")
	s.has("# text of src/a.go", "(d: changes)")
	s.press("left", "left")
	s.has("▸ src/")
	s.press("up", "up")
	s.do("enter")
	s.has("── README.md", "text of README.md")
	s.lacks("# text of README.md") // rendered as Markdown
	s.press("down", "enter", "down")
	s.do("enter")
	s.has("too large to show")
	s.press("c")
	s.has("a.go  +1 −1")
	s.lacks("README.md")
	s.press("esc")
	s.lacks("a.go")
}

func TestThePaneStandsBesideTheTranscriptWhenThereIsRoom(t *testing.T) {
	s := newScreen(t)
	s.press("hello there", "enter")
	s.Update(tea.WindowSizeMsg{Width: 140, Height: 30})
	s.do("ctrl+b")
	s.has("hello there", "README.md")
	// A click lands in the column it is made in.
	for y, l := range strings.Split(s.text(), "\n") {
		if strings.Contains(l, "src/") {
			s.Update(tea.MouseClickMsg{Button: tea.MouseLeft, X: 100, Y: y})
		}
	}
	s.has("▾ src/")
	s.press("tab", "typed")
	if s.input.Value() != "typed" {
		t.Errorf("after tab the input has %q", s.input.Value())
	}
	s.Update(tea.WindowSizeMsg{Width: 70, Height: 24})
	s.lacks("hello there")
}

func TestFilesTheAgentReadAreMarked(t *testing.T) {
	s := newScreen(t)
	s.press("go", "enter")
	s.run(callEv("readFile", nil, "")) // reads a.go
	if !s.files.read["a.go"] {
		t.Error("the read was not noted")
	}
	if cmd := s.run(callEv("editFile", []string{"src/a.go"}, "")); cmd == nil {
		t.Error("a write did not refresh the changes")
	}
}

func TestDiffShowsAllChanges(t *testing.T) {
	s := newScreen(t)
	s.do("/diff", "enter")
	s.has("all changes", "src/a.go  +1 −1", "-old", "+new")
}

func TestNamingAFile(t *testing.T) {
	s := newScreen(t)
	s.press("look at @a.g")
	s.has("› src/a.go", "  src/a.go.txt")
	s.press("down", "up", "tab")
	if v := s.input.Value(); v != "look at @src/a.go " {
		t.Fatalf("input = %q", v)
	}
	s.press("and @src/a.go.txt mail me@x.example @nofile", "enter")
	if want := "look at `src/a.go` and `src/a.go.txt` mail me@x.example @nofile"; len(s.f.sent) != 1 || s.f.sent[0] != want {
		t.Errorf("sent %q, want %q", s.f.sent, want)
	}
}

func TestEscapeClosesTheOfferAndNotTheRun(t *testing.T) {
	s := newScreen(t)
	s.press("go", "enter", "@src")
	s.has("› src/")
	s.press("esc")
	s.lacks("› src/")
	if s.f.ctx.Err() != nil {
		t.Error("the run was stopped")
	}
	s.press("/")
	s.has("› src/a.go")
}

func TestAnApprovalOutranksThePane(t *testing.T) {
	s := newScreen(t)
	s.press("go", "enter")
	s.do("ctrl+b")
	var got []agent.Answer
	s.run(agent.Approval{Question: "Run it?", Reply: func(a agent.Answer) { got = append(got, a) }})
	s.wait()
	s.press("y")
	if len(got) != 1 || !got[0].Allow {
		t.Errorf("answers = %+v", got)
	}
}

func TestMatchRanks(t *testing.T) {
	list := []string{"x/main_test.go", "main/other.go", "main.go", "domain.go", "m/a/i/n.txt"}
	if got := strings.Join(match(list, "main", 9), " "); got != "main.go x/main_test.go domain.go main/other.go m/a/i/n.txt" {
		t.Errorf("order = %s", got)
	}
}

func TestAGroupedReadShowsAndMarksEveryFile(t *testing.T) {
	s := newScreen(t)
	s.press("go", "enter")
	s.run(agent.Event{RunEvent: agentloop.RunEvent{Type: "sandbox_event", Args: map[string]any{
		"kind": "call", "detail": `[["src/a.go:10-60","README.md"]]`,
		"payload": map[string]any{"name": "readFiles", "verdict": "allow"},
	}}})
	s.has("✓ readFiles src/a.go:10-60, README.md")
	if !s.files.read["src/a.go"] || !s.files.read["README.md"] {
		t.Errorf("read = %v", s.files.read)
	}
}
