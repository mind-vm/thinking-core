// Package tui is codeit's screen: the transcript of a session as it happens,
// an input, a status line, and the questions a run asks.
//
// There is one Bubble Tea model. The transcript and the dialogs are plain
// structs it calls, so a message has one way through the program.
package tui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/textarea"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/codeit/agent"
	"github.com/mind-vm/thinking-core/codeit/config"
)

// Session is what the screen shows and drives; *agent.Agent is one.
type Session interface {
	Run(ctx context.Context, message string) (<-chan agent.Msg, error)
	Mode() agent.Mode
	SetMode(agent.Mode)
	Model() config.Resolved
	SetModel(config.Resolved)
	Files(ctx context.Context) ([]string, error)
	ReadFile(rel string) (string, error)
	Changes() []agent.Preview
	Undo() ([]string, error)
}

// Opened is a session to show.
type Opened struct {
	Session Session
	// Language is what its scripts are written in, for the colours.
	Language string
	// History is what was said before, for a continued session.
	History []agentloop.RunStep
	// Notes are shown first: what could not be loaded.
	Notes []string
}

// Stored is a session of this workspace that can be gone back to.
type Stored struct {
	ID      string
	Updated time.Time
	Opening string // its first message
}

// Options are what the screen needs besides the session.
type Options struct {
	Opened
	// OpenSession starts another session, or goes back to the one with this id. The
	// one on the screen is over once it succeeds.
	OpenSession func(id string) (Opened, error)
	// Sessions lists the stored ones, the newest first.
	Sessions func() ([]Stored, error)
	// Title names the workspace in the status line.
	Title string
	// Resolve finds a model for /model.
	Resolve func(spec string) (config.Resolved, error)
	// Git describes the checkout ("main +2"), empty outside one. It may run a
	// command and is called off the main loop.
	Git func() string
	// Open shows a web address in the browser.
	Open func(url string) error
	// State is told when the session starts working, waits for the person or
	// is done; waiting names the question. It must not block.
	State func(s State, waiting string)
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

// State is what the session is doing, for whoever watches from outside.
type State int

const (
	Idle State = iota
	Working
	Waiting
)

// Model is the program's state.
type Model struct {
	opt    Options
	ctx    context.Context
	width  int
	height int

	stream stream
	files  files
	offer  completion
	input  textarea.Model
	dialog dialog
	guard  guard
	// typed is when the last key came; a dialog that opens starts from it.
	typed time.Time

	// msgs is the run's channel while one is going.
	msgs    <-chan agent.Msg
	cancel  context.CancelFunc
	started time.Time
	// queued is a message written during a run, sent when it ends.
	queued   string
	quitting bool
	// switching is true until another session is open. The one on the screen
	// is being closed, so nothing may be sent to it.
	switching bool
	// picked is what the choice in a list of the user's own leads to.
	picked tea.Cmd

	// told is the last state reported.
	told        State
	toldWaiting string

	tokens  agent.Tokens
	latency time.Duration
	git     string
	spin    int
}

// New builds the model. Cancelling ctx stops a run.
func New(ctx context.Context, opt Options) *Model {
	if opt.Now == nil {
		opt.Now = time.Now
	}
	m := &Model{opt: opt, ctx: ctx, width: 80, height: 24, input: *newInput("What should be done?", 8), files: newFiles()}
	m.stream.history(opt.History)
	for _, n := range opt.Notes {
		m.note(n, false)
	}
	return m
}

func newInput(placeholder string, maxHeight int) *textarea.Model {
	in := textarea.New()
	in.Placeholder = placeholder
	in.ShowLineNumbers = false
	in.Prompt = "› "
	in.DynamicHeight, in.MinHeight, in.MaxHeight = true, 1, maxHeight
	in.CharLimit = 0
	in.KeyMap.InsertNewline = key.NewBinding(key.WithKeys("shift+enter", "alt+enter", "ctrl+j"))
	st := in.Styles()
	st.Focused.CursorLine = lipgloss.NewStyle()
	st.Focused.Prompt = accent
	in.SetStyles(st)
	// The real cursor would have to be placed by hand in every layout.
	in.SetVirtualCursor(true)
	in.Focus()
	return &in
}

type (
	// runMsg is what the run sent since the last one.
	runMsg struct {
		msgs   []agent.Msg
		closed bool
	}
	gitMsg    string
	tickMsg   struct{}
	openedMsg struct{ err error }
	// sessionMsg is another session, opened.
	sessionMsg struct {
		Opened
		err error
	}
	sessionsMsg struct {
		list []Stored
		err  error
	}
)

// Init implements tea.Model.
func (m *Model) Init() tea.Cmd { return tea.Batch(m.readGit(), loadFiles(m.ctx, m.opt.Session)) }

func (m *Model) readGit() tea.Cmd {
	if m.opt.Git == nil {
		return nil
	}
	return func() tea.Msg { return gitMsg(m.opt.Git()) }
}

// next waits for the run and takes along what else is there, so a fast stream
// is drawn in batches instead of once per piece.
func next(ch <-chan agent.Msg) tea.Cmd {
	return func() tea.Msg {
		var out runMsg
		m, ok := <-ch
		for ok {
			out.msgs = append(out.msgs, m)
			if len(out.msgs) == 256 {
				return out
			}
			select {
			case m, ok = <-ch:
			default:
				return out
			}
		}
		out.closed = true
		return out
	}
}

func tick() tea.Cmd {
	return tea.Tick(120*time.Millisecond, func(time.Time) tea.Msg { return tickMsg{} })
}

// Update implements tea.Model.
func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	model, cmd := m.update(msg)
	m.tellState()
	return model, cmd
}

// tellState derives the state after every message, so no path through the
// program can forget to report it.
func (m *Model) tellState() {
	state, waiting := Idle, ""
	if m.msgs != nil {
		state = Working
	}
	switch d := m.dialog.(type) {
	case *approval:
		state, waiting = Waiting, d.Question
	case *question:
		if !d.own {
			state, waiting = Waiting, d.title
		}
	}
	if m.opt.State != nil && (state != m.told || waiting != m.toldWaiting) {
		m.told, m.toldWaiting = state, waiting
		m.opt.State(state, waiting)
	}
}

func (m *Model) update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = max(msg.Width, 20), max(msg.Height, 8)
		return m, nil
	case tea.KeyPressMsg:
		return m, m.key(msg)
	case tea.PasteMsg:
		m.typed = m.opt.Now()
		if m.dialog != nil {
			if !m.guard.swallow(m.typed) {
				m.dialog.paste(msg.Content)
			}
			return m, nil
		}
		m.files.focused = false
		m.input.InsertString(msg.Content)
		m.offer.update(m.input.Value(), m.files.list)
		return m, nil
	case tea.MouseWheelMsg:
		n := 0
		switch msg.Button {
		case tea.MouseWheelUp:
			n = 3
		case tea.MouseWheelDown:
			n = -3
		}
		if left, pane := m.columns(); pane > 0 && msg.X >= left {
			if m.files.showing && msg.Y-headLines >= m.files.treeH {
				m.files.bodyTop -= n
			} else {
				m.files.move(-n)
			}
			return m, nil
		}
		m.stream.scroll(n)
		return m, nil
	case tea.MouseClickMsg:
		if msg.Button == tea.MouseLeft {
			return m, m.click(msg.X, msg.Y-headLines)
		}
		return m, nil
	case sessionMsg:
		m.switching = false
		if msg.err != nil {
			m.note(msg.err.Error(), true)
			return m, nil
		}
		return m, m.show(msg.Opened)
	case sessionsMsg:
		if msg.err != nil {
			m.note(msg.err.Error(), true)
		} else if m.dialog == nil && m.msgs == nil {
			m.pickSession(msg.list)
		}
		return m, nil
	case filesMsg:
		m.files.loaded(msg)
		if msg.err != nil {
			m.note("the files cannot be listed: "+msg.err.Error(), true)
		}
		return m, nil
	case fileMsg:
		m.files.arrived(msg)
		return m, nil
	case openedMsg:
		if msg.err != nil {
			m.note("cannot open the browser: "+msg.err.Error(), true)
		}
		return m, nil
	case runMsg:
		return m, m.take(msg)
	case gitMsg:
		m.git = string(msg)
		return m, nil
	case tickMsg:
		if m.msgs == nil {
			return m, nil
		}
		m.spin++
		return m, tick()
	}
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	return m, cmd
}

func (m *Model) key(k tea.KeyPressMsg) tea.Cmd {
	now := m.opt.Now()
	m.typed = now
	switch k.String() {
	case "ctrl+c":
		return m.interrupt()
	case "esc":
		if d, ok := m.dialog.(*question); ok && d.own {
			m.dialog = nil // the user's own list, not the run's question
			return nil
		}
		// What lies on top closes first; the run is stopped by the next one.
		if m.dialog == nil && len(m.offer.items) > 0 {
			m.offer.closed, m.offer.items = m.offer.word, nil
			return nil
		}
		if m.dialog == nil && m.files.focused {
			m.files.visible, m.files.focused = false, false
			return nil
		}
		m.abort()
		return nil
	case "ctrl+o":
		m.stream.expand()
		return nil
	}
	if m.dialog != nil {
		if m.guard.swallow(now) {
			return nil
		}
		d := m.dialog
		if d.key(k) {
			m.dialog = nil
		}
		cmd := m.picked
		m.picked = nil
		return cmd
	}
	if k.String() == "ctrl+b" {
		f := &m.files
		// Open, then to it, then away.
		f.visible, f.focused = !f.visible || !f.focused, !f.visible || !f.focused
		return loadFiles(m.ctx, m.opt.Session)
	}
	if m.files.focused {
		return m.paneKey(k)
	}
	if n := len(m.offer.items); n > 0 {
		switch k.String() {
		case "up":
			m.offer.cursor = (m.offer.cursor + n - 1) % n
			return nil
		case "down":
			m.offer.cursor = (m.offer.cursor + 1) % n
			return nil
		case "tab", "enter":
			m.accept()
			return nil
		}
	}
	switch k.String() {
	case "tab":
		m.files.focused = m.files.visible
		return nil
	case "enter":
		return m.submit()
	case "ctrl+d":
		if m.input.Value() == "" {
			return m.quit()
		}
	case "shift+tab":
		m.opt.Session.SetMode(nextMode(m.opt.Session.Mode()))
		return nil
	case "ctrl+l":
		m.pickLink()
		return nil
	case "pgup":
		m.stream.scroll(m.height / 2)
		return nil
	case "pgdown":
		m.stream.scroll(-m.height / 2)
		return nil
	}
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(k)
	m.offer.update(m.input.Value(), m.files.list)
	return cmd
}

// columns are the widths of the transcript and of the files pane. In a narrow
// window the pane takes the place of the transcript.
func (m *Model) columns() (left, pane int) {
	switch {
	case !m.files.visible:
		return m.width, 0
	case m.width < 110:
		return 0, m.width
	}
	left = m.width * 11 / 20
	return left, m.width - left - 1
}

func (m *Model) click(x, y int) tea.Cmd {
	left, pane := m.columns()
	if pane == 0 || x < left {
		m.stream.toggle(y)
		return nil
	}
	f := &m.files
	if i := f.top + y; y >= 0 && y < f.treeH && i < len(f.rows) && m.dialog == nil {
		f.cursor, f.focused = i, true
		if p := f.activate(); p != "" {
			return loadFile(m.opt.Session, p)
		}
	}
	return nil
}

// pickLink lists the addresses of the transcript. Which one opens is always
// chosen from its full text: the words of a link may say something else.
func (m *Model) pickLink() {
	links := m.stream.links(9)
	switch {
	case m.opt.Open == nil:
	case len(links) == 0:
		m.note("there is no link in this session yet", false)
	default:
		m.pick("Open in the browser", links, func(url string) tea.Cmd {
			return func() tea.Msg { return openedMsg{m.opt.Open(url)} }
		})
	}
}

// pick shows a list of the user's own asking, not of the run's.
func (m *Model) pick(title string, options []string, then func(string) tea.Cmd) {
	m.dialog = &question{
		own: true, title: title, steps: []step{{options: options}}, picked: map[int]bool{},
		finish: func(a []any) any { return a[0] },
		reply:  func(v any) { m.picked = then(v.(string)) },
	}
	m.guard = guard{armed: true}
}

// openSession leaves the session on the screen for a new one, or for the
// stored one with this id.
func (m *Model) openSession(id string) tea.Cmd {
	m.switching = true
	return func() tea.Msg {
		o, err := m.opt.OpenSession(id)
		return sessionMsg{o, err}
	}
}

func (m *Model) show(o Opened) tea.Cmd {
	m.opt.Opened = o
	m.stream, m.files, m.tokens, m.latency = stream{language: cmp.Or(o.Language, agent.JavaScript)}, newFiles(), agent.Tokens{}, 0
	m.stream.history(o.History)
	for _, n := range o.Notes {
		m.note(n, false)
	}
	return loadFiles(m.ctx, o.Session)
}

func (m *Model) pickSession(list []Stored) {
	if len(list) == 0 {
		m.note("there is no other session in this workspace", false)
		return
	}
	ids := map[string]string{}
	var labels []string
	for _, s := range list[:min(len(list), 9)] {
		label := s.Updated.Local().Format("2006-01-02 15:04") + "  " + strings.Join(strings.Fields(s.Opening), " ")
		for ids[label] != "" {
			label += " ·" // two alike must stay two
		}
		ids[label] = s.ID
		labels = append(labels, label)
	}
	m.pick("Go back to", labels, func(l string) tea.Cmd { return m.openSession(ids[l]) })
}

// nextMode leaves auto out: a mode that hardly asks is not one to land in by
// pressing a key once too often. /mode auto sets it.
func nextMode(m agent.Mode) agent.Mode {
	switch m {
	case agent.ModeAsk:
		return agent.ModeAutoEdit
	case agent.ModeAutoEdit:
		return agent.ModePlan
	}
	return agent.ModeAsk
}

// interrupt is ctrl+c: it clears what is written, else stops the run, else
// quits.
func (m *Model) interrupt() tea.Cmd {
	switch {
	case m.quitting:
		return tea.Quit // the second one does not wait for the run
	case m.dialog == nil && m.input.Value() != "":
		m.input.Reset()
	case m.msgs != nil:
		m.abort()
	default:
		return m.quit()
	}
	return nil
}

// quit ends a run first, so that its trace and its session are complete.
func (m *Model) quit() tea.Cmd {
	if m.msgs == nil {
		return tea.Quit
	}
	m.quitting = true
	m.abort()
	return nil
}

func (m *Model) abort() {
	if m.cancel != nil {
		m.cancel()
	}
	// The run no longer listens to the answer. A message that waited goes
	// back to the input: it was written for a run that is now cut short.
	m.dialog = nil
	m.unqueue()
}

func (m *Model) unqueue() {
	if m.queued != "" {
		m.input.SetValue(strings.TrimSpace(m.queued + "\n" + m.input.Value()))
		m.queued = ""
	}
}

var command = regexp.MustCompile(`^/([a-z]*)(?:\s+(.*))?$`)

func (m *Model) submit() tea.Cmd {
	text := strings.TrimSpace(m.input.Value())
	if text == "" || m.switching {
		return nil
	}
	if c := command.FindStringSubmatch(text); c != nil {
		m.input.Reset()
		return m.command(c[1], strings.TrimSpace(c[2]))
	}
	m.input.Reset()
	text = m.files.expand(text)
	if m.msgs != nil {
		m.queued = strings.TrimSpace(m.queued + "\n" + text)
		return nil
	}
	return m.send(text)
}

func (m *Model) send(text string) tea.Cmd {
	m.stream.add(&item{kind: kindUser, text: text})
	m.stream.up = 0
	ctx, cancel := context.WithCancel(m.ctx)
	msgs, err := m.opt.Session.Run(ctx, text)
	if err != nil {
		cancel()
		m.note(err.Error(), true)
		return nil
	}
	m.msgs, m.cancel, m.started = msgs, cancel, m.opt.Now()
	return tea.Batch(next(msgs), tick())
}

const help = `/mode ask|auto-edit|auto|plan   how much runs without asking (shift+tab)
/model NAME                     the model for the next message
/diff                           what the agent changed in this session
/undo                           take back the files of the last message that changed any
/new · /sessions                start afresh · go back to an earlier session
/quit                           leave (ctrl+d)
@name                           names a file in a message
enter send · shift+enter or ctrl+j new line · esc stop · pgup/pgdn scroll
ctrl+o show all, or click one entry · ctrl+l open a link
ctrl+b files: enter open · d changes or file · c only changed · @ name it in the message · tab back`

func (m *Model) command(name, arg string) tea.Cmd {
	if m.msgs != nil && (name == "new" || name == "sessions" || name == "undo") {
		m.note("a run is going; stop it with esc before /"+name, true)
		return nil
	}
	switch name {
	case "new":
		return m.openSession("")
	case "sessions":
		return func() tea.Msg {
			list, err := m.opt.Sessions()
			return sessionsMsg{list, err}
		}
	case "undo":
		paths, err := m.opt.Session.Undo()
		if err != nil {
			m.note(err.Error(), true)
		}
		if len(paths) > 0 {
			m.note("undone: "+strings.Join(paths, ", ")+". The model learns of it with your next message.", false)
		}
		return tea.Batch(m.readGit(), loadFiles(m.ctx, m.opt.Session))
	case "mode":
		mode, err := agent.ParseMode(arg)
		if err != nil {
			m.note(err.Error(), true)
			return nil
		}
		m.opt.Session.SetMode(mode)
	case "model":
		if arg == "" {
			r := m.opt.Session.Model()
			m.note("the model is "+r.Provider+":"+r.ID, false)
			return nil
		}
		r, err := m.opt.Resolve(arg)
		if err != nil {
			m.note(err.Error(), true)
			return nil
		}
		m.opt.Session.SetModel(r)
	case "diff":
		m.files.visible, m.files.focused = true, true
		m.files.show("", false)
		return loadFiles(m.ctx, m.opt.Session)
	case "help":
		m.note(help, false)
	case "quit", "exit":
		return m.quit()
	default:
		m.note(fmt.Sprintf("there is no /%s; /help lists the commands", name), true)
	}
	return nil
}

func (m *Model) note(s string, failed bool) {
	m.stream.add(&item{kind: kindNote, text: s, failed: failed})
}

// take works through what the run sent.
func (m *Model) take(r runMsg) tea.Cmd {
	wrote := false
	for _, msg := range r.msgs {
		switch msg := msg.(type) {
		case agent.Event:
			m.stream.event(msg.RunEvent)
			wrote = m.files.event(msg.RunEvent) || wrote
		case agent.Usage:
			m.count(msg)
		case agent.Approval:
			m.ask(&approval{Approval: msg})
		case agent.Question:
			m.ask(newQuestion(msg))
		case agent.Done:
			m.done(msg)
		}
	}
	if !r.closed {
		if wrote {
			return tea.Batch(next(m.msgs), loadFiles(m.ctx, m.opt.Session))
		}
		return next(m.msgs)
	}
	m.cancel()
	m.msgs, m.cancel, m.dialog = nil, nil, nil
	if m.quitting {
		return tea.Quit
	}
	cmds := []tea.Cmd{m.readGit(), loadFiles(m.ctx, m.opt.Session)}
	if m.queued != "" {
		text := m.queued
		m.queued = ""
		cmds = append(cmds, m.send(text))
	}
	return tea.Batch(cmds...)
}

func (m *Model) ask(d dialog) {
	m.dialog = d
	m.guard = guard{last: m.typed}
}

func (m *Model) count(u agent.Usage) {
	m.tokens.Calls += u.Calls
	m.tokens.In += u.In
	m.tokens.Cached += u.Cached
	m.tokens.Out += u.Out
	m.latency = u.Latency
}

func (m *Model) done(d agent.Done) {
	m.stream.drop()
	switch {
	case d.Err == nil:
	case errors.Is(d.Err, agent.ErrStopped):
		m.note("stopped", false)
		m.unqueue()
	case errors.Is(d.Err, agent.ErrMaxTokens):
		m.note(d.Err.Error()+"; send a message to go on", true)
		m.unqueue()
	case d.Result.Status == "max_iterations":
		m.note("out of steps before the task was done; send a message to go on", true)
	case strings.Contains(d.Err.Error(), context.Canceled.Error()):
		m.note("stopped", false)
	case m.stream.failed():
		// The loop reported the error as an event already.
	default:
		m.note(d.Err.Error(), true)
	}
	if note := d.UncheckedNote(); note != "" {
		m.note(note, false)
	}
}

// View implements tea.Model.
func (m *Model) View() tea.View {
	v := tea.NewView(strings.Join(m.screen(), "\n"))
	v.AltScreen = true
	// For the wheel. Selecting text then needs shift, or option on a Mac.
	v.MouseMode = tea.MouseModeCellMotion
	v.WindowTitle = "codeit " + m.opt.Title
	return v
}

// headLines are the lines above the transcript.
const headLines = 2

// screen is exactly height lines.
func (m *Model) screen() []string {
	var foot []string
	if m.dialog != nil {
		// The question gets most of the screen, not all: what led to it is
		// part of the decision.
		foot = m.dialog.view(m.width, max(m.height*2/3, 6))
	} else {
		m.input.SetWidth(m.width)
		foot = append(m.offer.view(m.width), strings.Split(m.input.View(), "\n")...)
		foot = append(foot, dim.Render(cut(m.hint(), m.width)))
	}
	rule := dim.Render(strings.Repeat("─", m.width))
	room := max(m.height-3-len(foot), 0)
	out := append([]string{m.status(), rule}, m.middle(room)...)
	out = append(append(out, rule), foot...)
	if len(out) > m.height {
		m.stream.shown = nil // cut off, so no line is where a click expects it
		out = append(out[:1:1], out[len(out)-m.height+1:]...)
	}
	return out
}

func (m *Model) middle(height int) []string {
	left, pane := m.columns()
	if pane == 0 {
		return m.stream.view(left, height)
	}
	right := m.files.view(pane, height)
	if left == 0 {
		return right
	}
	out := m.stream.view(left, height)
	for i := range out {
		gap := strings.Repeat(" ", max(left-lipgloss.Width(out[i]), 0))
		out[i] += gap + dim.Render("│") + right[i]
	}
	return out
}

var spinner = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

func (m *Model) hint() string {
	var parts []string
	switch {
	case m.quitting:
		parts = append(parts, "stopping …")
	case m.msgs != nil:
		parts = append(parts, fmt.Sprintf("%s %s · esc stop", spinner[m.spin%len(spinner)], m.opt.Now().Sub(m.started).Round(time.Second)))
	}
	if m.queued != "" {
		parts = append(parts, "next: "+m.queued)
	}
	if m.stream.up > 0 {
		parts = append(parts, fmt.Sprintf("↓ %d lines below", m.stream.up))
	}
	if m.files.focused {
		parts = append(parts, "↑↓ enter open · d changes · c only changed · @ name it · tab back · esc close")
	}
	if len(parts) == 0 {
		return "enter send · shift+tab mode · ctrl+b files · /help"
	}
	return strings.Join(parts, " · ")
}

// status is one line: what runs where on the left, what it costs on the
// right. In a narrow window everything gives way before the mode does, which
// says whether the next command will ask.
func (m *Model) status() string {
	left := []string{"codeit", string(m.opt.Session.Mode()), m.opt.Session.Model().ID}
	if m.git != "" {
		left = append(left, m.git)
	}
	left = append(left, m.opt.Title)
	right := []string{""}
	if m.tokens.Calls > 0 {
		brief := fmt.Sprintf("in %s out %s", short(m.tokens.In), short(m.tokens.Out))
		right = []string{
			fmt.Sprintf("in %s (%s cached) out %s · %.1fs", short(m.tokens.In), short(m.tokens.Cached), short(m.tokens.Out), m.latency.Seconds()),
			brief, "",
		}
	}
	for {
		l, r := strings.Join(left, " · "), right[0]
		gap := m.width - lipgloss.Width(l) - lipgloss.Width(r)
		switch {
		case gap > 0 || gap == 0 && r == "":
			return bold.Render(cut(l, m.width)) + strings.Repeat(" ", gap) + dim.Render(r)
		case len(right) > 1:
			right = right[1:]
		case len(left) > 2:
			left = left[:len(left)-1]
		default:
			return bold.Render(cut(l, m.width))
		}
	}
}

func short(n int) string {
	switch {
	case n < 1000:
		return fmt.Sprint(n)
	case n < 1_000_000:
		return fmt.Sprintf("%.1fk", float64(n)/1000)
	}
	return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
}

// firstArg is the first argument of a call from its clipped JSON list, when
// it is a plain string.
func firstArg(detail string) string {
	if list, ok := strings.CutPrefix(detail, `[["`); ok { // readFiles
		list, _, _ = strings.Cut(list, "]")
		return strings.ReplaceAll(strings.TrimSuffix(list, `"`), `","`, ", ")
	}
	s, ok := strings.CutPrefix(detail, `["`)
	if !ok {
		return ""
	}
	end := strings.IndexByte(s, '"')
	if end < 0 {
		return ""
	}
	return s[:end]
}
