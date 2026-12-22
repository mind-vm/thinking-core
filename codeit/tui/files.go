package tui

import (
	"context"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/codeit/agent"
	"github.com/mind-vm/thinking-core/codeit/tui/render"
)

// files is the pane with the workspace's tree and, below it, one file or the
// session's changes.
type files struct {
	visible, focused bool

	list    []string
	known   map[string]bool
	changed map[string]agent.Preview
	read    map[string]bool
	open    map[string]bool // directories
	only    bool            // only changed files

	rows   []row
	cursor int
	top    int
	treeH  int

	// What the lower part shows: a file, or all changes when path is empty.
	showing  bool
	path     string
	text     string
	problem  string
	asDiff   bool
	bodyTop  int
	bodyH    int
	lines    []string // drawn for width; nil when stale
	drawnFor int
}

type row struct {
	path  string // with a trailing slash for a directory
	depth int
}

func (r row) dir() bool { return strings.HasSuffix(r.path, "/") }

type (
	filesMsg struct {
		list    []string
		changes []agent.Preview
		err     error
	}
	fileMsg struct {
		path, text string
		err        error
	}
)

var (
	quoted    = regexp.MustCompile(`"([^"\\]+)"`)
	lineRange = regexp.MustCompile(`:\d+(-\d+)?$`)
)

func newFiles() files {
	return files{known: map[string]bool{}, changed: map[string]agent.Preview{}, read: map[string]bool{}, open: map[string]bool{}}
}

// loadFiles reads the disk, so it runs off the main loop.
func loadFiles(ctx context.Context, s Session) tea.Cmd {
	return func() tea.Msg {
		list, err := s.Files(ctx)
		return filesMsg{list: list, changes: s.Changes(), err: err}
	}
}

func loadFile(s Session, p string) tea.Cmd {
	return func() tea.Msg {
		text, err := s.ReadFile(p)
		return fileMsg{path: p, text: text, err: err}
	}
}

func (f *files) loaded(m filesMsg) {
	f.list, f.known, f.changed = m.list, map[string]bool{}, map[string]agent.Preview{}
	for _, p := range m.list {
		f.known[p] = true
	}
	for _, c := range m.changes {
		f.changed[c.Path] = c
	}
	if f.showing && (f.path == "" || f.asDiff) {
		f.lines = nil
	}
	f.build()
}

// event notes what the agent looked at.
func (f *files) event(e agentloop.RunEvent) (wrote bool) {
	if e.Type != "sandbox_event" || e.Args["kind"] != "call" {
		return false
	}
	p, _ := e.Args["payload"].(map[string]any)
	if failure, _ := p["error"].(string); failure != "" {
		return false
	}
	switch p["name"] {
	case "readFiles":
		// The names carry line ranges, and a long list is clipped: what is
		// missing from it stays unmarked.
		detail, _ := e.Args["detail"].(string)
		for _, m := range quoted.FindAllStringSubmatch(detail, -1) {
			f.read[path.Clean(lineRange.ReplaceAllString(m[1], ""))] = true
		}
	case "readFile":
		detail, _ := e.Args["detail"].(string)
		if a := firstArg(detail); a != "" {
			f.read[path.Clean(a)] = true
		}
	case "writeFile", "editFile":
		return true
	}
	return false
}

// build lists the rows of the open directories, keeping the cursor on what it
// was on.
func (f *files) build() {
	at := ""
	if f.cursor < len(f.rows) {
		at = f.rows[f.cursor].path
	}
	f.rows = f.rows[:0]
	put := map[string]bool{}
	list := f.list
	if f.only {
		list = nil
		for p := range f.changed { // a deleted file is in no listing
			list = append(list, p)
		}
		slices.Sort(list)
	}
	for _, p := range list {
		depth, from, shown := 0, 0, true
		for shown {
			i := strings.IndexByte(p[from:], '/')
			if i < 0 {
				f.rows = append(f.rows, row{p, depth})
				break
			}
			from += i + 1
			dir := p[:from]
			if !put[dir] {
				put[dir] = true
				f.rows = append(f.rows, row{dir, depth})
			}
			shown = f.only || f.open[dir]
			depth++
		}
	}
	f.cursor = max(slices.IndexFunc(f.rows, func(r row) bool { return r.path == at }), 0)
}

func (f *files) changedBelow(dir string) bool {
	for p := range f.changed {
		if strings.HasPrefix(p, dir) {
			return true
		}
	}
	return false
}

func (f *files) current() (row, bool) {
	if f.cursor >= len(f.rows) {
		return row{}, false
	}
	return f.rows[f.cursor], true
}

// activate opens what the cursor is on; it returns the file to load.
func (f *files) activate() string {
	r, ok := f.current()
	switch {
	case !ok:
		return ""
	case r.dir():
		f.open[r.path] = !f.open[r.path]
		f.build()
		return ""
	}
	_, changed := f.changed[r.path]
	f.show(r.path, changed)
	return r.path
}

// show prepares the lower part; the text of a file arrives later.
func (f *files) show(p string, asDiff bool) {
	f.showing, f.path, f.asDiff = true, p, asDiff
	f.text, f.problem, f.bodyTop, f.lines = "", "", 0, nil
}

func (f *files) arrived(m fileMsg) {
	if m.path != f.path {
		return // another file was opened meanwhile
	}
	f.text, f.problem, f.lines = m.text, "", nil
	if m.err != nil {
		f.problem = m.err.Error()
	}
}

func (f *files) move(n int) { f.cursor = max(min(f.cursor+n, len(f.rows)-1), 0) }

// parent goes to the directory the cursor is in, closing it when it is there.
func (f *files) parent() {
	r, ok := f.current()
	if !ok {
		return
	}
	if r.dir() && f.open[r.path] {
		f.open[r.path] = false
		f.build()
		return
	}
	dir := path.Dir(strings.TrimSuffix(r.path, "/")) + "/"
	if i := slices.IndexFunc(f.rows, func(r row) bool { return r.path == dir }); i >= 0 {
		f.cursor = i
	}
}

func (f *files) view(width, height int) []string {
	f.treeH, f.bodyH = height, 0
	if f.showing {
		f.treeH = max(height*2/5, 2)
		f.bodyH = max(height-f.treeH-1, 0)
	}
	f.top = max(min(f.top, f.cursor), f.cursor-f.treeH+1, 0)
	var out []string
	for i := f.top; i < min(f.top+f.treeH, len(f.rows)); i++ {
		out = append(out, f.drawRow(f.rows[i], i == f.cursor, width))
	}
	if len(f.rows) == 0 {
		empty := "no files"
		if f.only {
			empty = "the agent has changed nothing yet"
		}
		out = append(out, dim.Render(cut(empty, width)))
	}
	for len(out) < f.treeH {
		out = append(out, "")
	}
	if !f.showing {
		return out[:height]
	}
	if f.lines == nil || f.drawnFor != width {
		f.lines, f.drawnFor = f.draw(width), width
	}
	f.bodyTop = max(min(f.bodyTop, len(f.lines)-f.bodyH), 0)
	title := f.path
	switch {
	case title == "":
		title = "all changes"
	case f.asDiff:
		title += " · changes (d: file)"
	case f.changed[f.path].Path != "":
		title += " (d: changes)"
	}
	if len(f.lines) > f.bodyH {
		title += fmt.Sprintf(" · %d/%d", min(f.bodyTop+f.bodyH, len(f.lines)), len(f.lines))
	}
	title = cut("── "+title+" ", width)
	out = append(out, dim.Render(title+strings.Repeat("─", max(width-lipgloss.Width(title), 0))))
	out = append(out, f.lines[f.bodyTop:min(f.bodyTop+f.bodyH, len(f.lines))]...)
	for len(out) < height {
		out = append(out, "")
	}
	return out[:height]
}

func (f *files) drawRow(r row, here bool, width int) string {
	name := path.Base(strings.TrimSuffix(r.path, "/"))
	mark, style := " ", lipgloss.NewStyle()
	switch {
	case r.dir():
		name += "/"
		mark = "▸"
		if f.only || f.open[r.path] {
			mark = "▾"
		}
		if f.changedBelow(r.path) {
			style = warn
		}
	case f.changed[r.path].Path != "":
		c := f.changed[r.path]
		mark, style = "✎", warn
		name += fmt.Sprintf("  +%d −%d", c.Added, c.Removed)
	case f.read[r.path]:
		mark, style = "·", accent
	}
	line := cut(strings.Repeat("  ", min(r.depth, 8))+mark+" "+name, width)
	if here && f.focused {
		return style.Reverse(true).Render(line)
	}
	return style.Render(line)
}

func (f *files) draw(width int) []string {
	switch {
	case f.path == "":
		var out []string
		for _, p := range f.sortedChanges() {
			out = append(append(out, drawPreview(p, width)...), "")
		}
		if out == nil {
			out = []string{dim.Render(cut("the agent has changed nothing yet", width))}
		}
		return out
	case f.asDiff:
		if c, ok := f.changed[f.path]; ok {
			return drawPreview(c, width)
		}
		return []string{dim.Render(cut("no changes", width))}
	case f.problem != "":
		return wrap(f.problem, width, warn)
	}
	switch strings.ToLower(path.Ext(f.path)) {
	case ".md", ".markdown":
		return render.Markdown(f.text, width)
	}
	return render.Code(f.text, path.Base(f.path), width)
}

func (f *files) sortedChanges() []agent.Preview {
	var out []agent.Preview
	for _, c := range f.changed {
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b agent.Preview) int { return strings.Compare(a.Path, b.Path) })
	return out
}

// paneKey handles a key while the pane has the focus.
func (m *Model) paneKey(k tea.KeyPressMsg) tea.Cmd {
	f := &m.files
	load := func(p string) tea.Cmd {
		if p == "" {
			return nil
		}
		return loadFile(m.opt.Session, p)
	}
	switch k.String() {
	case "up", "k":
		f.move(-1)
	case "down", "j":
		f.move(1)
	case "enter", "right", "l", "space":
		return load(f.activate())
	case "left", "h":
		f.parent()
	case "pgdown":
		f.bodyTop += max(f.bodyH-1, 1)
	case "pgup":
		f.bodyTop -= max(f.bodyH-1, 1)
	case "c":
		f.only = !f.only
		f.build()
	case "d":
		if f.showing && f.path != "" {
			p := f.path
			f.show(p, !f.asDiff)
			return load(p)
		}
	case "@":
		if r, ok := f.current(); ok && !r.dir() {
			if v := m.input.Value(); v != "" && !strings.HasSuffix(v, " ") && !strings.HasSuffix(v, "\n") {
				m.input.InsertString(" ")
			}
			m.input.InsertString("@" + r.path + " ")
			f.focused = false
		}
	case "tab":
		f.focused = false
	}
	return nil
}

// --- @file ----------------------------------------------------------------

// completion offers files for the @word at the end of the input.
type completion struct {
	word   string
	items  []string
	cursor int
	// closed is the word esc was pressed on; it stays closed until it changes.
	closed string
}

const maxOffers = 6

func (c *completion) update(value string, list []string) {
	word := atWord(value)
	if word == c.word && c.items != nil {
		return
	}
	c.word, c.items, c.cursor = word, nil, 0
	if word == "" || word == c.closed {
		return
	}
	c.closed = ""
	c.items = match(list, word[1:], maxOffers)
}

// atWord is the last word when it starts with @, which an address
// (me@example.org) does not.
func atWord(value string) string {
	w := value[strings.LastIndexAny(value, " \n\t")+1:]
	if !strings.HasPrefix(w, "@") {
		return ""
	}
	return w
}

// match ranks: the name starts with it, the name has it, the path has it, the
// path has its letters in order. The shorter path wins a tie.
func match(list []string, want string, limit int) []string {
	want = strings.ToLower(want)
	type hit struct {
		path string
		rank int
	}
	var hits []hit
	for _, p := range list {
		low := strings.ToLower(p)
		base := low[strings.LastIndexByte(low, '/')+1:]
		switch {
		case strings.HasPrefix(base, want):
			hits = append(hits, hit{p, 0})
		case strings.Contains(base, want):
			hits = append(hits, hit{p, 1})
		case strings.Contains(low, want):
			hits = append(hits, hit{p, 2})
		case inOrder(low, want):
			hits = append(hits, hit{p, 3})
		}
	}
	slices.SortStableFunc(hits, func(a, b hit) int {
		if a.rank != b.rank {
			return a.rank - b.rank
		}
		return len(a.path) - len(b.path)
	})
	var out []string
	for _, h := range hits[:min(len(hits), limit)] {
		out = append(out, h.path)
	}
	return out
}

func inOrder(s, want string) bool {
	for _, r := range want {
		i := strings.IndexRune(s, r)
		if i < 0 {
			return false
		}
		s = s[i+len(string(r)):]
	}
	return true
}

func (c *completion) view(width int) []string {
	var out []string
	for i, p := range c.items {
		if i == c.cursor {
			out = append(out, accent.Render(cut("› "+p, width)))
		} else {
			out = append(out, dim.Render(cut("  "+p, width)))
		}
	}
	return out
}

// accept puts the chosen path in place of the word.
func (m *Model) accept() {
	v := strings.TrimSuffix(m.input.Value(), m.offer.word)
	m.input.SetValue(v + "@" + m.offer.items[m.offer.cursor] + " ")
	m.offer = completion{}
}

// expand turns @path into `path` for the files there are. The content is not
// attached: the model reads what it needs itself, and has to before it may
// change the file, so an attached copy would only be sent twice.
func (f *files) expand(text string) string {
	if !strings.Contains(text, "@") {
		return text
	}
	var hits []string
	for _, p := range f.list {
		if strings.Contains(text, "@"+p) {
			hits = append(hits, p)
		}
	}
	// The longest first, or @a.go would eat into @a.go.txt.
	slices.SortFunc(hits, func(a, b string) int { return len(b) - len(a) })
	for _, p := range hits {
		text = strings.ReplaceAll(text, "@"+p, "`"+p+"`")
	}
	return text
}
