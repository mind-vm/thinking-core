package diagram

import (
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/dop251/goja/ast"
	"github.com/dop251/goja/token"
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
	editSetThreshold      = "set_threshold"
	editSetDeadline       = "set_deadline"
	editAddApproval       = "add_approval"
	editsKey              = "edits"
	positionBefore        = "before"
	positionAfter         = "after"
)

// plainDecimal is the only number spelling a threshold edit rewrites: hex,
// exponent, separators and BigInt have a form the new value cannot be written
// in without changing what the author wrote.
var plainDecimal = regexp.MustCompile(`^\d+(\.\d+)?$`)

// msGrammar is the grammar of ms() (wfpack.go). A literal outside it would
// not run, so the diagram offers nothing for it rather than a value to "edit".
var msGrammar = regexp.MustCompile(`^\d+(\.\d+)?(ms|s|m|h|d)$`)

type blocked struct{ code, reason string }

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
	// top-level declaration itself. A shadowing parameter or a second binding
	// shows up here too, which only makes the name look shared: refusing too
	// much is the safe direction.
	uses  map[string][]int
	place map[ast.Statement]string
}

func (b *builder) scanEdits(body *ast.BlockStatement) {
	s := &editScan{tops: map[string]*topDecl{}, uses: map[string][]int{}, place: map[ast.Statement]string{}}
	b.scan = s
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
		}
	}
	walkAST(reflect.ValueOf(body), func(n ast.Node) bool {
		if id, ok := n.(*ast.Identifier); ok && !declIdent[id] {
			name := id.Name.String()
			s.uses[name] = append(s.uses[name], b.pos(id.Idx0()).Line)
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
		b.addEdit(n, editAddApproval, blockedEdit(BlockedPlacement, reasonPlacement(why)))
		return
	}
	b.addEdit(n, editAddApproval, map[string]any{"positions": []string{positionBefore, positionAfter}})
}

// thunkEdit is the same refusal for a step inside an all/race thunk: it has no
// statement of its own to put another one beside.
func (b *builder) thunkEdit(n *Node) {
	switch n.Type {
	case kindAgent, kindApproval, kindEffect, kindWait:
		b.addEdit(n, editAddApproval, blockedEdit(BlockedPlacement, reasonPlacement(whereThunk)))
	}
}

func blockedEdit(code, reason string) map[string]any {
	return map[string]any{"blocked": code, "reason": reason}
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
			return number{text: b.text(x.Idx0(), x.Idx1()), line: b.pos(x.Idx0()).Line,
				block: &blocked{BlockedLiteralForm, reasonLiteralForm(b.text(x.Idx0(), x.Idx1()))}}, true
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
			t := b.text(i.Idx0(), i.Idx1())
			lit = &number{text: t, line: b.pos(i.Idx0()).Line, block: &blocked{BlockedLiteralForm, reasonLiteralForm(t)}}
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
	n := number{text: x.Literal, line: b.pos(x.Idx0()).Line}
	if !plainDecimal.MatchString(x.Literal) {
		n.block = &blocked{BlockedLiteralForm, reasonLiteralForm(x.Literal)}
		return n
	}
	v, err := strconv.ParseFloat(x.Literal, 64)
	if err != nil {
		n.block = &blocked{BlockedLiteralForm, reasonLiteralForm(x.Literal)}
		return n
	}
	n.value = v
	return n
}

// constBlock is why a top-level name cannot be edited through, or nil. The
// use count is over the whole script: a value read in two places is a value
// two decisions share, and editing it from the one node the customer clicked
// would change the other without showing it.
func (b *builder) constBlock(name string, d *topDecl) *blocked {
	if d.kind != "const" {
		return &blocked{BlockedReassignable, reasonReassignable(name)}
	}
	uses := b.scan.uses[name]
	if d.count != 1 || len(uses) != 1 {
		lines := append([]int(nil), uses...)
		sort.Ints(lines)
		return &blocked{BlockedSharedConstant, reasonSharedConstant(name, dedupe(lines))}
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
func (b *builder) thresholdEdit(n *Node, cond ast.Expression) {
	bin, ok := cond.(*ast.BinaryExpression)
	if !ok || !(isRelational(bin.Operator) || isEquality(bin.Operator)) {
		if b.comparesNumber(cond) {
			b.addEdit(n, editSetThreshold, blockedEdit(BlockedNotAComparison, reasonNotAComparison))
		}
		return
	}
	l, lok := b.numeric(bin.Left)
	r, rok := b.numeric(bin.Right)
	switch {
	case !lok && !rok:
		return
	case lok && rok:
		b.addEdit(n, editSetThreshold, blockedEdit(BlockedNotAComparison, reasonNotAComparison))
		return
	}
	num := l
	if rok {
		num = r
	}
	if isEquality(bin.Operator) {
		// An equality is a match, not a limit: raising it moves nothing the
		// customer would call a threshold.
		b.addEdit(n, editSetThreshold, blockedEdit(BlockedNotAComparison, reasonNotAComparison))
		return
	}
	if num.block != nil {
		b.addEdit(n, editSetThreshold, blockedEdit(num.block.code, num.block.reason))
		return
	}
	v := map[string]any{"value": num.value, "op": bin.Operator.String(), "line": num.line}
	if num.cname != "" {
		v["const"] = num.cname
	}
	b.addEdit(n, editSetThreshold, v)
}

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

// msLiteral is `ms("<literal>")`. There is no shadowed_ms refusal here:
// CheckWorkflow, which Generate runs first, already refuses a script that
// declares its own ms, so a call named ms is always the builtin.
func msLiteral(e ast.Expression) (string, bool) {
	c, ok := e.(*ast.CallExpression)
	if !ok || calleeName(c) != "ms" || len(c.ArgumentList) != 1 {
		return "", false
	}
	return litString(c.ArgumentList[0])
}

// deadlineEdit offers set_deadline on the option text of a node. e is nil when
// the option is absent, which is a near miss only when the arguments are
// written out (the caller decides): adding a deadline changes what happens on
// expiry, so it is not an edit of a value.
func (b *builder) deadlineEdit(n *Node, field string, e ast.Expression) {
	if e == nil {
		b.addEdit(n, editSetDeadline, blockedEdit(BlockedNoDeadline, reasonNoDeadline))
		return
	}
	use := e
	cname := ""
	if id, ok := e.(*ast.Identifier); ok {
		d := b.scan.tops[id.Name.String()]
		if d == nil || d.init == nil {
			return
		}
		cname = id.Name.String()
		use = d.init
		if bl := b.constBlock(cname, d); bl != nil && b.isDurationish(use) {
			b.addEdit(n, editSetDeadline, blockedEdit(bl.code, bl.reason))
			return
		}
	}
	if b.isNumberLiteral(use) {
		b.addEdit(n, editSetDeadline, blockedEdit(BlockedNumberDeadline, reasonNumberDeadline))
		return
	}
	val, def := "", ""
	if s, ok := msLiteral(use); ok {
		val = s
	} else if bin, ok := use.(*ast.BinaryExpression); ok && bin.Operator == token.COALESCE {
		if s, ok := msLiteral(bin.Right); ok {
			val, def = s, strings.Join(strings.Fields(b.text(bin.Left.Idx0(), bin.Left.Idx1())), " ")
		}
	}
	if val == "" {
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
	b.addEdit(n, editSetDeadline, v)
}

func (b *builder) isNumberLiteral(e ast.Expression) bool {
	_, ok := e.(*ast.NumberLiteral)
	return ok
}

// isDurationish is true for the shapes a deadline const can hold, so that a
// const that is shared for another reason is not reported as a blocked
// deadline.
func (b *builder) isDurationish(e ast.Expression) bool {
	if _, ok := msLiteral(e); ok {
		return true
	}
	if bin, ok := e.(*ast.BinaryExpression); ok && bin.Operator == token.COALESCE {
		_, ok := msLiteral(bin.Right)
		return ok
	}
	return b.isNumberLiteral(e)
}

// optionExpr is the value expression of option key in argument i. present is
// true when the argument is an object written out, so an absent key can be
// told from an options object the diagram cannot read.
func (b *builder) optionExpr(c *ast.CallExpression, i int, key string) (e ast.Expression, present bool) {
	if i >= len(c.ArgumentList) {
		return nil, true
	}
	obj, ok := c.ArgumentList[i].(*ast.ObjectLiteral)
	if !ok {
		return nil, false
	}
	for _, p := range obj.Value {
		kv, ok := p.(*ast.PropertyKeyed)
		if !ok || kv.Computed {
			continue
		}
		name := ""
		switch k := kv.Key.(type) {
		case *ast.Identifier:
			name = k.Name.String()
		case *ast.StringLiteral:
			name = k.Value.String()
		}
		if name == key {
			return kv.Value, true
		}
	}
	return nil, true
}

// optionDeadline is deadlineEdit for a deadline given as an option.
func (b *builder) optionDeadline(n *Node, c *ast.CallExpression, i int, key string) {
	e, present := b.optionExpr(c, i, key)
	if !present {
		return
	}
	b.deadlineEdit(n, key, e)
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
