// Package visible makes text safe to draw on a terminal.
package visible

import "strings"

// Text spells out control characters. A file or a model can hold escape
// sequences that move the cursor and paint over the change a person is about
// to approve; bidirectional marks reorder it.
func Text(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return r
		case r < 0x20:
			return 0x2400 + r // ␛ for ESC
		case r == 0x7f:
			return '␡'
		case r >= 0x80 && r < 0xa0,
			r >= 0x200b && r <= 0x200f, r >= 0x202a && r <= 0x202e, r >= 0x2060 && r <= 0x2069, r == 0xfeff:
			return '\uFFFD'
		}
		return r
	}, s)
}
