package tui

import (
	"fmt"
	"strings"
	"time"

	"charm.land/bubbles/v2/textarea"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/mind-vm/thinking-core/codeit/agent"
	"github.com/mind-vm/thinking-core/codeit/diff"
	"github.com/mind-vm/thinking-core/sandbox"
)

// dialog is a question the run waits for. It takes the place of the input
// and gets the keys first.
type dialog interface {
	// key handles a key and says whether the dialog is finished.
	key(tea.KeyPressMsg) (done bool)
	// paste takes pasted text.
	paste(string)
	// view draws the dialog in at most height lines.
	view(width, height int) []string
}

// settleTime is how long the keyboard must be quiet before a new dialog
// listens. It opens while the user may be typing a message, and the "y" of
// that message must not approve a command.
const settleTime = 500 * time.Millisecond

// guard swallows keys until the keyboard has been quiet once.
type guard struct {
	last  time.Time
	armed bool
}

func (g *guard) swallow(now time.Time) bool {
	if g.armed {
		return false
	}
	if now.Sub(g.last) >= settleTime {
		g.armed = true
		return false
	}
	g.last = now
	return true
}

// --- approval ---------------------------------------------------------------

type approval struct {
	agent.Approval
	// reason is open while the user writes what to do instead.
	reason *textarea.Model
	top    int
	lines  int
	room   int
}

func (d *approval) key(k tea.KeyPressMsg) bool {
	if d.reason != nil {
		switch k.String() {
		case "enter":
			d.Reply(agent.Answer{Reason: strings.TrimSpace(d.reason.Value())})
			return true
		case "ctrl+u":
			d.reason.Reset()
		default:
			*d.reason, _ = d.reason.Update(k)
		}
		return false
	}
	switch k.String() {
	case "y":
		d.Reply(agent.Answer{Allow: true})
		return true
	case "a":
		d.Reply(agent.Answer{Allow: true, Always: true})
		return true
	case "n":
		d.Reply(agent.Answer{})
		return true
	case "r":
		d.reason = newInput("what to do instead", 3)
	case "down", "j":
		d.top++
	case "up", "k":
		d.top--
	case "pgdown", "space":
		d.top += d.room
	case "pgup":
		d.top -= d.room
	}
	return false
}

func (d *approval) paste(s string) {
	if d.reason != nil {
		d.reason.InsertString(s)
	}
}

func (d *approval) view(width, height int) []string {
	head := prefix(wrap(d.Question, width-2, bold), warn.Render("? "), "  ")
	var foot []string
	if d.reason != nil {
		d.reason.SetWidth(width)
		foot = append(strings.Split(d.reason.View(), "\n"), dim.Render(cut("enter decline with this · esc stop the run", width)))
	} else {
		foot = []string{accent.Render(cut("y once · a always for this here · n no · r no, do this instead · esc stop the run", width))}
	}
	body := drawPreview(d.Preview, width)
	d.lines, d.room = len(body), max(height-len(head)-len(foot)-1, 1)
	d.top = max(min(d.top, d.lines-d.room), 0)
	if d.lines > d.room {
		shown := fmt.Sprintf("lines %d–%d of %d, ↑↓ to scroll", d.top+1, d.top+d.room, d.lines)
		body = append(body[d.top:d.top+d.room:d.top+d.room], dim.Render(cut(shown, width)))
	}
	return append(append(head, body...), foot...)
}

func drawPreview(p agent.Preview, width int) []string {
	var out []string
	put := func(style lipgloss.Style, first string, s string) {
		out = append(out, prefix(wrap(s, width-2-lipgloss.Width(first), style), "  "+first, "  "+strings.Repeat(" ", lipgloss.Width(first)))...)
	}
	plain := lipgloss.NewStyle()
	switch {
	case p.Path != "":
		title := p.Path
		if p.New {
			title += " (new file)"
		}
		put(plain, "", fmt.Sprintf("%s  +%d −%d", title, p.Added, p.Removed))
		for _, h := range p.Hunks {
			put(dim, "", h.Header())
			for _, l := range h.Lines {
				style := plain
				switch l.Op {
				case diff.Insert:
					style = good
				case diff.Delete:
					style = bad
				}
				put(style, style.Render(string(l.Op)), l.Text)
				if l.NoNewline {
					put(dim, "", `\ no newline at the end`)
				}
			}
		}
	case p.Argv != nil:
		put(plain, "$ ", p.Command())
		if p.Cwd != "" {
			put(dim, "in ", p.Cwd)
		}
		for _, e := range p.Env {
			put(warn, "with ", e)
		}
		if p.Input != "" {
			put(dim, "stdin ", p.Input)
		}
	case p.URL != "":
		put(plain, "", p.Method+" "+p.URL)
		if p.Body != "" {
			put(dim, "", p.Body)
		}
	case p.Args != "":
		put(plain, "", p.Args)
	}
	if p.Note != "" {
		put(warn, "", "("+p.Note+")")
	}
	return out
}

// --- ask() -------------------------------------------------------------------

// step is one thing to answer: options to pick from, or text when there are none.
type step struct {
	id      string
	title   string
	options []string
	multi   bool
	other   bool
	hint    string
}

const otherOption = "something else …"

type question struct {
	// own is a list the user opened, which esc closes.
	own    bool
	reply  func(any)
	title  string
	steps  []step
	finish func([]any) any

	at      int
	answers []any
	cursor  int
	picked  map[int]bool
	text    *textarea.Model
}

func newQuestion(q agent.Question) *question {
	d := &question{reply: q.Reply, title: q.Message}
	first := func(a []any) any { return a[0] }
	switch q.InputType {
	case "confirm":
		d.steps = []step{{options: []string{"yes", "no"}}}
		d.finish = func(a []any) any { return a[0] == "yes" }
	case "choice":
		d.steps, d.finish = []step{{options: q.Options}}, first
	case "questions":
		d.steps, d.finish = questionSteps(q.Questions), func(a []any) any {
			out := map[string]any{}
			for i, st := range d.steps {
				out[st.id] = a[i]
			}
			return out
		}
	default:
		d.steps, d.finish = []step{{hint: q.Placeholder}}, first
	}
	d.open()
	return d
}

func questionSteps(qs []sandbox.Question) []step {
	var out []step
	for _, q := range qs {
		st := step{id: q.ID, title: q.Question, multi: q.MultiSelect, other: q.AllowOther}
		for _, o := range q.Options {
			st.options = append(st.options, o.Label)
		}
		out = append(out, st)
	}
	return out
}

func (d *question) open() {
	d.cursor, d.picked, d.text = 0, map[int]bool{}, nil
	if len(d.steps[d.at].options) == 0 {
		d.text = newInput(d.steps[d.at].hint, 3)
	}
}

// rows are the options with the free one, if it is offered.
func (d *question) rows() []string {
	st := d.steps[d.at]
	if !st.other {
		return st.options
	}
	return append(st.options[:len(st.options):len(st.options)], otherOption)
}

func (d *question) answer(v any) bool {
	d.answers = append(d.answers, v)
	if d.at++; d.at < len(d.steps) {
		d.open()
		return false
	}
	d.reply(d.finish(d.answers))
	return true
}

func (d *question) key(k tea.KeyPressMsg) bool {
	st := d.steps[d.at]
	if d.text != nil {
		if k.String() != "enter" {
			*d.text, _ = d.text.Update(k)
			return false
		}
		s := strings.TrimSpace(d.text.Value())
		if s == "" {
			return false
		}
		if st.multi {
			return d.answer(append(d.choices(), s))
		}
		return d.answer(s)
	}
	rows := d.rows()
	pick := func(i int) bool {
		switch {
		case st.other && i == len(rows)-1:
			d.text = newInput(st.hint, 3)
			return false
		case st.multi:
			d.picked[i] = !d.picked[i]
			return false
		}
		return d.answer(rows[i])
	}
	switch s := k.String(); s {
	case "up", "k":
		d.cursor = (d.cursor + len(rows) - 1) % len(rows)
	case "down", "j", "tab":
		d.cursor = (d.cursor + 1) % len(rows)
	case "space":
		return pick(d.cursor)
	case "enter":
		if st.multi && !(st.other && d.cursor == len(rows)-1) {
			if c := d.choices(); len(c) > 0 {
				return d.answer(c)
			}
			return false
		}
		return pick(d.cursor)
	default:
		if len(s) == 1 && s[0] >= '1' && int(s[0]-'1') < len(rows) {
			d.cursor = int(s[0] - '1')
			return pick(d.cursor)
		}
	}
	return false
}

func (d *question) choices() []string {
	out := []string{}
	for i, o := range d.steps[d.at].options {
		if d.picked[i] {
			out = append(out, o)
		}
	}
	return out
}

func (d *question) paste(s string) {
	if d.text != nil {
		d.text.InsertString(s)
	}
}

func (d *question) view(width, height int) []string {
	st := d.steps[d.at]
	var out []string
	if d.title != "" {
		out = append(out, prefix(wrap(d.title, width-2, bold), warn.Render("? "), "  ")...)
	}
	if st.title != "" {
		out = append(out, prefix(wrap(st.title, width-2, lipgloss.NewStyle()), "  ", "  ")...)
	}
	stop := " · esc stop the run"
	if d.own {
		stop = " · esc close"
	}
	hint := "↑↓ enter" + stop
	if d.text != nil {
		d.text.SetWidth(width)
		out = append(out, strings.Split(d.text.View(), "\n")...)
		hint = "enter send" + stop
	} else {
		if st.multi {
			hint = "↑↓ space mark · enter done" + stop
		}
		for i, o := range d.rows() {
			mark := "  "
			if st.multi {
				mark = "[ ] "
				if d.picked[i] {
					mark = "[x] "
				}
			}
			style, lead := lipgloss.NewStyle(), "  "
			if i == d.cursor {
				style, lead = accent, accent.Render("› ")
			}
			out = append(out, lead+style.Render(cut(fmt.Sprintf("%s%d. %s", mark, i+1, o), width-2)))
		}
	}
	// The end is what is acted on, so a long question loses its beginning.
	if len(out) > height-1 {
		out = out[len(out)-(height-1):]
	}
	return append(out, dim.Render(cut(hint, width)))
}
