// Package render turns Markdown and code into styled terminal lines.
//
// Every line it returns stands on its own: styles are closed at its end, so
// a caller may show any of them alone. Nothing of the source reaches the
// terminal as a control sequence.
package render

import (
	"io"
	"regexp"
	"strings"
	"sync"

	"charm.land/glamour/v2"
	"charm.land/glamour/v2/ansi"
	"charm.land/lipgloss/v2"
	"github.com/alecthomas/chroma/v2"
	"github.com/alecthomas/chroma/v2/formatters"
	"github.com/alecthomas/chroma/v2/lexers"
	"github.com/alecthomas/chroma/v2/styles"

	"github.com/mind-vm/thinking-core/codeit/visible"
)

// The sixteen terminal colours only: the user's theme already fits their
// background, and a palette of our own would fit half of them.
var (
	cyan    = lipgloss.NewStyle().Foreground(lipgloss.Color("6"))
	green   = lipgloss.NewStyle().Foreground(lipgloss.Color("2"))
	yellow  = lipgloss.NewStyle().Foreground(lipgloss.Color("3"))
	magenta = lipgloss.NewStyle().Foreground(lipgloss.Color("5"))
	faint   = lipgloss.NewStyle().Faint(true)
	plain   = lipgloss.NewStyle()
)

func styleOf(t chroma.TokenType) lipgloss.Style {
	switch {
	case t.InCategory(chroma.Comment):
		return faint
	case t == chroma.KeywordConstant, t.InSubCategory(chroma.LiteralNumber):
		return magenta
	case t.InCategory(chroma.Keyword), t == chroma.NameTag:
		return cyan
	case t.InSubCategory(chroma.LiteralString):
		return green
	case t == chroma.NameFunction, t == chroma.NameAttribute:
		return yellow
	}
	return plain
}

const formatterName = "codeit"

func init() {
	// glamour finds the formatter of its code blocks by name.
	formatters.Register(formatterName, chroma.FormatterFunc(func(w io.Writer, _ *chroma.Style, it chroma.Iterator) error {
		for t := it(); t != chroma.EOF; t = it() {
			st := styleOf(t.Type)
			for i, part := range strings.Split(t.Value, "\n") {
				if i > 0 {
					if _, err := io.WriteString(w, "\n"); err != nil {
						return err
					}
				}
				if part == "" {
					continue
				}
				if _, err := io.WriteString(w, st.Render(part)); err != nil {
					return err
				}
			}
		}
		return nil
	}))
}

// maxCode is past what a person reads coloured; a lexer's time grows with it.
const maxCode = 64 << 10

// Code highlights src and wraps it to width. lang is a language or a file
// name; one that is not known leaves the text plain.
func Code(src, lang string, width int) []string {
	src = safe(src)
	lexer := lexers.Get(lang)
	if lexer == nil {
		lexer = lexers.Match(lang)
	}
	if lexer != nil && len(src) <= maxCode {
		var b strings.Builder
		it, err := chroma.Coalesce(lexer).Tokenise(nil, src)
		if err == nil && formatters.Get(formatterName).Format(&b, styles.Fallback, it) == nil {
			out := strings.Split(lipgloss.Wrap(b.String(), max(width, 1), ""), "\n")
			// Lexers end what they read with a newline.
			if !strings.HasSuffix(src, "\n") && len(out) > 1 && lipgloss.Width(out[len(out)-1]) == 0 {
				out = out[:len(out)-1]
			}
			return out
		}
	}
	return strings.Split(lipgloss.Wrap(src, max(width, 1), ""), "\n")
}

var renderers struct {
	sync.Mutex
	width int
	r     *glamour.TermRenderer
}

// Markdown renders src for width. Text that cannot be rendered comes back as
// it is.
func Markdown(src string, width int) []string {
	width = max(width, 1)
	src = safe(src)
	out, err := markdown(src, width)
	if err != nil {
		return strings.Split(lipgloss.Wrap(src, width, ""), "\n")
	}
	// Markdown can name a character by number, &#27; among them, so what
	// comes out has to be made safe again, leaving only our own sequences.
	lines := strings.Split(lipgloss.Wrap(onlyStyles(out), width, ""), "\n")
	for len(lines) > 0 && blank(lines[0]) {
		lines = lines[1:]
	}
	for len(lines) > 0 && blank(lines[len(lines)-1]) {
		lines = lines[:len(lines)-1]
	}
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, " ")
	}
	return lines
}

func markdown(src string, width int) (string, error) {
	// Building a renderer costs more than using it, and the width rarely changes.
	renderers.Lock()
	defer renderers.Unlock()
	if renderers.r == nil || renderers.width != width {
		r, err := glamour.NewTermRenderer(
			glamour.WithStyles(theme()), glamour.WithWordWrap(width),
			glamour.WithChromaFormatter(formatterName), glamour.WithInlineTableLinks(true))
		if err != nil {
			return "", err
		}
		renderers.r, renderers.width = r, width
	}
	return renderers.r.Render(src)
}

func theme() ansi.StyleConfig {
	s := func(v string) *string { return &v }
	yes := true
	zero, one, two := uint(0), uint(1), uint(2)
	head := func(prefix string) ansi.StyleBlock {
		return ansi.StyleBlock{StylePrimitive: ansi.StylePrimitive{Prefix: prefix}}
	}
	return ansi.StyleConfig{
		Document:       ansi.StyleBlock{Margin: &zero},
		BlockQuote:     ansi.StyleBlock{StylePrimitive: ansi.StylePrimitive{Faint: &yes}, Indent: &one, IndentToken: s("│ ")},
		List:           ansi.StyleList{LevelIndent: 2},
		Heading:        ansi.StyleBlock{StylePrimitive: ansi.StylePrimitive{BlockSuffix: "\n", Color: s("6"), Bold: &yes}},
		H1:             head(""),
		H2:             head(""),
		H3:             head("▪ "),
		H4:             head("▫ "),
		H5:             head("▫ "),
		H6:             head("▫ "),
		Strikethrough:  ansi.StylePrimitive{CrossedOut: &yes},
		Emph:           ansi.StylePrimitive{Italic: &yes},
		Strong:         ansi.StylePrimitive{Bold: &yes},
		HorizontalRule: ansi.StylePrimitive{Faint: &yes, Format: "\n────────\n"},
		Item:           ansi.StylePrimitive{BlockPrefix: "• "},
		Enumeration:    ansi.StylePrimitive{BlockPrefix: ". "},
		Task:           ansi.StyleTask{Ticked: "[x] ", Unticked: "[ ] "},
		Link:           ansi.StylePrimitive{Color: s("4"), Underline: &yes},
		LinkText:       ansi.StylePrimitive{Bold: &yes},
		ImageText:      ansi.StylePrimitive{Format: "image: {{.text}}"},
		Code:           ansi.StyleBlock{StylePrimitive: ansi.StylePrimitive{Color: s("3")}},
		// Without a theme the code would not be highlighted; which one does
		// not matter, the formatter has its own colours.
		CodeBlock: ansi.StyleCodeBlock{StyleBlock: ansi.StyleBlock{Margin: &zero, Indent: &two}, Theme: "bw"},
		Table:     ansi.StyleTable{},
	}
}

func safe(s string) string {
	return strings.ReplaceAll(visible.Text(strings.ReplaceAll(s, "\r\n", "\n")), "\t", "    ")
}

// ours are the sequences a renderer writes: colours, and links.
var ours = regexp.MustCompile("\x1b\\[[0-9;:]*m|\x1b\\]8;[^\x00-\x1f\x7f]*(?:\x07|\x1b\\\\)")

func onlyStyles(s string) string {
	var b strings.Builder
	at := 0
	for _, m := range ours.FindAllStringIndex(s, -1) {
		b.WriteString(visible.Text(s[at:m[0]]))
		b.WriteString(s[m[0]:m[1]])
		at = m[1]
	}
	b.WriteString(visible.Text(s[at:]))
	return b.String()
}

func blank(l string) bool { return strings.TrimSpace(ours.ReplaceAllString(l, "")) == "" }
