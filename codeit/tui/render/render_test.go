package render

import (
	"regexp"
	"strings"
	"testing"

	"charm.land/lipgloss/v2"
	xansi "github.com/charmbracelet/x/ansi"
)

func text(lines []string) string { return xansi.Strip(strings.Join(lines, "\n")) }

const doc = "# Title\n\nSome **bold** and `code`, a [link](https://x.example/a).\n\n- one\n- two\n  - deep\n\n1. first\n\n> quoted\n\n```go\nfunc A() int { return 1 } // why\n```\n\n| a | b |\n|---|---|\n| 1 | 2 |\n"

func TestMarkdown(t *testing.T) {
	got := text(Markdown(doc, 60))
	for _, want := range []string{"Title\n", "Some bold and code, a link", "https://x.example/a", "• one", "  • deep", "1. first", "│ quoted", "func A() int { return 1 } // why"} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %q:\n%s", want, got)
		}
	}
	for _, not := range []string{"**", "```", "# "} {
		if strings.Contains(got, not) {
			t.Errorf("still has %q:\n%s", not, got)
		}
	}
	if raw := strings.Join(Markdown(doc, 60), "\n"); !strings.Contains(raw, "\x1b]8;") || !strings.Contains(raw, "\x1b[36mfunc") {
		t.Errorf("no hyperlink or no highlighted keyword: %q", raw)
	}
}

func TestCode(t *testing.T) {
	src := "const a = \"x\"; // hi\nlog(a);"
	lines := Code(src, "javascript", 80)
	if text(lines) != src {
		t.Errorf("the text changed: %q", text(lines))
	}
	if !strings.Contains(lines[0], "\x1b[36mconst") || !strings.Contains(lines[0], "\x1b[32m\"x\"") {
		t.Errorf("not highlighted: %q", lines[0])
	}
	if got := Code(src, "no such language", 80); strings.Join(got, "\n") != src {
		t.Errorf("an unknown language: %q", got)
	}
	if got := Code("package a", "x/y.go", 80); !strings.Contains(got[0], "\x1b[36mpackage") {
		t.Errorf("by file name: %q", got)
	}
}

var sgr = regexp.MustCompile("\x1b\\[([0-9;:]*)m")

// Lines are shown on their own and at any width, and no source may write
// control sequences, also not by naming the character in Markdown.
func TestLinesFitStandAloneAndAreSafe(t *testing.T) {
	evil := "a \x1b[2J &#27;[2J &#x1b;]0;title&#7; &#155;2J [x](https://e.example/&#27;]0;t) `\x1b[1A`\n\n```js\nlet s = \"\x1b[2J" + strings.Repeat("w", 90) + "\n日本語日本語日本語\n```\n\n![i](/etc/passwd)\n"
	for _, width := range []int{1, 5, 18, 40, 100} {
		for name, lines := range map[string][]string{
			"doc": Markdown(doc, width), "evil": Markdown(evil, width),
			"code": Code(evil, "javascript", width), "comment": Code("/* "+strings.Repeat("long ", 40)+"*/", "javascript", width),
		} {
			for _, l := range lines {
				if w := lipgloss.Width(l); w > width && width > 1 {
					t.Errorf("%s at %d: %d wide: %q", name, width, w, l)
				}
				if rest := ours.ReplaceAllString(l, ""); strings.ContainsAny(rest, "\x1b\x07\u009b") {
					t.Errorf("%s at %d: a control character is left: %q", name, width, l)
				}
				if m := sgr.FindAllStringSubmatch(l, -1); len(m) > 0 && m[len(m)-1][1] != "" && m[len(m)-1][1] != "0" {
					t.Errorf("%s at %d: the style runs on after the line: %q", name, width, l)
				}
			}
		}
	}
}
