package diagram

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
)

// escapeID escapes only what the ID format itself uses: "%" (the escape), the
// separators "/" and ":", and "#" (which starts the "#2" repeat suffix, so a
// label "x#2" must not read as the second "x"), plus control characters and
// the line separators, which would break a line-based reader. Everything
// else, umlauts and spaces included, is kept as written so an ID reads like
// the thing it names.
func escapeID(s string) string {
	var sb strings.Builder
	for _, r := range s {
		switch {
		case r == '%' || r == '/' || r == ':' || r == '#' || unicode.IsControl(r) || r == '\u2028' || r == '\u2029':
			for _, c := range []byte(string(r)) {
				fmt.Fprintf(&sb, "%%%02X", c)
			}
		default:
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

// nodeID is "<stage>/<kind>:<name>". The ID comes from the structure, never a
// line number: a comment, a blank line or a new step in another stage must not
// rename the nodes of a stage that did not change. A repeat of the same
// (stage, kind, name) gets "#2", "#3" in order of appearance.
func (b *builder) nodeID(kind, name string) string {
	base := escapeID(b.stage) + "/" + kind + ":" + escapeID(name)
	b.ids[base]++
	if n := b.ids[base]; n > 1 {
		return base + "#" + strconv.Itoa(n)
	}
	return base
}

// ordinal numbers nodes that have no name of their own (fork, join, wait, end,
// processing), per stage and kind, so inserting one in stage A cannot move the
// numbers in stage B.
func (b *builder) ordinal(kind string) string {
	k := b.stage + "\x00" + kind
	b.ords[k]++
	return strconv.Itoa(b.ords[k])
}

// edgeID names an edge by what it connects, so it survives any change that
// leaves both ends alone.
func edgeID(source, sourceHandle, target string) string {
	return source + "#" + sourceHandle + "->" + target
}
