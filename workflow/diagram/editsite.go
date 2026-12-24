package diagram

import (
	"reflect"

	"github.com/mind-vm/goja/ast"
	"github.com/mind-vm/goja/file"
	"github.com/mind-vm/thinking-core/workflow/scriptcheck"
)

// An editSite is where in the author's code the value behind an edit lives.
// The builder records it at the moment it offers the edit in data.edits, from
// the same reading of the tree, so Apply can only act where the diagram said
// an edit was possible: there is no second recognition that could drift from
// the first. All offsets are bytes in the author's code, not in the wrapped
// program the parser sees.
type editSite struct {
	// blockedEN is the English message for every near miss on the node, by op.
	blockedEN map[string]string
	thr       *thresholdSite
	dl        *deadlineSite
	ins       *insertSite
	// numberLeft: the threshold is the left operand (`10000 < x`), so the
	// operator as written points the wrong way for a reader of "x ? 10000".
	numberLeft bool
}

type byteSpan struct{ start, end int }

type thresholdSite struct {
	lit   byteSpan // the number's token, in the comparison or in the const
	text  string
	value float64
	op    string
	// label is the when() label's own token, quotes included. plain says the
	// text between the quotes is exactly the label, so a part of the label can
	// be rewritten in place; with an escape or a line continuation it cannot.
	label      byteSpan
	labelValue string
	plain      bool
	// required: Apply refuses without an explicit label (decideLabel).
	required bool
}

type deadlineSite struct {
	text  byteSpan // between the quotes of ms("...")
	value string
	field string
	def   string
}

type insertSite struct {
	start    int // first byte of the statement
	end      int // end of the statement including its ";"
	afterEnd int // where "after" goes: the end of the if for a folded approval
	// afterWhy is why "after" is not offered ("" when it is): a folded
	// approval whose question does not simply end the workflow on a refusal.
	afterWhy string

	// What another approval may borrow from this one (data_from).
	hasData  bool
	dataText string
	dataBad  bool // the data holds something that does not mean the same elsewhere
	dataFree []string
	// rejectText is the value this approval's rejecting if returns, when it is
	// a literal with no names in it.
	rejectText string
}

func (b *builder) siteOf(n *Node) *editSite {
	s := b.g.sites[n.ID]
	if s == nil {
		s = &editSite{blockedEN: map[string]string{}}
		b.g.sites[n.ID] = s
	}
	return s
}

// offset is the byte in the author's code of a position in the parsed program.
func (b *builder) offset(i file.Idx) int { return scriptcheck.CodeOffset(b.prog, i) }

// stmtEnd is the end of a statement as the author wrote it: the parser ends
// an expression statement or a declaration before its ";".
func (b *builder) stmtEnd(i file.Idx) int {
	j := int(i) - b.base
	for j < len(b.src) && (b.src[j] == ' ' || b.src[j] == '\t') {
		j++
	}
	if j < len(b.src) && b.src[j] == ';' {
		return b.offset(file.Idx(j + 1 + b.base))
	}
	return b.offset(i)
}

// dataOf records what another approval may borrow from this one's call.
func (b *builder) dataOf(site *insertSite, st ast.Statement) {
	top := topCall(stmtExpr(st))
	if top == nil || calleeName(top) != "approve" || len(top.ArgumentList) < 2 {
		return
	}
	arg := top.ArgumentList[1]
	site.hasData = true
	site.dataText = b.text(arg.Idx0(), b.end(arg))
	seen := map[string]bool{}
	add := func(name string) {
		if !seen[name] {
			seen[name] = true
			site.dataFree = append(site.dataFree, name)
		}
	}
	walkAST(reflect.ValueOf(arg), func(x ast.Node) bool {
		switch v := x.(type) {
		case *ast.Identifier:
			add(v.Name.String())
		case *ast.PropertyShort:
			add(v.Name.Name.String())
		case *ast.ThisExpression, *ast.FunctionLiteral, *ast.ArrowFunctionLiteral, *ast.ClassLiteral:
			site.dataBad = true
		}
		return true
	})
}

// rejectReturn is the source of `return <literal>` when that is all a
// rejecting arm does, and the literal names nothing: copying it to another
// approval then cannot mean something else there.
func (b *builder) rejectReturn(st ast.Statement) string {
	if blk, ok := st.(*ast.BlockStatement); ok && len(blk.List) == 1 {
		st = blk.List[0]
	}
	ret, ok := st.(*ast.ReturnStatement)
	if !ok || ret.Argument == nil || !pureLiteral(ret.Argument) {
		return ""
	}
	return b.text(ret.Argument.Idx0(), b.end(ret.Argument))
}

// pureLiteral is true for a value made of literals only. Anything else (a
// name, a call, a template with a hole) is read in the scope it was written in.
func pureLiteral(e ast.Expression) bool {
	ok := true
	walkAST(reflect.ValueOf(e), func(x ast.Node) bool {
		switch v := x.(type) {
		case *ast.ObjectLiteral, *ast.ArrayLiteral, *ast.StringLiteral, *ast.NumberLiteral,
			*ast.BooleanLiteral, *ast.NullLiteral:
		case *ast.PropertyKeyed:
			if v.Computed || v.Kind != ast.PropertyKindValue {
				ok = false
			}
		case *ast.UnaryExpression:
			if _, isNum := v.Operand.(*ast.NumberLiteral); !isNum {
				ok = false
			}
		case *ast.TemplateLiteral:
			if v.Tag != nil || len(v.Expressions) > 0 {
				ok = false
			}
		default:
			ok = false
		}
		return ok
	})
	return ok
}

func (b *builder) thresholdSiteOf(n *Node, num number, op, labelValue string, label ast.Expression) {
	lit := label
	raw := ""
	if b.end(lit) > lit.Idx0()+1 {
		raw = b.text(lit.Idx0()+1, b.end(lit)-1)
	}
	b.siteOf(n).thr = &thresholdSite{
		lit: byteSpan{num.start, num.end}, text: num.text, value: num.value, op: op,
		label: byteSpan{b.offset(lit.Idx0()), b.offset(b.end(lit))}, labelValue: labelValue,
		plain: raw == labelValue,
	}
	_, _, _, b.g.sites[n.ID].thr.required = decideLabel(labelValue, raw == labelValue, num.value, num.value)
}
