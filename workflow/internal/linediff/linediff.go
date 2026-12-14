// Package linediff renders the difference between two texts as a unified line
// diff. A person who publishes a workflow reads it, so it favours a stable,
// familiar shape over the shortest edit script.
package linediff

import (
	"fmt"
	"strings"
)

// maxCells bounds the table the middle of the two texts is compared in. A
// workflow's code is capped at a few hundred KB, and a table of its whole
// line count squared would be gigabytes; past the bound the changed middle is
// shown as removed and added whole, which is a worse diff but a true one.
const maxCells = 4_000_000

type op byte

const (
	keep op = ' '
	del  op = '-'
	add  op = '+'
)

type edit struct {
	op   op
	text string
}

// Unified returns the diff from a to b with context lines around each change,
// or "" when the texts are equal. Hunk headers carry the line numbers of both
// sides, as `diff -u` prints them.
func Unified(a, b string, context int) string {
	if a == b {
		return ""
	}
	if context < 0 {
		context = 0
	}
	edits := script(lines(a), lines(b))
	return render(edits, context)
}

func lines(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(s, "\n"), "\n")
}

func script(a, b []string) []edit {
	// Common ends first: most proposals change a few places, and trimming
	// keeps the table to the changed middle.
	pre := 0
	for pre < len(a) && pre < len(b) && a[pre] == b[pre] {
		pre++
	}
	suf := 0
	for suf < len(a)-pre && suf < len(b)-pre && a[len(a)-1-suf] == b[len(b)-1-suf] {
		suf++
	}
	out := make([]edit, 0, len(a)+len(b))
	for _, l := range a[:pre] {
		out = append(out, edit{keep, l})
	}
	out = append(out, middle(a[pre:len(a)-suf], b[pre:len(b)-suf])...)
	for _, l := range a[len(a)-suf:] {
		out = append(out, edit{keep, l})
	}
	return out
}

func middle(a, b []string) []edit {
	if len(a) == 0 || len(b) == 0 || len(a)*len(b) > maxCells {
		out := make([]edit, 0, len(a)+len(b))
		for _, l := range a {
			out = append(out, edit{del, l})
		}
		for _, l := range b {
			out = append(out, edit{add, l})
		}
		return out
	}
	// lcs[i][j] is the longest common subsequence of a[i:] and b[j:].
	w := len(b) + 1
	lcs := make([]int32, (len(a)+1)*w)
	for i := len(a) - 1; i >= 0; i-- {
		for j := len(b) - 1; j >= 0; j-- {
			if a[i] == b[j] {
				lcs[i*w+j] = lcs[(i+1)*w+j+1] + 1
			} else {
				lcs[i*w+j] = max(lcs[(i+1)*w+j], lcs[i*w+j+1])
			}
		}
	}
	var out []edit
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		switch {
		case a[i] == b[j]:
			out = append(out, edit{keep, a[i]})
			i++
			j++
		// Removals before additions at a tie, so a replaced line reads
		// "-old" then "+new".
		case lcs[(i+1)*w+j] >= lcs[i*w+j+1]:
			out = append(out, edit{del, a[i]})
			i++
		default:
			out = append(out, edit{add, b[j]})
			j++
		}
	}
	for ; i < len(a); i++ {
		out = append(out, edit{del, a[i]})
	}
	for ; j < len(b); j++ {
		out = append(out, edit{add, b[j]})
	}
	return out
}

func render(edits []edit, context int) string {
	// near[i] says edit i is within context lines of a change.
	near := make([]bool, len(edits))
	for i, e := range edits {
		if e.op == keep {
			continue
		}
		for k := max(0, i-context); k <= min(len(edits)-1, i+context); k++ {
			near[k] = true
		}
	}
	var sb strings.Builder
	aLine, bLine := 1, 1
	for i := 0; i < len(edits); {
		if !near[i] {
			if edits[i].op != add {
				aLine++
			}
			if edits[i].op != del {
				bLine++
			}
			i++
			continue
		}
		aStart, bStart := aLine, bLine
		var aN, bN int
		var body strings.Builder
		for ; i < len(edits) && near[i]; i++ {
			e := edits[i]
			body.WriteByte(byte(e.op))
			body.WriteString(e.text)
			body.WriteByte('\n')
			if e.op != add {
				aN++
				aLine++
			}
			if e.op != del {
				bN++
				bLine++
			}
		}
		fmt.Fprintf(&sb, "@@ -%s +%s @@\n", span(aStart, aN), span(bStart, bN))
		sb.WriteString(body.String())
	}
	return sb.String()
}

// span is a hunk side the way diff -u writes it: "start,count", or just the
// start for one line, and the line before for an empty side.
func span(start, n int) string {
	switch n {
	case 0:
		return fmt.Sprintf("%d,0", start-1)
	case 1:
		return fmt.Sprint(start)
	}
	return fmt.Sprintf("%d,%d", start, n)
}
