package tui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/codeit/agent"
	"github.com/mind-vm/thinking-core/codeit/config"
	"github.com/mind-vm/thinking-core/codeit/diff"
	"github.com/mind-vm/thinking-core/sandbox"
)

// fake is a session whose runs the test writes itself.
type fake struct {
	mode  agent.Mode
	model config.Resolved
	sent  []string
	ctx   context.Context
	out   chan agent.Msg
	undo  []string
	tail  string // more text in every file
}

func (f *fake) Run(ctx context.Context, m string) (<-chan agent.Msg, error) {
	f.sent, f.ctx, f.out = append(f.sent, m), ctx, make(chan agent.Msg, 100)
	return f.out, nil
}
func (f *fake) Mode() agent.Mode           { return f.mode }
func (f *fake) SetMode(m agent.Mode)       { f.mode = m }
func (f *fake) Model() config.Resolved     { return f.model }
func (f *fake) SetModel(m config.Resolved) { f.model = m }
func (f *fake) Files(context.Context) ([]string, error) {
	return []string{"README.md", "cmd/main.go", "src/a.go", "src/a.go.txt", "src/deep/b.go"}, nil
}
func (f *fake) ReadFile(rel string) (string, error) {
	if rel == "cmd/main.go" {
		return "", errors.New("too large to show")
	}
	return "# text of " + rel + "\n" + f.tail, nil
}
func (f *fake) Undo() ([]string, error) {
	if f.undo == nil {
		return nil, agent.ErrNothingToUndo
	}
	return f.undo, nil
}
func (f *fake) Changes() []agent.Preview {
	h := diff.Texts("old\n", "new\n", 3)
	return []agent.Preview{{Path: "src/a.go", Hunks: h, Added: 1, Removed: 1}}
}

type screen struct {
	t *testing.T
	*Model
	f   *fake
	now time.Time
	// opened are the addresses given to the browser.
	opened []string
}

func newScreen(t *testing.T) *screen {
	s := &screen{t: t, f: &fake{mode: agent.ModeAsk, model: config.Resolved{ID: "glm", Provider: "p"}}, now: time.Unix(1000, 0)}
	s.Model = New(context.Background(), Options{
		Opened: Opened{Session: s.f}, Title: "proj", Now: func() time.Time { return s.now },
		OpenSession: func(id string) (Opened, error) {
			if id == "gone" {
				return Opened{}, errors.New("no session gone")
			}
			return Opened{Session: &fake{mode: s.f.mode, model: s.f.model}, History: []agentloop.RunStep{{StepType: "user", Content: "opening of <" + id + ">"}}}, nil
		},
		Sessions: func() ([]Stored, error) {
			return []Stored{{ID: "s1", Opening: "same"}, {ID: "s2", Opening: "same"}, {ID: "gone", Opening: "third"}}, nil
		},
		Open: func(u string) error { s.opened = append(s.opened, u); return nil },
		Resolve: func(spec string) (config.Resolved, error) {
			if spec == "bad" {
				return config.Resolved{}, errors.New("unknown model")
			}
			return config.Resolved{ID: spec}, nil
		},
	})
	s.Update(tea.WindowSizeMsg{Width: 70, Height: 24})
	s.Update(loadFiles(context.Background(), s.f)())
	return s
}

var named = map[string]tea.KeyPressMsg{
	"enter": {Code: tea.KeyEnter}, "esc": {Code: tea.KeyEscape}, "down": {Code: tea.KeyDown}, "pgup": {Code: tea.KeyPgUp},
	"space": {Code: tea.KeySpace, Text: " "}, "shift+tab": {Code: tea.KeyTab, Mod: tea.ModShift},
	"ctrl+c": {Code: 'c', Mod: tea.ModCtrl}, "ctrl+o": {Code: 'o', Mod: tea.ModCtrl}, "ctrl+l": {Code: 'l', Mod: tea.ModCtrl}, "ctrl+b": {Code: 'b', Mod: tea.ModCtrl},
	"up": {Code: tea.KeyUp}, "tab": {Code: tea.KeyTab}, "left": {Code: tea.KeyLeft}, "pgdown": {Code: tea.KeyPgDown}, "ctrl+j": {Code: 'j', Mod: tea.ModCtrl},
}

// press sends named keys, or the letters of anything else.
func (s *screen) press(keys ...string) (cmd tea.Cmd) {
	for _, k := range keys {
		if msg, ok := named[k]; ok {
			_, cmd = s.Update(msg)
			continue
		}
		for _, r := range k {
			_, cmd = s.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
		}
	}
	return cmd
}

func (s *screen) wait() { s.now = s.now.Add(time.Second) }

// run delivers messages of the current run; closing it when done is among them.
func (s *screen) run(msgs ...agent.Msg) tea.Cmd {
	s.t.Helper()
	closed := false
	for _, m := range msgs {
		if _, ok := m.(agent.Done); ok {
			closed = true
		}
	}
	_, cmd := s.Update(runMsg{msgs: msgs, closed: closed})
	return cmd
}

// text is the screen without styles. Every screen must fit the terminal.
func (s *screen) text() string {
	s.t.Helper()
	lines := s.screen()
	if len(lines) != s.height {
		s.t.Errorf("the screen has %d lines, the terminal %d", len(lines), s.height)
	}
	for _, l := range lines {
		if w := lipgloss.Width(l); w > s.width {
			s.t.Errorf("a line is %d wide in a terminal of %d: %q", w, s.width, ansi.Strip(l))
		}
	}
	return ansi.Strip(strings.Join(lines, "\n"))
}

func (s *screen) has(parts ...string) {
	s.t.Helper()
	text := s.text()
	for _, p := range parts {
		if !strings.Contains(text, p) {
			s.t.Errorf("the screen lacks %q:\n%s", p, text)
		}
	}
}

func (s *screen) lacks(p string) {
	s.t.Helper()
	if text := s.text(); strings.Contains(text, p) {
		s.t.Errorf("the screen has %q:\n%s", p, text)
	}
}

func ev(typ, content string) agent.Msg {
	return agent.Event{RunEvent: agentloop.RunEvent{Type: typ, Content: content}}
}

func callEv(name string, targets []string, errText string) agent.Msg {
	return agent.Event{RunEvent: agentloop.RunEvent{Type: "sandbox_event", Args: map[string]any{
		"kind": "call", "detail": `["a.go",{"x":1}]`,
		"payload": map[string]any{"name": name, "targets": targets, "verdict": "allow", "error": errText, "ms": int64(2)},
	}}}
}

func isQuit(cmd tea.Cmd) bool {
	if cmd == nil {
		return false
	}
	_, ok := cmd().(tea.QuitMsg)
	return ok
}

func TestARunFromMessageToAnswer(t *testing.T) {
	s := newScreen(t)
	s.press("fix it", "enter")
	if len(s.f.sent) != 1 || s.f.sent[0] != "fix it" {
		t.Fatalf("sent %q", s.f.sent)
	}
	s.run(ev("script_chunk", "readFile("), ev("script_chunk", `"a.go")`))
	s.has("› fix it", "▸ script …", `readFile("a.go")`, "esc stop")
	s.run(ev("execute_js", `readFile("a.go");`), callEv("readFile", nil, ""), callEv("exec", []string{"go", "go test ./..."}, "exec: not permitted"),
		ev("execute_js_result", "out"), agent.Usage{Tokens: agent.Tokens{Calls: 1, In: 12400, Cached: 8100, Out: 1200}, Latency: 1500 * time.Millisecond})
	s.has("✓ readFile a.go", "✗ exec go test ./...", "not permitted", "▸ result", "in 12.4k (8.1k cached) out 1.2k · 1.5s")
	s.lacks("script …")
	if n := strings.Count(s.text(), "readFile("); n != 1 {
		t.Errorf("the streamed script stayed beside the final one: %d", n)
	}
	s.run(ev("response", "All good"), agent.Done{})
	s.has("All good", "enter send")
}

func TestAnApprovalShowsTheChangeAndTakesTheKey(t *testing.T) {
	change := func(got *[]agent.Answer) agent.Approval {
		h := diff.Texts("a\nb\n", "a\nc\n", 3)
		return agent.Approval{Question: "Allow the agent to modify a.go?", Preview: agent.Preview{Path: "a.go", Hunks: h, Added: 1, Removed: 1},
			Reply: func(a agent.Answer) { *got = append(*got, a) }}
	}
	for _, tc := range []struct {
		keys []string
		want agent.Answer
	}{
		{[]string{"y"}, agent.Answer{Allow: true}},
		{[]string{"a"}, agent.Answer{Allow: true, Always: true}},
		{[]string{"n"}, agent.Answer{}},
		{[]string{"x", "enter", "r", "use yaml", "enter"}, agent.Answer{Reason: "use yaml"}},
	} {
		s := newScreen(t)
		s.press("go", "enter")
		var got []agent.Answer
		s.run(change(&got))
		s.has("? Allow the agent to modify a.go?", "a.go  +1 −1", "-b", "+c", "y once")
		s.wait()
		s.press(tc.keys...)
		if len(got) != 1 || got[0] != tc.want {
			t.Errorf("%v: answers %+v, want %+v", tc.keys, got, tc.want)
		}
		s.lacks("y once")
	}
}

// The dialog opens in the middle of a sentence. Its letters are no answer.
func TestTypingDoesNotApprove(t *testing.T) {
	s := newScreen(t)
	s.press("go", "enter")
	s.press("wh")
	var got []agent.Answer
	s.run(agent.Approval{Question: "Run rm?", Preview: agent.Preview{Argv: []string{"rm", "x"}}, Reply: func(a agent.Answer) { got = append(got, a) }})
	for range 3 {
		s.press("y")
		s.now = s.now.Add(200 * time.Millisecond)
	}
	if len(got) != 0 {
		t.Fatalf("typing answered: %+v", got)
	}
	s.wait()
	s.press("y")
	if len(got) != 1 || !got[0].Allow {
		t.Errorf("after a pause: %+v", got)
	}
	if s.input.Value() != "wh" {
		t.Errorf("the message begun is now %q", s.input.Value())
	}
}

func TestALongChangeScrolls(t *testing.T) {
	s := newScreen(t)
	s.press("go", "enter")
	var b strings.Builder
	for i := range 100 {
		fmt.Fprintf(&b, "line%d\n", i)
	}
	s.run(agent.Approval{Question: "Q?", Preview: agent.Preview{Path: "a", New: true, Hunks: diff.Texts("", b.String(), 3), Added: 100}, Reply: func(agent.Answer) {}})
	s.wait()
	s.has("(new file)", "+line0", "of 102", "y once")
	for range 30 {
		s.press("space")
	}
	s.has("+line99", "y once", "Q?")
}

func TestEscapeStopsTheRun(t *testing.T) {
	s := newScreen(t)
	s.press("go", "enter")
	s.press("later", "enter")
	s.has("next: later")
	s.run(agent.Approval{Question: "Q?", Reply: func(agent.Answer) { t.Error("esc answered the question") }})
	s.press("esc")
	if s.f.ctx.Err() == nil {
		t.Fatal("the run goes on")
	}
	s.run(ev("script_chunk", "half"), agent.Done{Err: context.Canceled})
	s.has("! stopped", "later")
	s.lacks("half")
	if len(s.f.sent) != 1 || s.input.Value() != "later" {
		t.Errorf("sent %q, input %q; the waiting message belongs back in the input", s.f.sent, s.input.Value())
	}
}

func TestAMessageDuringARunIsSentAfterIt(t *testing.T) {
	s := newScreen(t)
	s.press("one", "enter", "two", "enter", "three", "enter")
	s.run(ev("response", "A"), agent.Done{})
	if len(s.f.sent) != 2 || s.f.sent[1] != "two\nthree" {
		t.Errorf("sent %q", s.f.sent)
	}
}

func TestCtrlC(t *testing.T) {
	s := newScreen(t)
	s.press("text")
	if cmd := s.press("ctrl+c"); isQuit(cmd) || s.input.Value() != "" {
		t.Error("the first one clears the input")
	}
	s.press("go", "enter")
	if cmd := s.press("ctrl+c"); isQuit(cmd) || s.f.ctx.Err() == nil {
		t.Error("in a run it stops the run")
	}
	s.run(agent.Done{Err: context.Canceled})
	if !isQuit(s.press("ctrl+c")) {
		t.Error("with nothing else to do it quits")
	}
	// Leaving during a run waits for its end, so the session is complete.
	s.press("go", "enter")
	if cmd := s.press("/quit", "enter"); isQuit(cmd) || s.f.ctx.Err() == nil {
		t.Error("/quit did not stop the run first")
	}
	if !isQuit(s.run(agent.Done{Err: context.Canceled})) {
		t.Error("the run ended and the program stayed")
	}
}

func TestCommandsAndModes(t *testing.T) {
	s := newScreen(t)
	for _, want := range []agent.Mode{agent.ModeAutoEdit, agent.ModePlan, agent.ModeAsk} {
		if s.press("shift+tab"); s.f.mode != want {
			t.Errorf("mode %s, want %s", s.f.mode, want)
		}
	}
	s.press("/mode auto", "enter", "/model big", "enter")
	s.has("codeit · auto · big · proj")
	s.press("/model bad", "enter", "/nope", "enter")
	s.has("unknown model", "there is no /nope")
	if len(s.f.sent) != 0 {
		t.Errorf("a command went to the model: %q", s.f.sent)
	}
	s.press("/usr/bin is missing", "enter")
	if len(s.f.sent) != 1 {
		t.Error("a message that starts with a path was taken for a command")
	}
}

func TestQuestions(t *testing.T) {
	ask := func(q sandbox.InputRequestData, keys ...string) (got any) {
		s := newScreen(t)
		s.press("go", "enter")
		s.run(agent.Question{InputRequestData: q, Reply: func(v any) { got = v }})
		s.has(q.Message)
		s.wait()
		s.press(keys...)
		return got
	}
	if got := ask(sandbox.InputRequestData{InputType: "confirm", Message: "Sure?"}, "down", "enter"); got != false {
		t.Errorf("confirm = %v", got)
	}
	if got := ask(sandbox.InputRequestData{InputType: "choice", Message: "Which?", Options: []string{"a", "b"}}, "2"); got != "b" {
		t.Errorf("choice = %v", got)
	}
	if got := ask(sandbox.InputRequestData{InputType: "text", Message: "Name?"}, "enter", "bob", "enter"); got != "bob" {
		t.Errorf("text = %v", got)
	}
	opts := func(l ...string) (out []sandbox.QuestionOption) {
		for _, s := range l {
			out = append(out, sandbox.QuestionOption{Label: s})
		}
		return out
	}
	got := ask(sandbox.InputRequestData{InputType: "questions", Message: "Setup", Questions: []sandbox.Question{
		{ID: "x", Question: "One?", Options: opts("a", "b"), AllowOther: true},
		{ID: "y", Question: "Many?", Options: opts("c", "d", "e"), MultiSelect: true},
	}}, "3", "own", "enter", "1", "3", "enter")
	if fmt.Sprint(got) != "map[x:own y:[c e]]" {
		t.Errorf("questions = %v", got)
	}
}

func TestScrollingHoldsStillWhileLinesArrive(t *testing.T) {
	s := newScreen(t)
	s.press("go", "enter")
	for i := range 60 {
		s.run(callEv("exec", []string{"x", fmt.Sprintf("cmd%02d.", i)}, ""))
	}
	s.has("cmd59.")
	s.press("pgup")
	before := strings.Split(s.text(), "\n")[5]
	s.run(callEv("exec", []string{"x", "newer."}, ""))
	if after := strings.Split(s.text(), "\n")[5]; after != before {
		t.Errorf("the line read moved from %q to %q", before, after)
	}
	s.has("lines below")
}

// Any text at any size: nothing may break the frame or reach the terminal raw.
func TestTheScreenAlwaysFits(t *testing.T) {
	nasty := "\x1b[2J\x1b[1;1Hboo\ttab " + strings.Repeat("w", 200) + " 日本語日本語 é\r\n" + strings.Repeat("x\n", 30)
	for _, size := range [][2]int{{20, 8}, {21, 9}, {40, 12}, {80, 24}, {200, 60}, {3, 2}} {
		s := newScreen(t)
		s.Update(tea.WindowSizeMsg{Width: size[0], Height: size[1]})
		s.press("go", "enter")
		s.run(ev("script_chunk", nasty))
		s.text()
		s.run(ev("execute_js", nasty), callEv("exec", []string{"x", nasty}, nasty), ev("execute_js_result", nasty), ev("warning", nasty), ev("response", nasty))
		s.press("ctrl+o")
		s.text()
		s.Update(tea.PasteMsg{Content: nasty})
		s.text()
		s.run(agent.Approval{Question: nasty, Preview: agent.Preview{Path: nasty, Hunks: diff.Texts("", nasty, 3)}, Reply: func(agent.Answer) {}})
		s.wait()
		s.text()
		s.press("r")
		s.text()
		s.run(agent.Question{InputRequestData: sandbox.InputRequestData{InputType: "choice", Message: nasty, Options: []string{nasty, "b"}}})
		s.text()
		s.f.tail = nasty
		s.dialog = nil
		for _, keys := range [][]string{{"ctrl+b"}, {"enter"}, {"/diff", "enter"}, {"@"}} {
			if cmd := s.press(keys...); cmd != nil {
				if msg, ok := cmd().(fileMsg); ok {
					s.Update(msg)
				}
			}
			s.text()
		}
		if raw := strings.Join(s.screen(), "\n"); strings.Contains(raw, "\x1b[2J") || strings.Contains(raw, "\x1b[1;1H") {
			t.Errorf("%v: an escape sequence of the content reached the terminal", size)
		}
	}
}

func TestHistoryOfAContinuedSession(t *testing.T) {
	f := &fake{mode: agent.ModeAsk}
	m := New(context.Background(), Options{Opened: Opened{Session: f, History: []agentloop.RunStep{
		{StepType: "user", Content: "hello"}, {StepType: "execute_js", Content: "log(1)"}, {StepType: "execute_js_result", Content: "1"}, {StepType: "response", Content: "bye"},
	}, Notes: []string{"a warning"}}})
	text := ansi.Strip(strings.Join(m.screen(), "\n"))
	for _, want := range []string{"› hello", "log(1)", "▸ result", "bye", "! a warning"} {
		if !strings.Contains(text, want) {
			t.Errorf("lacks %q:\n%s", want, text)
		}
	}
}

func TestANarrowStatusKeepsTheMode(t *testing.T) {
	s := newScreen(t)
	s.f.mode = agent.ModeAutoEdit
	s.f.model.ID = "a-model-with-a-long-name"
	s.press("go", "enter")
	s.run(agent.Usage{Tokens: agent.Tokens{Calls: 1, In: 12400, Out: 5}})
	for w := 20; w < 100; w++ {
		s.Update(tea.WindowSizeMsg{Width: w, Height: 20})
		if first, _, _ := strings.Cut(s.text(), "\n"); !strings.Contains(first, "auto-edit") {
			t.Fatalf("%d wide: %q", w, first)
		}
	}
}

func TestACommandShowsWhileItRuns(t *testing.T) {
	s := newScreen(t)
	s.press("go", "enter")
	s.run(agent.Event{RunEvent: agentloop.RunEvent{Type: "sandbox_event", Content: "exec: go test ./...", Args: map[string]any{"kind": "exec"}}})
	s.has("… exec go test ./...")
	s.run(callEv("exec", []string{"go", "go test ./..."}, ""))
	s.has("✓ exec go test ./...")
	if n := strings.Count(s.text(), "go test"); n != 1 {
		t.Errorf("the command is shown %d times", n)
	}
}

func TestAnErrorIsShownOnce(t *testing.T) {
	s := newScreen(t)
	s.press("go", "enter")
	s.run(ev("error", "llm: 402 no credit"), agent.Done{Err: errors.New("llm: 402 no credit")})
	if n := strings.Count(s.text(), "402"); n != 1 {
		t.Errorf("shown %d times:\n%s", n, s.text())
	}
	s.press("go", "enter")
	s.run(ev("error", "context cancelled: context canceled"), agent.Done{Err: context.Canceled})
	s.has("stopped")
	s.lacks("context")
}

func TestThinkingIsFoldedAndAClickOpensIt(t *testing.T) {
	s := newScreen(t)
	s.press("go", "enter")
	s.run(ev("script_chunk", "log(1)"), ev("llm_call", "first idea\nsecond idea"), ev("execute_js", "log(1)"), ev("llm_call", " "))
	s.has("▸ thought, 2 lines", "log(1)")
	s.lacks("second idea")
	click := func(what string) {
		t.Helper()
		for y, l := range strings.Split(s.text(), "\n") {
			if strings.Contains(l, what) {
				s.Update(tea.MouseClickMsg{Button: tea.MouseLeft, X: 3, Y: y})
				return
			}
		}
		t.Fatalf("no %q to click", what)
	}
	click("▸ thought")
	s.has("second idea")
	if text := s.text(); strings.Index(text, "second idea") > strings.Index(text, "log(1)") {
		t.Error("the thinking is shown after the script it led to")
	}
	click("▸ thought")
	s.lacks("second idea")
	s.Update(tea.MouseClickMsg{Button: tea.MouseLeft, Y: 23})
	s.press("ctrl+o")
	s.has("second idea")
}

func TestTheAnswerIsMarkdownOnceItIsComplete(t *testing.T) {
	s := newScreen(t)
	s.press("go", "enter")
	s.run(ev("response_chunk", "It is **bo"))
	s.has("It is **bo")
	s.run(ev("response", "It is **bold**"), agent.Done{})
	s.has("It is bold")
	s.lacks("**")
}

func TestOpeningALink(t *testing.T) {
	s := newScreen(t)
	s.press("ctrl+l")
	s.has("no link in this session")
	s.press("go", "enter")
	s.run(ev("execute_js_result", "see https://a.example/x_(y)."), ev("response", "[docs](https://b.example/p?q=1), file:///etc/passwd and https://a.example/x_(y)"), agent.Done{})
	s.press("ctrl+l")
	s.has("Open in the browser", "1. https://a.example/x_(y)", "2. https://b.example/p?q=1", "esc close")
	s.lacks("3. ")
	s.press("esc")
	s.lacks("Open in the browser")
	s.press("ctrl+l")
	if cmd := s.press("2"); cmd == nil {
		t.Fatal("nothing was opened")
	} else {
		cmd()
	}
	if len(s.opened) != 1 || s.opened[0] != "https://b.example/p?q=1" {
		t.Errorf("opened %q", s.opened)
	}
}

func TestAnAnswerIsNotShownTwice(t *testing.T) {
	s := newScreen(t)
	s.press("go", "enter")
	s.run(ev("execute_js", "answer(`All done`)"), ev("response", "All done"), agent.Done{})
	s.has("▸ script, 1 lines")
	if n := strings.Count(s.text(), "All done"); n != 1 {
		t.Errorf("shown %d times:\n%s", n, s.text())
	}
	s.press("ctrl+o")
	s.has("answer(`All done`)")
}

func TestNewAndEarlierSessions(t *testing.T) {
	s := newScreen(t)
	s.press("hello", "enter", "/new", "enter")
	s.has("a run is going")
	s.run(ev("response", "hi"), agent.Usage{Tokens: agent.Tokens{Calls: 1, In: 5}}, agent.Done{})
	s.do("/new", "enter")
	s.has("opening of <>")
	s.lacks("hello")
	s.lacks("in 5")
	s.do("/sessions", "enter")
	s.has("Go back to", "same", "third")
	s.do("2")
	s.has("opening of <s2>")
	s.do("/sessions", "enter")
	s.do("3")
	s.has("no session gone", "opening of <s2>")
}

func TestUndoReports(t *testing.T) {
	s := newScreen(t)
	s.press("/undo", "enter")
	s.has("changed no file")
	s.f.undo = []string{"a.go", "b.go"}
	s.press("/undo", "enter")
	s.has("undone: a.go, b.go")
}

func TestNothingIsSentToASessionThatIsBeingLeft(t *testing.T) {
	s := newScreen(t)
	cmd := s.press("/new", "enter")
	s.press("early", "enter")
	if len(s.f.sent) != 0 || s.input.Value() != "early" {
		t.Errorf("sent %q, input %q", s.f.sent, s.input.Value())
	}
	s.Update(cmd())
	s.press("enter")
	if got := s.opt.Session.(*fake).sent; len(got) != 1 || got[0] != "early" {
		t.Errorf("the new session got %q", got)
	}
}

func TestTheStateIsToldOutside(t *testing.T) {
	s := newScreen(t)
	var got []string
	s.opt.State = func(st State, waiting string) { got = append(got, fmt.Sprint(st, waiting)) }
	s.press("go", "enter")
	s.run(ev("script_chunk", "x"))
	s.run(agent.Approval{Question: "Run it?", Reply: func(agent.Answer) {}})
	s.wait()
	s.press("y")
	s.run(agent.Question{InputRequestData: sandbox.InputRequestData{InputType: "confirm", Message: "Sure?"}, Reply: func(any) {}})
	s.press("esc")
	s.run(ev("response", "see https://x.example"), agent.Done{Err: context.Canceled})
	s.press("ctrl+l") // the user's own list is nobody waiting for them
	if want := "1 2Run it? 1 2Sure? 1 0"; strings.Join(got, " ") != want {
		t.Errorf("states = %q, want %q", strings.Join(got, " "), want)
	}
}

func TestTheEndNamesWhatNothingChecked(t *testing.T) {
	s := newScreen(t)
	s.press("go", "enter")
	s.run(ev("response", "All good"), agent.Done{Unchecked: []string{"a.go"}})
	s.has("All good", "not checked: no command ran after the last change to a.go")
	s.press("again", "enter")
	s.run(agent.Done{Err: context.Canceled, Unchecked: []string{"b.go"}})
	s.has("stopped", "change to b.go")
}

func TestStoppingAtTheTokenQuestion(t *testing.T) {
	s := newScreen(t)
	s.press("go", "enter", "later", "enter")
	var got any
	s.run(agent.Question{InputRequestData: sandbox.InputRequestData{InputType: "choice", Message: "This message has used 1.0M tokens. Go on?", Options: []string{"go on", "stop here"}}, Reply: func(v any) { got = v }})
	s.has("used 1.0M tokens", "1. go on", "2. stop here")
	s.wait()
	s.press("2")
	if got != "stop here" {
		t.Fatalf("answered %v", got)
	}
	s.run(agent.Done{Err: agent.ErrStopped})
	s.has("stopped", "later")
	if len(s.f.sent) != 1 || s.input.Value() != "later" {
		t.Errorf("sent %q, input %q; the waiting message was written for the run that was stopped", s.f.sent, s.input.Value())
	}
}
