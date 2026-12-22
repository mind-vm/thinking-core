// Package diff compares two texts line by line, for showing a change to a
// person before it is made.
package diff

import (
	"fmt"
	"strings"
)

// Op says where a line belongs.
type Op byte

const (
	Same   Op = ' '
	Delete Op = '-'
	Insert Op = '+'
)

// Line is one line of a hunk, without its newline.
type Line struct {
	Op   Op
	Text string
	// NoNewline marks a last line that ends the file without a newline,
	// where that differs: adding only a newline is a change to show too.
	NoNewline bool
}

// Hunk is a run of changes with the lines around them. Starts count from 1;
// for a side without lines they name the line before, as in a unified diff.
type Hunk struct {
	OldStart, OldLines int
	NewStart, NewLines int
	Lines              []Line
}

// maxEdits bounds the search. Its cost grows with the square of the number of
// changed lines, and two texts this far apart are read as a replacement
// anyway: past it, everything between the common ends is deleted and inserted.
const maxEdits = 1500

// Texts returns the hunks that turn old into new, with context unchanged
// lines around each change. Equal texts have none.
func Texts(old, new string, context int) []Hunk {
	return group(lines(old, new), max(context, 0))
}

// Count is how many lines the hunks insert and delete.
func Count(hunks []Hunk) (added, removed int) {
	for _, h := range hunks {
		for _, l := range h.Lines {
			switch l.Op {
			case Insert:
				added++
			case Delete:
				removed++
			}
		}
	}
	return added, removed
}

// Header is the hunk's @@ line.
func (h Hunk) Header() string {
	return fmt.Sprintf("@@ -%d,%d +%d,%d @@", h.OldStart, h.OldLines, h.NewStart, h.NewLines)
}

// split cuts s into lines that keep their newline, so that a missing one at
// the end makes the last line differ.
func split(s string) []string {
	if s == "" {
		return nil
	}
	out := strings.SplitAfter(s, "\n")
	if out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	return out
}

func lines(old, new string) []Line {
	a, b := split(old), split(new)
	pre := 0
	for pre < len(a) && pre < len(b) && a[pre] == b[pre] {
		pre++
	}
	post := 0
	for post < len(a)-pre && post < len(b)-pre && a[len(a)-1-post] == b[len(b)-1-post] {
		post++
	}
	out := make([]Line, 0, len(a)+len(b))
	add := func(op Op, ls []string) {
		for _, l := range ls {
			text, ok := strings.CutSuffix(l, "\n")
			out = append(out, Line{Op: op, Text: text, NoNewline: !ok})
		}
	}
	add(Same, a[:pre])
	middle(a[pre:len(a)-post], b[pre:len(b)-post], add)
	add(Same, a[len(a)-post:])
	return out
}

// middle is Myers' O(ND) algorithm: the shortest edit script, found by going
// as far as possible with each number of edits.
func middle(a, b []string, add func(Op, []string)) {
	if len(a) == 0 || len(b) == 0 {
		add(Delete, a)
		add(Insert, b)
		return
	}
	limit := min(len(a)+len(b), maxEdits)
	// far[k+limit+1] is how far into a the best path on diagonal k reaches;
	// trail[d] is far before step d.
	far := make([]int, 2*limit+3)
	var trail [][]int
	steps := -1
search:
	for d := 0; d <= limit; d++ {
		// Only the diagonals step d can read.
		lo, hi := limit+1-d-1, limit+1+d+1
		trail = append(trail, append([]int(nil), far[lo:hi+1]...))
		for k := -d; k <= d; k += 2 {
			i := k + limit + 1
			x := far[i-1] + 1
			if k == -d || (k != d && far[i-1] < far[i+1]) {
				x = far[i+1]
			}
			y := x - k
			for x < len(a) && y < len(b) && a[x] == b[y] {
				x, y = x+1, y+1
			}
			far[i] = x
			if x >= len(a) && y >= len(b) {
				steps = d
				break search
			}
		}
	}
	if steps < 0 {
		add(Delete, a)
		add(Insert, b)
		return
	}

	type edit struct {
		op   Op
		text []string
	}
	var back []edit
	x, y := len(a), len(b)
	for d := steps; d >= 0; d-- {
		at := func(k int) int { return trail[d][k+d+1] }
		k := x - y
		prev := k - 1
		if k == -d || (k != d && at(k-1) < at(k+1)) {
			prev = k + 1
		}
		px := at(prev)
		py := px - prev
		if d == 0 {
			px, py = 0, 0
		}
		for x > px && y > py {
			x, y = x-1, y-1
			back = append(back, edit{Same, a[x : x+1]})
		}
		if d == 0 {
			break
		}
		if x == px {
			y--
			back = append(back, edit{Insert, b[y : y+1]})
		} else {
			x--
			back = append(back, edit{Delete, a[x : x+1]})
		}
	}
	for i := len(back) - 1; i >= 0; i-- {
		add(back[i].op, back[i].text)
	}
}

// group cuts the lines into hunks. Changes whose context would touch share one.
func group(all []Line, context int) []Hunk {
	var out []Hunk
	oldAt, newAt := make([]int, len(all)+1), make([]int, len(all)+1)
	for i, l := range all {
		oldAt[i+1], newAt[i+1] = oldAt[i], newAt[i]
		if l.Op != Insert {
			oldAt[i+1]++
		}
		if l.Op != Delete {
			newAt[i+1]++
		}
	}
	for i := 0; i < len(all); {
		if all[i].Op == Same {
			i++
			continue
		}
		from, last := max(i-context, 0), i
		for j := i; j < len(all) && j-last <= 2*context+1; j++ {
			if all[j].Op != Same {
				last = j
			}
		}
		to := min(last+context+1, len(all))
		h := Hunk{
			OldStart: oldAt[from] + 1, OldLines: oldAt[to] - oldAt[from],
			NewStart: newAt[from] + 1, NewLines: newAt[to] - newAt[from],
			Lines: all[from:to:to],
		}
		if h.OldLines == 0 {
			h.OldStart--
		}
		if h.NewLines == 0 {
			h.NewStart--
		}
		out = append(out, h)
		i = to
	}
	return out
}
