package diff

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"time"
)

func show(hs []Hunk) string {
	var b strings.Builder
	for _, h := range hs {
		b.WriteString(h.Header() + "\n")
		for _, l := range h.Lines {
			fmt.Fprintf(&b, "%c%s", l.Op, l.Text)
			if l.NoNewline {
				b.WriteString("⏎̸")
			}
			b.WriteString("\n")
		}
	}
	return b.String()
}

func TestTexts(t *testing.T) {
	for _, tc := range []struct{ name, old, new, want string }{
		{"equal", "a\nb\n", "a\nb\n", ""},
		{"both empty", "", "", ""},
		{"one line changed", "a\nb\nc\nd\ne\n", "a\nb\nX\nd\ne\n", "@@ -2,3 +2,3 @@\n b\n-c\n+X\n d\n"},
		{"a new file", "", "a\nb\n", "@@ -0,0 +1,2 @@\n+a\n+b\n"},
		{"emptied", "a\nb\n", "", "@@ -1,2 +0,0 @@\n-a\n-b\n"},
		{"inserted at the start", "a\nb\n", "X\na\nb\n", "@@ -1,1 +1,2 @@\n+X\n a\n"},
		{"appended", "a\nb\n", "a\nb\nX\n", "@@ -2,1 +2,2 @@\n b\n+X\n"},
		{"only the last newline", "a\nb", "a\nb\n", "@@ -1,2 +1,2 @@\n a\n-b⏎̸\n+b\n"},
		{"close changes share a hunk", "a\n1\nb\nc\n2\nd\n", "a\nX\nb\nc\nY\nd\n", "@@ -1,6 +1,6 @@\n a\n-1\n+X\n b\n c\n-2\n+Y\n d\n"},
		{"far changes do not", "1\na\nb\nc\nd\n2\n", "X\na\nb\nc\nd\nY\n", "@@ -1,2 +1,2 @@\n-1\n+X\n a\n@@ -5,2 +5,2 @@\n d\n-2\n+Y\n"},
		{"the shortest script", "a\nb\nc\na\nb\nb\na\n", "c\nb\na\nb\na\nc\n", ""},
	} {
		got := show(Texts(tc.old, tc.new, 1))
		if tc.name == "the shortest script" {
			// Myers' own example has five edits; which five is a tie.
			if a, r := Count(Texts(tc.old, tc.new, 1)); a+r != 5 {
				t.Errorf("%s: %d edits, want 5\n%s", tc.name, a+r, got)
			}
			continue
		}
		if got != tc.want {
			t.Errorf("%s:\n%s\nwant:\n%s", tc.name, got, tc.want)
		}
	}
}

// Whatever is shown must be the change: the old side of the diff is the old
// text and the new side the new one, also past the edit limit.
func TestTheDiffRebuildsBothTexts(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	random := func(n, words int) string {
		var b strings.Builder
		for range rng.Intn(n + 1) {
			fmt.Fprintf(&b, "%d\n", rng.Intn(words))
		}
		s := b.String()
		if rng.Intn(4) == 0 {
			s = strings.TrimSuffix(s, "\n")
		}
		return s
	}
	check := func(old, new string) {
		t.Helper()
		var a, b strings.Builder
		for _, h := range Texts(old, new, len(old)+len(new)) {
			for _, l := range h.Lines {
				end := "\n"
				if l.NoNewline {
					end = ""
				}
				if l.Op != Insert {
					a.WriteString(l.Text + end)
				}
				if l.Op != Delete {
					b.WriteString(l.Text + end)
				}
			}
		}
		if old != new && (a.String() != old || b.String() != new) {
			t.Fatalf("diff of %q and %q rebuilds %q and %q", old, new, a.String(), b.String())
		}
	}
	for range 3000 {
		check(random(12, 4), random(12, 4))
	}
	start := time.Now()
	check(random(1, 1)+strings.Repeat("a\nb\n", 20000), strings.Repeat("c\nd\n", 20000))
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("two unlike files took %s", d)
	}
}
