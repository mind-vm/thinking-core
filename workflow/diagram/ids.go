package diagram

import (
	"strconv"
	"strings"
)

// idEscaper escapes only what the ID format itself uses: "%" first, then the
// separators "/" and ":". Everything else, umlauts and spaces included, is
// kept as written so an ID reads like the thing it names.
var idEscaper = strings.NewReplacer("%", "%25", "/", "%2F", ":", "%3A")

// nodeID is "<stage>/<kind>:<name>". The ID comes from the structure, never a
// line number: a comment, a blank line or a new step in another stage must not
// rename the nodes of a stage that did not change. A repeat of the same
// (stage, kind, name) gets "#2", "#3" in order of appearance.
func (b *builder) nodeID(kind, name string) string {
	base := idEscaper.Replace(b.stage) + "/" + kind + ":" + idEscaper.Replace(name)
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
