package diagram

import (
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"github.com/dop251/goja/ast"
	"github.com/dop251/goja/token"
	"github.com/mind-vm/thinking-core/workflow/scriptcheck"
)

// The data-flow analysis reads, from the AST, which value a node's input
// comes from. It draws nothing: it answers "what does the script prove" for
// the Blueprint view (ADR-0038), and what it cannot prove it says out loud as
// an opaque expression or a variable. A wire the code does not have would be
// a claim a customer signs off on, so every rule here errs towards "no wire".
//
// It is a second walk over a second parse, not a change to Generate: the
// graph, its IDs and the envelope golden stay exactly as they were, and the
// analysis reaches the graph only through what Generate already records (the
// anchors of drawn calls, the when() calls, the spans of branches and ends).

// The kinds of an expression node. ref is a read of a producer's output (a
// wire, not a node of its own); literal is a value written in place, which the
// view shows as the inline value of a pin.
const (
	exprRef      = "ref"
	exprLiteral  = "literal"
	exprConst    = "const"
	exprVariable = "variable"
	exprCompare  = "compare"
	exprNot      = "not"
	exprAnd      = "and"
	exprOr       = "or"
	exprDefault  = "default"
	exprDuration = "duration"
	exprExpr     = "expr"
)

// inputNode is the producer of `input`; "#" ids belong to the Blueprint only,
// so it cannot collide with a FlowJSON node.
const inputNode = "#input"

// maxExprDepth bounds the tree under one pin: a deeper expression becomes one
// "Ausdruck", because a staircase of nodes is harder to read than its source.
const maxExprDepth = 4

// producer is a name whose value provably comes from one drawn node.
type producer struct {
	name string
	// node is the node whose output the name holds; for all/race that is the
	// join, which is where the results leave.
	node string
	// field is set when the name was destructured (`const {betrag: b} =`):
	// b is that field of the output, not the whole value.
	field string
	whole bool // false for a destructured name
	line  int
	// folded is set for an approval whose when() the diagram drew as its own
	// two ways out: the question is the node, so its value has no wire of
	// its own there.
	folded bool
}

// constant is a top-level `const NAME = <literal>`.
type constant struct {
	name  string
	value string
	line  int
}

// variable is a name the diagram cannot give one origin: declared with let or
// var, or bound more than once. It has no wire, only the lines that set it.
type variable struct {
	name  string
	lines []int
}

// expr is the tree under one input pin.
type expr struct {
	// id is the Blueprint node id this expression becomes: the sink's id for
	// the root, and the parent's with ".<i>" below it.
	id   string
	kind string
	op   string // compare: the operator as written
	text string // clipped source, the "Ausdruck" label
	src  Src
	// name: const or variable name; value: the literal as written, or the
	// text inside ms("..."); both empty otherwise.
	name  string
	value string
	// ref: the producer, the first-level field read (the pin is "v:"+field),
	// and what follows it (".g.h"), which only a tooltip says.
	producer *producer
	field    string
	rest     string
	// lines: where a variable is set.
	lines []int
	// inputs are the operands, in the order of the pins.
	inputs []*expr
}

func (e *expr) walk(f func(*expr)) {
	f(e)
	for _, in := range e.inputs {
		in.walk(f)
	}
}

// sink is one input pin of a drawn node with what the script feeds it. The
// pin ids are the Blueprint's ("a:cond", "a:betrag", "a:0").
type sink struct {
	node string
	pin  string
	expr *expr
	line int
}

// sinkID is the id of the data node under a pin: the consumer, "#" and the
// pin without its "a:" prefix, as ADR-0038 names them.
func sinkID(node, pin string) string { return node + "#" + strings.TrimPrefix(pin, "a:") }

// dataFlow is what the analysis found.
type dataFlow struct {
	producers map[string]*producer
	consts    map[string]*constant
	variables map[string]*variable
	// inputs are the fields of `input` the script reads, in order of first
	// appearance; "" stands for the whole value.
	inputs []string
	sinks  []*sink
}

// consumers lists the sinks that read output pin of node, once each, in source
// order. A pin is "v:<field>", or "v:" for the whole value.
func (d *dataFlow) consumers(node, pin string) []*sink {
	var out []*sink
	for _, s := range d.sinks {
		hit := false
		s.expr.walk(func(e *expr) {
			if e.kind == exprRef && e.producer.node == node && "v:"+e.field == pin {
				hit = true
			}
		})
		if hit {
			out = append(out, s)
		}
	}
	return out
}

func (d *dataFlow) sinkAt(node, pin string) *sink {
	for _, s := range d.sinks {
		if s.node == node && s.pin == pin {
			return s
		}
	}
	return nil
}

// flow is one analysis run.
type flow struct {
	g    *Graph
	b    *builder // positions and text only
	body *ast.BlockStatement
	df   *dataFlow

	anchorAt map[Pos]string
	nodes    map[string]*Node
	decls    map[string][]decl
}

type decl struct {
	kind string // const, let, var
	line int
	init ast.Expression
	pat  ast.BindingTarget
}

// analyzeDataflow reads the data flow of the script g was generated from.
// Like Generate it fails closed: the walk is reflective over a tree that may
// grow, and a panic must refuse the analysis and not take down the caller.
func analyzeDataflow(code string, g *Graph) (df *dataFlow, err error) {
	defer func() {
		if r := recover(); r != nil {
			df, err = nil, fmt.Errorf("%w: %v", ErrInternal, r)
		}
	}()
	if g == nil || g.scan == nil {
		return nil, fmt.Errorf("%w: the data flow needs the graph Generate returned", ErrInternal)
	}
	prog, body, err := scriptcheck.ParseWorkflow(code)
	if err != nil {
		return nil, err
	}
	f := &flow{
		g:        g,
		b:        &builder{prog: prog, src: prog.File.Source(), base: prog.File.Base()},
		body:     body,
		df:       &dataFlow{producers: map[string]*producer{}, consts: map[string]*constant{}, variables: map[string]*variable{}},
		anchorAt: map[Pos]string{},
		nodes:    map[string]*Node{},
		decls:    map[string][]decl{},
	}
	for _, a := range g.anchors {
		f.anchorAt[a.at] = a.id
	}
	for _, n := range g.Nodes {
		f.nodes[n.ID] = n
	}
	f.collectDecls()
	f.findProducers()
	f.findConsts()
	f.findVariables()
	f.findInputs()
	f.findSinks()
	return f.df, nil
}

func (f *flow) line(n ast.Node) int { return f.b.pos(n.Idx0()).Line }

// ---- names ----

func (f *flow) collectDecls() {
	add := func(kind string, list []*ast.Binding) {
		for _, bd := range list {
			line := f.line(bd)
			patternNames(reflect.ValueOf(bd.Target), func(name string) {
				f.decls[name] = append(f.decls[name], decl{kind: kind, line: line, init: bd.Initializer, pat: bd.Target})
			})
		}
	}
	walkAST(reflect.ValueOf(f.body), func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.LexicalDeclaration:
			add(strings.ToLower(x.Token.String()), x.List)
		case *ast.VariableStatement:
			add("var", x.List)
		}
		return true
	})
}

// findProducers applies the one rule that makes a wire: a name bound exactly
// once in the whole script, by const, to a call the diagram drew as a node.
// "Once in the whole script" is editScan.bound, the rule the threshold edit
// already trusts: a parameter, a catch binding or a block-level const of the
// same name elsewhere makes the name mean two things.
func (f *flow) findProducers() {
	if f.g.scan.bound["input"] == 0 {
		f.df.producers["input"] = &producer{name: "input", node: inputNode, whole: true}
	}
	folded := map[string]bool{}
	for _, w := range f.g.whens {
		folded[w.Node] = true
	}
	for name, ds := range f.decls {
		if len(ds) != 1 || f.g.scan.bound[name] != 1 || ds[0].kind != "const" {
			continue
		}
		call, ok := ds[0].init.(*ast.CallExpression)
		if !ok {
			continue
		}
		id, n := f.valueNode(call)
		if n == nil {
			continue
		}
		switch pat := ds[0].pat.(type) {
		case *ast.Identifier:
			if n.Type == kindFork {
				j, ok := f.g.JoinOf(id)
				if !ok {
					continue
				}
				id = j
			}
			f.df.producers[name] = &producer{name: name, node: id, whole: true, line: ds[0].line, folded: n.Type == kindApproval && folded[id]}
		case *ast.ObjectPattern:
			// Destructuring binds several names with one declaration: each is
			// its own producer, on the field it names. Only an object value
			// has fields to name.
			if n.Type == kindApproval || n.Type == kindFork {
				continue
			}
			if field, ok := patternField(pat, name); ok {
				f.df.producers[name] = &producer{name: name, node: id, field: field, line: ds[0].line}
			}
		}
	}
}

// valueNode is the node a call drew, when that node has an output a name can
// hold.
func (f *flow) valueNode(call *ast.CallExpression) (string, *Node) {
	id, ok := f.anchorAt[f.b.pos(call.LeftParenthesis)]
	n := f.nodes[id]
	if !ok || n == nil {
		return "", nil
	}
	switch n.Type {
	case kindAgent, kindApproval, kindWait, kindEffect, kindFork:
		return id, n
	case kindCode:
		if n.Data["function"] != nil {
			return id, n
		}
	}
	return "", nil
}

// patternField is the field of the destructured value that name receives, for
// the shapes whose origin is plain: `{a}` and `{a: b}`. A default (`{a = 1}`)
// may not come from the producer at all, a rest takes "everything else", and a
// computed key is unknown, so none of them gives a wire.
func patternField(p *ast.ObjectPattern, name string) (string, bool) {
	for _, pr := range p.Properties {
		switch x := pr.(type) {
		case *ast.PropertyShort:
			if x.Name.Name.String() == name && x.Initializer == nil {
				return name, true
			}
		case *ast.PropertyKeyed:
			id, isID := x.Value.(*ast.Identifier)
			if !isID || id.Name.String() != name || x.Computed {
				continue
			}
			switch k := x.Key.(type) {
			case *ast.Identifier:
				return k.Name.String(), true
			case *ast.StringLiteral:
				return k.Value.String(), true
			}
		}
	}
	return "", false
}

// findConsts finds the top-level const holding a literal. Only those become
// a node of their own (#const:NAME): any other name that is not a producer is
// text.
func (f *flow) findConsts() {
	for name, d := range f.g.scan.tops {
		if d.kind != "const" || d.count != 1 || f.g.scan.bound[name] != 1 || d.init == nil || !scalarLiteral(d.init) {
			continue
		}
		f.df.consts[name] = &constant{name: name, value: f.b.text(d.init.Idx0(), d.init.Idx1()), line: f.line(d.init)}
	}
}

func scalarLiteral(e ast.Expression) bool {
	switch x := e.(type) {
	case *ast.NumberLiteral, *ast.StringLiteral, *ast.BooleanLiteral, *ast.NullLiteral:
		return true
	case *ast.UnaryExpression:
		_, num := x.Operand.(*ast.NumberLiteral)
		return num && !x.Postfix && (x.Operator == token.MINUS || x.Operator == token.PLUS)
	}
	return false
}

// findVariables collects the names that change or are bound twice, with every
// line that sets them. They have no wire: which of the lines a reader sees is
// a question about the run, and the diagram does not answer it.
func (f *flow) findVariables() {
	lines := map[string][]int{}
	for name, ds := range f.decls {
		if f.df.producers[name] != nil || f.df.consts[name] != nil {
			continue
		}
		mutable := f.g.scan.bound[name] > 1
		for _, d := range ds {
			mutable = mutable || d.kind != "const"
		}
		if !mutable {
			continue
		}
		for _, d := range ds {
			lines[name] = append(lines[name], d.line)
		}
	}
	set := func(e ast.Expression, at ast.Node) {
		if id, ok := e.(*ast.Identifier); ok {
			if _, tracked := lines[id.Name.String()]; tracked {
				lines[id.Name.String()] = append(lines[id.Name.String()], f.line(at))
			}
		}
	}
	walkAST(reflect.ValueOf(f.body), func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignExpression:
			set(x.Left, x)
		case *ast.UnaryExpression:
			if x.Operator == token.INCREMENT || x.Operator == token.DECREMENT {
				set(x.Operand, x)
			}
		}
		return true
	})
	for name, ls := range lines {
		sort.Ints(ls)
		out := ls[:0]
		for i, l := range ls {
			if i == 0 || l != ls[i-1] {
				out = append(out, l)
			}
		}
		f.df.variables[name] = &variable{name: name, lines: out}
	}
}

// findInputs lists the fields of `input` the script reads. A key named input
// (`{input: 1}`) and a member of that name are not reads of it.
func (f *flow) findInputs() {
	if f.g.scan.bound["input"] != 0 {
		return
	}
	seen := map[string]bool{}
	add := func(field string) {
		if !seen[field] {
			seen[field] = true
			f.df.inputs = append(f.df.inputs, field)
		}
	}
	handled := map[*ast.Identifier]bool{}
	walkAST(reflect.ValueOf(f.body), func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.DotExpression:
			if id, ok := x.Left.(*ast.Identifier); ok && id.Name.String() == "input" {
				handled[id] = true
				add(x.Identifier.Name.String())
			}
		case *ast.PropertyKeyed:
			if id, ok := x.Key.(*ast.Identifier); ok && !x.Computed {
				handled[id] = true
			}
		case *ast.PropertyShort:
			if x.Name.Name.String() == "input" {
				add("")
			}
		case *ast.Identifier:
			if x.Name.String() == "input" && !handled[x] {
				add("")
			}
		}
		return true
	})
}

// ---- sinks ----

func (f *flow) findSinks() {
	walkAST(reflect.ValueOf(f.body), func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.IfStatement:
			f.condSink(x.Test)
		case *ast.SwitchStatement:
			f.condSink(x.Discriminant)
		case *ast.WhileStatement:
			f.condSink(x.Test)
		case *ast.DoWhileStatement:
			f.condSink(x.Test)
		case *ast.ForStatement:
			if x.Test != nil {
				f.condSink(x.Test)
			}
		case *ast.ReturnStatement:
			f.endSink(x, x.Argument)
		case *ast.ThrowStatement:
			f.endSink(x, x.Argument)
		case *ast.CallExpression:
			f.callSinks(x)
		}
		return true
	})
}

// condSink feeds the "cond" pin of the branch a test belongs to. The node is
// found the way a position from a run is (Locate), so a test the diagram did
// not draw as a branch, or one inside a helper function, has no sink.
func (f *flow) condSink(test ast.Expression) {
	cond := test
	var id string
	if c := whenCall(test); c != nil {
		cond = c.ArgumentList[1]
		if w, ok := f.g.WhenAt(f.b.pos(c.LeftParenthesis)); ok {
			id = w.Node
		}
	}
	if id == "" {
		id, _ = f.g.Locate([]Pos{f.b.pos(test.Idx0())})
	}
	n := f.nodes[id]
	// A folded approval has the when() as its own two ways out: the question
	// is the approval, so there is no condition to feed. Without this
	// `when("nicht freigegeben", !ok)` would draw a "Nicht" node on the
	// approval's side of a wire that already is the node.
	if n == nil || n.Type != kindBranch {
		return
	}
	f.addSink(id, "a:cond", cond)
}

// endSink feeds the result of the return or throw that drew an end node. The
// end is found by the exact span of the statement: it is the one span only
// that node has.
func (f *flow) endSink(st ast.Statement, arg ast.Expression) {
	if arg == nil {
		return
	}
	want := span{f.b.pos(st.Idx0()), f.b.pos(st.Idx1())}
	for _, c := range f.g.codes {
		if c.span == want && f.nodes[c.id] != nil && f.nodes[c.id].Type == kindEnd {
			f.objectSinks(c.id, arg)
			return
		}
	}
}

func (f *flow) callSinks(c *ast.CallExpression) {
	id, ok := f.anchorAt[f.b.pos(c.LeftParenthesis)]
	if !ok {
		return
	}
	n := f.nodes[id]
	if n == nil {
		return
	}
	arg := func(i int) ast.Expression {
		if i < len(c.ArgumentList) {
			return c.ArgumentList[i]
		}
		return nil
	}
	opt := func(i int, key, pin string) {
		if o, ok := arg(i).(*ast.ObjectLiteral); ok {
			for _, p := range o.Value {
				if k, e := f.keyed(p); k == key && e != nil {
					f.addSink(id, pin, e)
				}
			}
		}
	}
	switch n.Type {
	case kindAgent:
		if a := arg(1); a != nil {
			f.objectSinks(id, a)
		}
	case kindApproval:
		if a := arg(0); a != nil {
			f.addSink(id, "a:role", a)
		}
		if a := arg(1); a != nil {
			f.objectSinks(id, a)
		}
		opt(2, "ttl", "a:ttl")
	case kindFork:
		opt(1, "timeout", "a:timeout")
	case kindWait:
		if calleeName(c) == "sleep" {
			if a := arg(0); a != nil {
				f.addSink(id, "a:duration", a)
			}
		} else {
			opt(1, "timeout", "a:timeout")
		}
	case kindEffect, kindCode:
		if n.Data["function"] == nil {
			return
		}
		for i, a := range c.ArgumentList {
			f.addSink(id, "a:"+strconv.Itoa(i), a)
		}
	case kindEnd:
		// continueAsNew: the next run's input is what the node takes.
		if a := arg(0); a != nil {
			f.objectSinks(id, a)
		}
	}
}

// objectSinks gives each key of an object written out its own pin; a value
// that is not one object literal is one pin for the whole.
func (f *flow) objectSinks(node string, e ast.Expression) {
	o, ok := e.(*ast.ObjectLiteral)
	if !ok {
		f.addSink(node, "a:", e)
		return
	}
	for _, p := range o.Value {
		if k, v := f.keyed(p); v != nil {
			f.addSink(node, "a:"+k, v)
			continue
		}
		// A spread, a computed key or a method: what it adds is not a name the
		// script gave, so the pin is the whole and nothing is wired to it.
		f.df.sinks = append(f.df.sinks, &sink{node: node, pin: "a:", line: f.line(p),
			expr: &expr{id: sinkID(node, "a:"), kind: exprExpr, text: f.b.nodeText(p), src: f.b.srcOf(p.Idx0(), p.Idx1())}})
	}
}

// keyed is the name and value of a plain `key: value` or `key` property.
func (f *flow) keyed(p ast.Property) (string, ast.Expression) {
	switch x := p.(type) {
	case *ast.PropertyShort:
		if x.Initializer == nil {
			return x.Name.Name.String(), &x.Name
		}
	case *ast.PropertyKeyed:
		if x.Computed || x.Kind != ast.PropertyKindValue {
			return "", nil
		}
		switch k := x.Key.(type) {
		case *ast.Identifier:
			return k.Name.String(), x.Value
		case *ast.StringLiteral:
			return k.Value.String(), x.Value
		}
	}
	return "", nil
}

func (f *flow) addSink(node, pin string, e ast.Expression) {
	f.df.sinks = append(f.df.sinks, &sink{node: node, pin: pin, line: f.line(e), expr: f.expr(e, sinkID(node, pin), 0)})
}

// ---- expressions ----

var comparisons = map[token.Token]bool{
	token.EQUAL: true, token.NOT_EQUAL: true, token.STRICT_EQUAL: true, token.STRICT_NOT_EQUAL: true,
	token.LESS: true, token.GREATER: true, token.LESS_OR_EQUAL: true, token.GREATER_OR_EQUAL: true,
}

// expr builds the tree under a pin from the closed list: comparison, not,
// and/or, default, duration, a literal. Everything else is one "Ausdruck".
func (f *flow) expr(e ast.Expression, id string, depth int) *expr {
	out := &expr{id: id, text: f.b.nodeText(e), src: f.b.srcOf(e.Idx0(), e.Idx1())}
	node := func(kind, op string, ops ...ast.Expression) *expr {
		out.kind, out.op = kind, op
		for i, o := range ops {
			out.inputs = append(out.inputs, f.expr(o, id+"."+strconv.Itoa(i), depth+1))
		}
		return out
	}
	if depth >= maxExprDepth {
		return f.opaque(out, e)
	}
	switch x := e.(type) {
	case *ast.NumberLiteral, *ast.StringLiteral, *ast.BooleanLiteral, *ast.NullLiteral:
		out.kind, out.value = exprLiteral, f.b.text(e.Idx0(), e.Idx1())
		if s, ok := x.(*ast.StringLiteral); ok {
			out.value = s.Value.String()
		}
		return out
	case *ast.TemplateLiteral:
		if s, ok := litString(x); ok {
			out.kind, out.value = exprLiteral, s
			return out
		}
	case *ast.UnaryExpression:
		switch {
		case scalarLiteral(x):
			out.kind, out.value = exprLiteral, f.b.text(e.Idx0(), e.Idx1())
			return out
		case x.Operator == token.NOT && !x.Postfix:
			return node(exprNot, "!", x.Operand)
		}
	case *ast.BinaryExpression:
		switch {
		case comparisons[x.Operator]:
			return node(exprCompare, x.Operator.String(), x.Left, x.Right)
		case x.Operator == token.LOGICAL_AND:
			return node(exprAnd, "&&", x.Left, x.Right)
		case x.Operator == token.LOGICAL_OR:
			return node(exprOr, "||", x.Left, x.Right)
		case x.Operator == token.COALESCE:
			return node(exprDefault, "??", x.Left, x.Right)
		}
	case *ast.CallExpression:
		if calleeName(x) == "ms" && f.g.scan.bound["ms"] == 0 && len(x.ArgumentList) == 1 {
			if _, spread := x.ArgumentList[0].(*ast.SpreadElement); !spread {
				if s, ok := litString(x.ArgumentList[0]); ok {
					out.kind, out.value = exprDuration, s
					return out
				}
				return node(exprDuration, "", x.ArgumentList[0])
			}
		}
	case *ast.Identifier, *ast.DotExpression:
		if r := f.reference(e, out); r != nil {
			return r
		}
	}
	return f.opaque(out, e)
}

// opaque is an "Ausdruck": the source, and as inputs the producers it reads.
// A call of a helper function (`f(k)`) is the case it exists for: k flows in,
// what comes out is not something the AST says.
func (f *flow) opaque(out *expr, e ast.Expression) *expr {
	out.kind = exprExpr
	out.inputs = nil
	seen := map[string]bool{}
	add := func(r *expr) {
		key := r.kind + "\x00" + r.name + "\x00" + r.field
		if r.producer != nil {
			key = r.producer.node + "\x00" + r.producer.name + "\x00" + r.field
		}
		if seen[key] {
			return
		}
		seen[key] = true
		r.id = out.id + "." + strconv.Itoa(len(out.inputs))
		out.inputs = append(out.inputs, r)
	}
	try := func(x ast.Expression) bool {
		r := f.reference(x, &expr{text: f.b.nodeText(x), src: f.b.srcOf(x.Idx0(), x.Idx1())})
		if r != nil {
			add(r)
		}
		return r != nil
	}
	walkAST(reflect.ValueOf(e), func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.SpreadElement:
			// What a spread adds is not a name the script gave.
			return false
		case *ast.Identifier, *ast.DotExpression:
			return !try(x.(ast.Expression))
		case *ast.PropertyShort:
			try(&x.Name)
		}
		return !isFunc(n)
	})
	return out
}

// reference resolves `name` and `name.a.b` against what the analysis knows.
// It returns nil for anything it cannot place, so the caller falls back to
// text. Only plain member access continues a chain: `x[i]` is an expression.
func (f *flow) reference(e ast.Expression, out *expr) *expr {
	var names []string
	root := e
	for {
		d, ok := root.(*ast.DotExpression)
		if !ok {
			break
		}
		names = append([]string{d.Identifier.Name.String()}, names...)
		root = d.Left
	}
	id, ok := root.(*ast.Identifier)
	if !ok {
		return nil
	}
	name := id.Name.String()
	rest := func(from int) string {
		if from >= len(names) {
			return ""
		}
		return "." + strings.Join(names[from:], ".")
	}
	if p := f.df.producers[name]; p != nil {
		out.kind, out.producer, out.name = exprRef, p, name
		if p.whole {
			if len(names) > 0 {
				out.field, out.rest = names[0], rest(1)
			}
		} else {
			out.field, out.rest = p.field, rest(0)
		}
		return out
	}
	if c := f.df.consts[name]; c != nil && len(names) == 0 {
		out.kind, out.name, out.value = exprConst, name, c.value
		return out
	}
	if v := f.df.variables[name]; v != nil {
		out.kind, out.name, out.lines = exprVariable, name, v.lines
		return out
	}
	return nil
}
