package tui

import (
	"strings"

	"charm.land/lipgloss/v2"

	"github.com/mind-vm/thinking-core/codeit/visible"
)

// The sixteen terminal colours, so the user's own theme decides what they
// look like on a light or a dark background.
var (
	dim    = lipgloss.NewStyle().Faint(true)
	bold   = lipgloss.NewStyle().Bold(true)
	accent = lipgloss.NewStyle().Foreground(lipgloss.Color("6"))
	good   = lipgloss.NewStyle().Foreground(lipgloss.Color("2"))
	bad    = lipgloss.NewStyle().Foreground(lipgloss.Color("1"))
	warn   = lipgloss.NewStyle().Foreground(lipgloss.Color("3"))
)

// wrap makes s safe, breaks it to width and styles each line on its own:
// the transcript shows any slice of lines, and a style spanning several would
// be cut off from its start.
func wrap(s string, width int, style lipgloss.Style) []string {
	s = strings.ReplaceAll(visible.Text(s), "\t", "    ")
	lines := strings.Split(lipgloss.Wrap(s, max(width, 1), ""), "\n")
	for i, l := range lines {
		lines[i] = style.Render(l)
	}
	return lines
}

// prefix puts first before the first line and rest before the others.
func prefix(lines []string, first, rest string) []string {
	for i := range lines {
		if i == 0 {
			lines[i] = first + lines[i]
		} else {
			lines[i] = rest + lines[i]
		}
	}
	return lines
}

// cut shortens a single line to width.
func cut(s string, width int) string {
	// A tab has no width of its own and would be counted as none.
	s = strings.NewReplacer("\n", " ", "\t", " ").Replace(visible.Text(s))
	if lipgloss.Width(s) <= width {
		return s
	}
	r := []rune(s)
	for len(r) > 0 && lipgloss.Width(string(r)) > width-1 {
		r = r[:len(r)-1]
	}
	return string(r) + "…"
}
