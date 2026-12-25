package diagram

import (
	"math"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/mind-vm/goja/ast"
	"github.com/mind-vm/goja/token"
)

// Refusal codes of a near miss, as they appear in data.edits. They are the
// codes Apply will refuse with (PR2), so a node never offers an edit that the
// rewrite would then refuse, and never hides one behind a code a caller does
// not know.
const (
	BlockedSharedConstant = "shared_constant"
	BlockedReassignable   = "reassignable"
	BlockedLiteralForm    = "literal_form"
	BlockedNotAComparison = "not_a_comparison"
	BlockedNumberDeadline = "number_deadline"
	BlockedNoDeadline     = "no_deadline"
	BlockedShadowedMS     = "shadowed_ms"
	BlockedPlacement      = "placement"
	BlockedBadValue       = "bad_value"
	BlockedOptions        = "options_unreadable"
	editSetThreshold      = "set_threshold"
	editSetDeadline       = "set_deadline"
	editAddApproval       = "add_approval"
	editsKey              = "edits"
	positionBefore        = "before"
	positionAfter         = "after"
)

// plainDecimal is the only number spelling a threshold edit rewrites: hex,
// exponent, separators and BigInt have a form the new value cannot be written
// in without changing what the author wrote. A leading zero is excluded too:
// scripts run sloppy, where 010000 is octal 4096, and offering "10000" would
// show the customer a value the script does not have.
var plainDecimal = regexp.MustCompile(`^(0|[1-9]\d*)(\.\d+)?$`)

// msGrammar is the grammar of ms() (wfpack.go). A literal outside it would
// not run, so the diagram offers nothing for it rather than a value to "edit".
var msGrammar = regexp.MustCompile(`^\d+(\.\d+)?(ms|s|m|h|d)$`)

// maxThreshold is the largest value a threshold edit will write; Apply refuses
// the same bound, so the diagram never offers a number it would then refuse.
const maxThreshold = 1e15

// blocked is a refusal: reason is what the customer reads in the diagram (German),
// en what a caller of Apply reads when it asks for the edit anyway.
type blocked struct{ code, reason, en string }

// topDecl is a name the script declares at the top level of the workflow body.
type topDecl struct {
	kind  string // "const", "let" or "var"
	init  ast.Expression
	count int // bindings with this name at the top level
}

// editScan is what the edit exposure needs from the whole script, gathered
// once: a use count is only true if it is over the entire script, not over the
// statement an edit sits in.
type editScan struct {
	tops map[string]*topDecl
	// uses lists the line of every reference to a name other than the
	// top-level declaration itself. Every other binding of the name (a
	// parameter, a block-level const, a destructuring pattern, a catch
	// parameter) shows up here too, so the const an edit offers is the one the
	// comparison reads, and refusing too much is the safe direction.
	uses  map[string][]int
	place map[ast.Statement]string
	// bound counts every place a name is bound anywhere in the script, and
	// declEnd is where a top-level const's statement ends. An approval that
	// borrows another's data may only name what means the same thing at the
	// new place.
	bound   map[string]int
	declEnd map[string]int
}

func (b *builder) scanEdits(body *ast.BlockStatement) {
	s := &editScan{tops: map[string]*topDecl{}, uses: map[string][]int{}, place: map[ast.Statement]string{}, bound: map[string]int{}, declEnd: map[string]int{}}
	b.scan = s
	b.g.scan = s
	declIdent := map[*ast.Identifier]bool{}
	for _, st := range body.List {
		var list []*ast.Binding
		kind := ""
		switch x := st.(type) {
		case *ast.LexicalDeclaration:
			list, kind = x.List, strings.ToLower(x.Token.String())
		case *ast.VariableStatement:
			list, kind = x.List, "var"
		}
		for _, bd := range list {
			id, ok := bd.Target.(*ast.Identifier)
			if !ok {
				continue
			}
			declIdent[id] = true
			name := id.Name.String()
			if d := s.tops[name]; d != nil {
				d.count++
				continue
			}
			s.tops[name] = &topDecl{kind: kind, init: bd.Initializer, count: 1}
			s.declEnd[name] = b.offset(b.end(st))
		}
	}
	walkAST(reflect.ValueOf(body), func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.Binding:
			patternNames(reflect.ValueOf(x.Target), func(name string) { s.bound[name]++ })
		case *ast.CatchStatement:
			patternNames(reflect.ValueOf(x.Parameter), func(name string) { s.bound[name]++ })
		case *ast.ForDeclaration:
			patternNames(reflect.ValueOf(x.Target), func(name string) { s.bound[name]++ })
		case *ast.FunctionLiteral:
			if x.Name != nil {
				s.bound[x.Name.Name.String()]++
			}
			if x.ParameterList != nil {
				patternNames(reflect.ValueOf(x.ParameterList.Rest), func(name string) { s.bound[name]++ })
			}
		case *ast.ArrowFunctionLiteral:
			if x.ParameterList != nil {
				patternNames(reflect.ValueOf(x.ParameterList.Rest), func(name string) { s.bound[name]++ })
			}
		case *ast.ClassLiteral:
			if x.Name != nil {
				s.bound[x.Name.Name.String()]++
			}
		}
		switch x := n.(type) {
		case *ast.Identifier:
			if !declIdent[x] {
				name := x.Name.String()
				s.uses[name] = append(s.uses[name], b.pos(x.Idx0()).Line)
			}
		case *ast.PropertyShort:
			// The name of a shorthand property is a value Identifier, which
			// walkAST does not reach: `{ LIMIT }` reads the const, and in a
			// pattern (`const { LIMIT } = x`) it declares a shadowing one.
			// Either way the name is not used exactly once any more.
			name := x.Name.Name.String()
			s.uses[name] = append(s.uses[name], b.pos(x.Name.Idx0()).Line)
		}
		return true
	})
	b.placeList(body.List, "")
}

// ---- where an approval can be inserted ----

// placeList records, for every statement the builder will draw, why a new
// statement cannot be put next to it ("" when it can). The builder reaches
// statements through many paths; deciding per statement from its parents here
// keeps the rule in one place instead of threading it through each of them.
func (b *builder) placeList(list []ast.Statement, why string) {
	for _, st := range list {
		b.placeOne(st, why)
	}
}

func (b *builder) placeOne(st ast.Statement, why string) {
	b.scan.place[st] = why
	switch s := st.(type) {
	case *ast.IfStatement:
		b.placeArm(s.Consequent, why)
		if s.Alternate != nil {
			b.placeArm(s.Alternate, why)
		}
	case *ast.BlockStatement:
		b.placeList(s.List, why)
	case *ast.WhileStatement:
		b.placeArm(s.Body, whereLoop)
	case *ast.DoWhileStatement:
		b.placeArm(s.Body, whereLoop)
	case *ast.ForStatement:
		b.placeArm(s.Body, whereLoop)
	case *ast.ForOfStatement:
		b.placeArm(s.Body, whereLoop)
	case *ast.ForInStatement:
		b.placeArm(s.Body, whereLoop)
	case *ast.SwitchStatement:
		for _, cs := range s.Body {
			b.placeList(cs.Consequent, whereSwitch)
		}
	case *ast.TryStatement:
		b.placeList(s.Body.List, why)
		if s.Catch != nil {
			b.placeList(s.Catch.Body.List, whereCatch)
		}
		if s.Finally != nil {
			b.placeList(s.Finally.List, whereCatch)
		}
	case *ast.LabelledStatement:
		b.placeOne(s.Statement, whereLabelled)
	}
}

// placeArm is the consequent of an if or the body of a loop. Without braces
// there is no list to insert a statement into: a second statement would end
// up outside the if. An else-if is an if, whose own arms are judged in turn.
func (b *builder) placeArm(st ast.Statement, why string) {
	if blk, ok := st.(*ast.BlockStatement); ok {
		b.placeList(blk.List, why)
		return
	}
	if _, isIf := st.(*ast.IfStatement); !isIf && why == "" {
		why = whereUnbraced
	}
	b.placeOne(st, why)
}

// approvalEdit offers add_approval next to the statement that drew n. "After"
// a folded approval is after its if: the pair is one box, and splitting it
// would put the new approval between the question and its consequence.
func (b *builder) approvalEdit(n *Node, st ast.Statement) {
	if n == nil {
		return
	}
	switch n.Type {
	case kindAgent, kindApproval, kindEffect, kindWait:
	default:
		return
	}
	why, known := b.scan.place[st]
	if !known {
		why = whereOther
	}
	if why != "" {
		b.refuse(n, editAddApproval, BlockedPlacement, reasonPlacement(why), enPlacement(why))
		return
	}
	site := &insertSite{start: b.offset(st.Idx0()), end: b.stmtEnd(b.end(st))}
	site.afterEnd = site.end
	if n.Type == kindApproval {
		b.dataOf(site, st)
	}
	b.siteOf(n).ins = site
	b.addEdit(n, editAddApproval, map[string]any{"positions": []string{positionBefore, positionAfter}})
}

// thunkEdit is the same refusal for a step inside an all/race thunk: it has no
// statement of its own to put another one beside.
func (b *builder) thunkEdit(n *Node) {
	switch n.Type {
	case kindAgent, kindApproval, kindEffect, kindWait:
		b.refuse(n, editAddApproval, BlockedPlacement, reasonPlacement(whereThunk), enPlacement(whereThunk))
	}
}

// refuse offers op on n as a near miss. The English message is kept beside the
// node for Apply: the diagram says why in the customer's words, and a caller
// that asks for the edit anyway is told what to do next in English.
func (b *builder) refuse(n *Node, op, code, reason, en string) {
	b.addEdit(n, op, map[string]any{"blocked": code, "reason": reason})
	b.siteOf(n).blockedEN[op] = en
}

func (b *builder) addEdit(n *Node, op string, v map[string]any) {
	m, _ := n.Data[editsKey].(map[string]any)
	if m == nil {
		m = map[string]any{}
		n.Data[editsKey] = m
	}
	m[op] = v
}

// ---- constants ----

// number is a numeric operand of a comparison, or why it cannot be edited.
type number struct {
	text  string
	value float64
	cname string // the const it was read through, if any
	line  int
	// start and end are the bytes of the literal token.
	start, end int
	// known is set when value is the number the script really has, also for a
	// spelling the diagram will not rewrite: a review compares values, and a
	// blocked node whose value moved is still a changed control.
	known bool
	block *blocked
}

// numeric reads e as an operand that holds a number: a literal, or a name
// that resolves to a top-level declaration initialised with one. ok is false
// for everything else (a property, a call, a parameter): the other side of the
// comparison is the value, and nothing is wrong with that.
func (b *builder) numeric(e ast.Expression) (num number, ok bool) {
	switch x := e.(type) {
	case *ast.NumberLiteral:
		return b.literalNumber(x), true
	case *ast.UnaryExpression:
		if _, isNum := x.Operand.(*ast.NumberLiteral); isNum && (x.Operator == token.MINUS || x.Operator == token.PLUS) && !x.Postfix {
			return number{text: b.text(x.Idx0(), b.end(x)), line: b.pos(x.Idx0()).Line,
				block: &blocked{BlockedLiteralForm, reasonLiteralForm(b.text(x.Idx0(), b.end(x))), enLiteralForm(b.text(x.Idx0(), b.end(x)))}}, true
		}
	case *ast.Identifier:
		name := x.Name.String()
		d := b.scan.tops[name]
		if d == nil || d.init == nil {
			return number{}, false
		}
		var lit *number
		switch i := d.init.(type) {
		case *ast.NumberLiteral:
			v := b.literalNumber(i)
			lit = &v
		case *ast.UnaryExpression:
			if _, isNum := i.Operand.(*ast.NumberLiteral); !isNum || i.Postfix || (i.Operator != token.MINUS && i.Operator != token.PLUS) {
				return number{}, false
			}
			t := b.text(i.Idx0(), b.end(i))
			lit = &number{text: t, line: b.pos(i.Idx0()).Line, block: &blocked{BlockedLiteralForm, reasonLiteralForm(t), enLiteralForm(t)}}
		default:
			return number{}, false
		}
		lit.cname = name
		if bl := b.constBlock(name, d); bl != nil {
			lit.block = bl
		}
		return *lit, true
	}
	return number{}, false
}

func (b *builder) literalNumber(x *ast.NumberLiteral) number {
	n := number{text: x.Literal, line: b.pos(x.Idx0()).Line, start: b.offset(x.Idx0()), end: b.offset(b.end(x))}
	switch v := x.Value.(type) {
	case int64:
		n.value, n.known = float64(v), true
	case float64:
		n.value, n.known = v, !math.IsInf(v, 0) && !math.IsNaN(v)
	}
	if !plainDecimal.MatchString(x.Literal) {
		n.block = &blocked{BlockedLiteralForm, reasonLiteralForm(x.Literal), enLiteralForm(x.Literal)}
		return n
	}
	v, err := strconv.ParseFloat(x.Literal, 64)
	if err != nil {
		n.block = &blocked{BlockedLiteralForm, reasonLiteralForm(x.Literal), enLiteralForm(x.Literal)}
		return n
	}
	if math.IsInf(v, 0) || math.Abs(v) > maxThreshold {
		n.block = &blocked{BlockedBadValue, reasonBadValue(x.Literal), enBadValue(x.Literal)}
		n.known = false
		return n
	}
	n.value, n.known = v, true
	return n
}

// constBlock is why a top-level name cannot be edited through, or nil. The
// use count is over the whole script: a value read in two places is a value
// two decisions share, and editing it from the one node the customer clicked
// would change the other without showing it.
func (b *builder) constBlock(name string, d *topDecl) *blocked {
	if d.kind != "const" {
		return &blocked{BlockedReassignable, reasonReassignable(name), enReassignable(name)}
	}
	uses := b.scan.uses[name]
	if d.count != 1 || len(uses) != 1 {
		lines := append([]int(nil), uses...)
		sort.Ints(lines)
		return &blocked{BlockedSharedConstant, reasonSharedConstant(name, dedupe(lines)), enSharedConstant(name, dedupe(lines))}
	}
	return nil
}

func dedupe(l []int) []int {
	out := l[:0:0]
	for i, v := range l {
		if i == 0 || v != l[i-1] {
			out = append(out, v)
		}
	}
	return out
}

// ---- thresholds ----

func isRelational(op token.Token) bool {
	switch op {
	case token.GREATER, token.GREATER_OR_EQUAL, token.LESS, token.LESS_OR_EQUAL:
		return true
	}
	return false
}

func isEquality(op token.Token) bool {
	switch op {
	case token.EQUAL, token.NOT_EQUAL, token.STRICT_EQUAL, token.STRICT_NOT_EQUAL:
		return true
	}
	return false
}

// thresholdEdit offers set_threshold on a branch whose condition is exactly one
// comparison against one number. A condition that is not (&&, ||, !, equality)
// but still compares a number gets a near miss: otherwise a customer looking
// at "über Limit" would never learn why it has no pencil.
func (b *builder) thresholdEdit(n *Node, label, cond ast.Expression) {
	bin, ok := cond.(*ast.BinaryExpression)
	if !ok || !(isRelational(bin.Operator) || isEquality(bin.Operator)) {
		if b.comparesNumber(cond) {
			b.refuse(n, editSetThreshold, BlockedNotAComparison, reasonNotAComparison, enNotAComparison)
		}
		return
	}
	l, lok := b.numeric(bin.Left)
	r, rok := b.numeric(bin.Right)
	switch {
	case !lok && !rok:
		return
	case lok && rok:
		// A name that can change is the thing being measured, not the limit:
		// `n > 3` with `let n` is a threshold of 3.
		switch {
		case isReassignable(l) && !isReassignable(r):
			lok = false
		case isReassignable(r) && !isReassignable(l):
			rok = false
		default:
			b.refuse(n, editSetThreshold, BlockedNotAComparison, reasonNotAComparison, enNotAComparison)
			return
		}
	}
	num := l
	if rok {
		num = r
	}
	if isEquality(bin.Operator) {
		// An equality is a match, not a limit: raising it moves nothing the
		// customer would call a threshold.
		b.refuse(n, editSetThreshold, BlockedNotAComparison, reasonNotAComparison, enNotAComparison)
		return
	}
	if !rok {
		// data.edits keeps the operator as written; the Mermaid line needs to
		// know the number was on the left to read it the other way round.
		b.siteOf(n).numberLeft = true
	}
	v := map[string]any{"op": bin.Operator.String(), "line": num.line}
	if num.known {
		v["value"] = num.value
	}
	if num.cname != "" {
		v["const"] = num.cname
	}
	if num.block != nil {
		v["blocked"], v["reason"] = num.block.code, num.block.reason
		b.siteOf(n).blockedEN[editSetThreshold] = num.block.en
	} else if num.known {
		if lv, ok := litString(label); ok {
			b.thresholdSiteOf(n, num, bin.Operator.String(), lv, label)
			if b.siteOf(n).thr.required {
				v["label_required"] = true
			}
		}
	}
	b.addEdit(n, editSetThreshold, v)
}

func isReassignable(n number) bool { return n.block != nil && n.block.code == BlockedReassignable }

// comparesNumber reports whether a condition that is not a single comparison
// still holds one against a number.
func (b *builder) comparesNumber(e ast.Expression) bool {
	found := false
	walkAST(reflect.ValueOf(e), func(x ast.Node) bool {
		if isFunc(x) {
			return false
		}
		if bin, ok := x.(*ast.BinaryExpression); ok && (isRelational(bin.Operator) || isEquality(bin.Operator)) {
			_, l := b.numeric(bin.Left)
			_, r := b.numeric(bin.Right)
			found = found || l || r
		}
		return true
	})
	return found
}

// ---- deadlines ----

// msCall is `ms(<one argument>)`. There is no shadowed_ms refusal here:
// CheckWorkflow, which Generate runs first, already refuses a script that
// declares its own ms, so a call named ms is always the builtin.
func msCall(e ast.Expression) (ast.Expression, bool) {
	c, ok := e.(*ast.CallExpression)
	if !ok || calleeName(c) != "ms" || len(c.ArgumentList) != 1 {
		return nil, false
	}
	return c.ArgumentList[0], true
}

// plainString is the value of a string literal whose source between the quotes
// is exactly that value. Apply splices raw text between the quotes, so an
// escape or a template would be rewritten into something else.
func plainString(e ast.Expression) (string, bool) {
	l, ok := e.(*ast.StringLiteral)
	if !ok || len(l.Literal) < 2 || l.Literal[1:len(l.Literal)-1] != l.Value.String() {
		return "", false
	}
	return l.Value.String(), true
}

// deadlineParts reads `ms("x")` or `<expr> ?? ms("x")`. shape is true when the
// expression has one of those forms, even if the duration text cannot be
// edited (plain is then false).
func (b *builder) deadlineParts(e ast.Expression) (val, def string, lit ast.Expression, shape, plain bool) {
	target := e
	if bin, ok := e.(*ast.BinaryExpression); ok && bin.Operator == token.COALESCE {
		target = bin.Right
		def = strings.Join(strings.Fields(b.text(bin.Left.Idx0(), b.end(bin.Left))), " ")
	}
	arg, ok := msCall(target)
	if !ok {
		return "", "", nil, false, false
	}
	val, plain = plainString(arg)
	return val, def, arg, true, plain
}

// deadlineEdit offers set_deadline on the option text of a node. e is nil when
// the option is absent: adding a deadline changes what happens on expiry, so
// it is not an edit of a value.
func (b *builder) deadlineEdit(n *Node, field string, e ast.Expression) {
	if e == nil {
		b.refuse(n, editSetDeadline, BlockedNoDeadline, reasonNoDeadline, enNoDeadline)
		return
	}
	use := e
	cname := ""
	var cblock *blocked
	if id, ok := e.(*ast.Identifier); ok {
		d := b.scan.tops[id.Name.String()]
		if d == nil || d.init == nil {
			return
		}
		cname = id.Name.String()
		use = d.init
		cblock = b.constBlock(cname, d)
	}
	if _, ok := use.(*ast.NumberLiteral); ok {
		b.refuse(n, editSetDeadline, BlockedNumberDeadline, reasonNumberDeadline, enNumberDeadline)
		return
	}
	val, def, lit, shape, plain := b.deadlineParts(use)
	if !shape {
		return
	}
	if !plain {
		b.refuse(n, editSetDeadline, BlockedLiteralForm, reasonTemplateString, enTemplateString)
		return
	}
	if !msGrammar.MatchString(val) {
		return
	}
	v := map[string]any{"field": field, "value": val}
	if def != "" {
		v["default_for"] = def
	}
	if cname != "" {
		v["const"] = cname
	}
	if cblock != nil {
		v["blocked"], v["reason"] = cblock.code, cblock.reason
		b.siteOf(n).blockedEN[editSetDeadline] = cblock.en
	} else {
		b.siteOf(n).dl = &deadlineSite{text: byteSpan{b.offset(lit.Idx0()) + 1, b.offset(b.end(lit)) - 1}, value: val, field: field, def: def}
	}
	b.addEdit(n, editSetDeadline, v)
}

// optionExpr is the value expression of option key in argument i. present is
// true when the argument is an object written out, so an absent key can be
// told from an options object the diagram cannot read; unreadable is true when
// the object has a shape that makes the key's value uncertain. JavaScript
// takes the last of a repeated key, and a spread, a computed key or a
// shorthand can set it from somewhere the diagram cannot see.
func (b *builder) optionExpr(c *ast.CallExpression, i int, key string) (e ast.Expression, present, unreadable bool) {
	if i >= len(c.ArgumentList) {
		return nil, true, false
	}
	obj, ok := c.ArgumentList[i].(*ast.ObjectLiteral)
	if !ok {
		return nil, false, false
	}
	for _, p := range obj.Value {
		switch kv := p.(type) {
		case *ast.PropertyKeyed:
			if kv.Computed || kv.Kind != ast.PropertyKindValue {
				return nil, true, true
			}
			name := ""
			switch k := kv.Key.(type) {
			case *ast.Identifier:
				name = k.Name.String()
			case *ast.StringLiteral:
				name = k.Value.String()
			}
			if name == key {
				e = kv.Value
			}
		case *ast.PropertyShort:
			if kv.Name.Name.String() == key {
				return nil, true, true
			}
		default:
			return nil, true, true
		}
	}
	return e, true, false
}

// optionDeadline is deadlineEdit for a deadline given as an option.
func (b *builder) optionDeadline(n *Node, c *ast.CallExpression, i int, key string) {
	e, present, unreadable := b.optionExpr(c, i, key)
	switch {
	case unreadable:
		b.refuse(n, editSetDeadline, BlockedOptions, reasonOptions, enOptions)
	case present:
		b.deadlineEdit(n, key, e)
	}
}

// ---- reading edits back ----

// editedField is one comparable value of a node's data.edits.
type editedField struct{ field, value string }

// editValues are the values of the edits a node offers, in a fixed order. Only
// values: a near miss or an insert point is not a value a review should show
// as changed.
func editValues(n *Node) []editedField {
	m, _ := n.Data[editsKey].(map[string]any)
	var out []editedField
	if t, ok := m[editSetThreshold].(map[string]any); ok {
		// Read through a refusal too: a blocked threshold whose number changed
		// is still a change of what the workflow does.
		if v, ok := t["value"].(float64); ok {
			out = append(out, editedField{"threshold", strconv.FormatFloat(v, 'f', -1, 64)})
		}
		if op, ok := t["op"].(string); ok {
			out = append(out, editedField{"operator", op})
		}
	}
	if d, ok := m[editSetDeadline].(map[string]any); ok {
		if v, ok := d["value"].(string); ok {
			f, _ := d["field"].(string)
			out = append(out, editedField{f, v})
		}
	}
	return out
}

// exits is true when a statement always leaves the workflow (return or throw)
// on every path through it.
func exits(st ast.Statement) bool {
	switch s := st.(type) {
	case *ast.ReturnStatement, *ast.ThrowStatement:
		return true
	case *ast.BlockStatement:
		return len(s.List) > 0 && exits(s.List[len(s.List)-1])
	case *ast.IfStatement:
		return s.Alternate != nil && exits(s.Consequent) && exits(s.Alternate)
	}
	return false
}
