package diagram

type span struct{ from, to Pos } // [from, to)

func (s span) has(p Pos) bool { return !p.less(s.from) && p.less(s.to) }

// inner reports whether s is the tighter of two spans that both contain a
// point: spans from one tree nest, so the later start (or, at the same start,
// the earlier end) is the one inside the other.
func (s span) inner(o span) bool {
	if s.from != o.from {
		return o.from.less(s.from)
	}
	return s.to.less(o.to)
}

type anchor struct {
	at Pos
	id string
}

type codeSpan struct {
	span
	id string
}

// Locate maps the call sites of one gated call (innermost first, in author
// coordinates) to the node that call belongs to. The second result is false
// when no site lands anywhere the diagram knows.
//
// The order of the checks is the point. A site that is exactly a call the
// diagram drew as a step is that step. A site inside a function the script
// defined says nothing about where the step is (the function can be called
// from anywhere), so the next, outer site, the call of that function, decides.
// Anything else inside a drawn box belongs to that box.
func (g *Graph) Locate(sites []Pos) (string, bool) {
	for _, s := range sites {
		for _, a := range g.anchors {
			if a.at == s {
				return a.id, true
			}
		}
		if g.inOpaque(s) {
			continue
		}
		best := -1
		for i, c := range g.codes {
			if !c.has(s) {
				continue
			}
			if best < 0 || c.span.inner(g.codes[best].span) {
				best = i
			}
		}
		if best >= 0 {
			return g.codes[best].id, true
		}
	}
	return "", false
}

func (g *Graph) inOpaque(p Pos) bool {
	for _, o := range g.opaque {
		if o.has(p) {
			return true
		}
	}
	return false
}

// When says what a when() call decided: the branch (or approval, whose way
// out a folded when names) it belongs to, and the way out a true and a false
// value take. A handle is empty when the value names none (a switch's
// discriminant is no verdict).
type When struct{ Node, True, False string }

type when struct {
	at Pos
	When
}

// WhenAt maps the position of a when() call, the "(" of it in author
// coordinates as the runtime reports a call, to what it decided. It is exact,
// not a containment: a when() that the diagram does not draw as a branch (one
// in a loop's condition, or one that is no test) is not found.
func (g *Graph) WhenAt(p Pos) (When, bool) {
	for _, w := range g.whens {
		if w.at == p {
			return w.When, true
		}
	}
	return When{}, false
}
