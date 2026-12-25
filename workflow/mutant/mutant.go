// Package mutant makes the counter-tests of a workflow (Gegenproben): copies
// of its code with one decision deliberately wrong. A scenario set that cannot
// tell a copy from the original does not test that decision. It is pure text
// in, text out; running the copies is the engine's job.
//
// The copies are cut from the original by the span of the node in the AST
// scriptcheck.ParseWorkflow returns, the parser the diagram and the code
// check use, so what is changed is always a call or an operator the diagram
// shows, never a lookalike inside a string or a comment.
package mutant

import (
	"fmt"
	"reflect"
	"sort"
	"strings"

	"github.com/mind-vm/goja/ast"
	"github.com/mind-vm/goja/token"

	"github.com/mind-vm/thinking-core/workflow/scriptcheck"
)

// The operators. Their order is the order Cap serves them round-robin.
const (
	WhenNegate  = "when-negate"
	Boundary    = "boundary"
	ApproveTrue = "approve-true"
	DropEffect  = "drop-effect"
	DropEdit    = "drop-edit"
)

var kinds = []string{WhenNegate, Boundary, ApproveTrue, DropEffect, DropEdit}

// Mutant is the code with one change.
type Mutant struct {
	ID    string `json:"id"`
	Kind  string `json:"kind"`
	Label string `json:"label"`
	Line  int    `json:"line"`
	Code  string `json:"-"`
}

// Edit is one deliberate mistake: a stretch of the author's code and what
// replaces it. A language other than JavaScript finds its own and passes them
// to Apply; the constructors keep the labels, which people read in a review,
// the same in every language.
type Edit struct {
	kind       string
	label      string
	start, end int // byte span in the author's code that is replaced
	with       string
}

// Negate replaces the condition of the when() called label by its opposite.
func Negate(label string, start, end int, with string) Edit {
	return Edit{WhenNegate, fmt.Sprintf("Bedingung von '%s' umgekehrt", label), start, end, with}
}

// Shift replaces the comparison operator at start by its neighbour, inside the
// when() called label. ok is false for an operator that has none.
func Shift(label, operator string, start int) (e Edit, ok bool) {
	to, ok := map[string]string{">": ">=", ">=": ">", "<": "<=", "<=": "<"}[operator]
	return Edit{Boundary, fmt.Sprintf("Grenze von '%s' (%s statt %s)", label, operator, to), start, start + len(operator), to}, ok
}

// Approve replaces an approval by its yes.
func Approve(role string, start, end int, with string) Edit {
	return Edit{ApproveTrue, fmt.Sprintf("Freigabe '%s' wird immer erteilt", role), start, end, with}
}

// Unedit replaces a review by one whose result holds the draft again instead
// of what the person changed.
func Unedit(role string, start, end int, with string) Edit {
	return Edit{DropEdit, fmt.Sprintf("Änderung bei der Freigabe '%s' geht verloren", role), start, end, with}
}

// Drop replaces the call of an effect by nothing. name is what the engine
// calls the effect.
func Drop(name string, start, end int, with string) Edit {
	return Edit{DropEffect, fmt.Sprintf("Aufruf von %s entfällt", name), start, end, with}
}

// Generate returns every mutant of code, ordered by position, so two calls
// give the same list and a mutant keeps its ID between a check and its
// retry. effects are the names of the host's Effects: calling one is the one
// thing a workflow does to the outside world that the script itself cannot
// observe. A script that does not parse has no mutants; refusing it is the
// definition check's business.
func Generate(code string, effects []string) []Mutant {
	prog, body, err := scriptcheck.ParseWorkflow(code)
	if err != nil {
		return nil
	}
	isEffect := make(map[string]bool, len(effects))
	for _, e := range effects {
		isEffect[e] = true
	}
	var edits []Edit
	walk(reflect.ValueOf(body), func(n ast.Node) {
		call, ok := n.(*ast.CallExpression)
		if !ok {
			return
		}
		id, ok := call.Callee.(*ast.Identifier)
		if !ok {
			return
		}
		start := scriptcheck.CodeOffset(prog, call.Idx0())
		end := scriptcheck.CodeOffset(prog, scriptcheck.NodeEnd(prog, call))
		if start < 0 || end > len(code) || start >= end {
			return
		}
		switch name := string(id.Name); {
		case name == "when" && len(call.ArgumentList) == 2:
			label := literal(call.ArgumentList[0])
			cond := call.ArgumentList[1]
			cs, ce := scriptcheck.CodeOffset(prog, cond.Idx0()), scriptcheck.CodeOffset(prog, scriptcheck.NodeEnd(prog, cond))
			if cs < 0 || ce > len(code) || cs >= ce {
				return
			}
			edits = append(edits, Negate(label, cs, ce, "!("+code[cs:ce]+")"))
			walk(reflect.ValueOf(cond), func(m ast.Node) {
				b, ok := m.(*ast.BinaryExpression)
				if !ok {
					return
				}
				from := comparison(b.Operator)
				if from == "" {
					return
				}
				ls, rs := scriptcheck.CodeOffset(prog, scriptcheck.NodeEnd(prog, b.Left)), scriptcheck.CodeOffset(prog, b.Right.Idx0())
				if ls < 0 || rs > len(code) || ls > rs {
					return
				}
				i := strings.Index(code[ls:rs], from)
				if i < 0 {
					return
				}
				e, _ := Shift(label, from, ls+i)
				edits = append(edits, e)
			})
		case name == "approve":
			edits = append(edits, Approve(literal(first(call)), start, end, "true"))
		case name == "review" && len(call.ArgumentList) >= 2:
			arg := call.ArgumentList[1]
			as, ae := scriptcheck.CodeOffset(prog, arg.Idx0()), scriptcheck.CodeOffset(prog, scriptcheck.NodeEnd(prog, arg))
			if as < 0 || ae > len(code) || as >= ae {
				return
			}
			role, data := literal(first(call)), code[as:ae]
			edits = append(edits, Approve(role, start, end,
				"({ approved: true, data: ("+data+"), edited: [], expired: false, withdrawn: false, reason: \"\" })"))
			if len(call.ArgumentList) > 2 && opensFields(call.ArgumentList[2]) {
				// What a script gets wrong with a review is to go on with its
				// own draft: the person's correction is lost and nothing fails.
				edits = append(edits, Unedit(role, start, end,
					"Object.assign({}, "+code[start:end]+", { data: ("+data+"), edited: [] })"))
			}
		case isEffect[name]:
			edits = append(edits, Drop(name, start, end, "undefined"))
		}
	})
	return Apply(code, edits)
}

// Apply makes a copy of code for every edit, in the order of their position
// whatever order they come in.
func Apply(code string, edits []Edit) []Mutant {
	edits = append([]Edit(nil), edits...)
	sort.SliceStable(edits, func(i, j int) bool {
		if edits[i].start != edits[j].start {
			return edits[i].start < edits[j].start
		}
		return kindRank(edits[i].kind) < kindRank(edits[j].kind)
	})
	out := make([]Mutant, 0, len(edits))
	for i, e := range edits {
		out = append(out, Mutant{
			ID:    fmt.Sprintf("M%d", i+1),
			Kind:  e.kind,
			Label: e.label,
			Line:  1 + strings.Count(code[:e.start], "\n"),
			Code:  code[:e.start] + e.with + code[e.end:],
		})
	}
	return out
}

// Cap keeps at most max mutants, taking one kind after another so a script
// with thirty boundaries still has its approvals and effects tried. The kept
// ones stay in position order. The bool says whether anything was left out:
// the report must say so, or a clean result reads as a complete one.
func Cap(ms []Mutant, max int) ([]Mutant, bool) {
	if max <= 0 || len(ms) <= max {
		return ms, false
	}
	byKind := map[string][]int{}
	for i, m := range ms {
		byKind[m.Kind] = append(byKind[m.Kind], i)
	}
	keep := map[int]bool{}
	for round := 0; len(keep) < max; round++ {
		progressed := false
		for _, k := range kinds {
			if round < len(byKind[k]) && len(keep) < max {
				keep[byKind[k][round]] = true
				progressed = true
			}
		}
		if !progressed {
			break
		}
	}
	out := make([]Mutant, 0, len(keep))
	for i, m := range ms {
		if keep[i] {
			out = append(out, m)
		}
	}
	return out, true
}

func kindRank(k string) int {
	for i, x := range kinds {
		if x == k {
			return i
		}
	}
	return len(kinds)
}

// comparison is the operator a boundary mutant swaps: the strict and the
// inclusive comparison are each other's neighbour, and an off-by-one there is
// the mistake a limit is written to avoid.
func comparison(t token.Token) string {
	switch t {
	case token.GREATER, token.GREATER_OR_EQUAL, token.LESS, token.LESS_OR_EQUAL:
		return t.String()
	}
	return ""
}

// opensFields reports whether review()'s options name fields to change. Options
// that are not written out may, so they count.
func opensFields(e ast.Expression) bool {
	o, ok := e.(*ast.ObjectLiteral)
	if !ok {
		return true
	}
	for _, p := range o.Value {
		k, ok := p.(*ast.PropertyKeyed)
		if !ok {
			return true
		}
		if literal(k.Key) != "edit" {
			continue
		}
		a, ok := k.Value.(*ast.ArrayLiteral)
		return !ok || len(a.Value) > 0
	}
	return false
}

func first(c *ast.CallExpression) ast.Expression {
	if len(c.ArgumentList) == 0 {
		return nil
	}
	return c.ArgumentList[0]
}

// literal is a string argument's text, else a placeholder: a label built from
// a computed value would only be code in disguise.
func literal(e ast.Expression) string {
	switch k := e.(type) {
	case *ast.StringLiteral:
		return k.Value.String()
	case *ast.TemplateLiteral:
		if k.Tag == nil && len(k.Expressions) == 0 && len(k.Elements) == 1 {
			return k.Elements[0].Parsed.String()
		}
	}
	return "?"
}

// walk visits every node under v in source order, reflectively like the code
// check's walk, so a node type goja adds later is still reached.
func walk(v reflect.Value, f func(ast.Node)) {
	if !v.IsValid() {
		return
	}
	switch v.Kind() {
	case reflect.Interface:
		if !v.IsNil() {
			walk(v.Elem(), f)
		}
	case reflect.Ptr:
		if v.IsNil() {
			return
		}
		if n, ok := v.Interface().(ast.Node); ok {
			f(n)
		}
		walk(v.Elem(), f)
	case reflect.Slice:
		for i := 0; i < v.Len(); i++ {
			walk(v.Index(i), f)
		}
	case reflect.Struct:
		t := v.Type()
		for i := 0; i < v.NumField(); i++ {
			if !t.Field(i).IsExported() || t.Field(i).Name == "DeclarationList" {
				continue
			}
			walk(v.Field(i), f)
		}
	}
}
