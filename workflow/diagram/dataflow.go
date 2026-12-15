package diagram

import (
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"github.com/dop251/goja/ast"
	"github.com/dop251/goja/file"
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
	// from and to are the offsets (file.Idx) in which the name means this
	// producer: after its declaration, inside the block that declares it.
	from, to int
	// folded is set for an approval whose when() the diagram drew as its own
	// two ways out: the question is the node, so its value has no wire of
	// its own there.
	folded bool
}

// constant is a top-level `const NAME = <literal>`.
type constant struct {
	name  string
	value string
	src   Src // the literal, for the field that edits it
	// duration is set for `const X = ms("2d")`: value is then the text inside
	// the quotes, and src that string, which is what a deadline edit rewrites.
	duration bool
	line     int
	from, to int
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
	scopes   [][2]int
	// written holds the names the script may change through a path the
	// analysis does not follow; none of them is a wire.
	written map[string]bool
	// rebound are the names assigned as a whole: no wire for them, but they
	// change nothing they were bound from.
	rebound map[string]bool
}

type decl struct {
	kind string // const, let, var, or param, catch, loop for the other places a name is bound
	line int
	init ast.Expression
	pat  ast.BindingTarget
	// from and to are where the declaration is in force: after it, inside its
	// block. A use before it (the temporal dead zone) or outside the block is
	// another name, or none.
	from, to int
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
		written:  map[string]bool{},
		rebound:  map[string]bool{},
	}
	for _, a := range g.anchors {
		f.anchorAt[a.at] = a.id
	}
	for _, n := range g.Nodes {
		f.nodes[n.ID] = n
	}
	f.collectDecls()
	f.findWrites()
	f.findProducers()
	f.findConsts()
	f.findVariables()
	f.findInputs()
	f.findSinks()
	return f.df, nil
}

// The end of a node that ends in a non-ASCII name can lie past the source:
// the parser measures a name in its own encoding, not in bytes. A span is
// clamped to the source instead of failing the whole analysis for one odd
// name; the text of such a node is then as long as the source allows.
func (f *flow) clamp(i file.Idx) file.Idx {
	if limit := file.Idx(len(f.b.src) + f.b.base); i > limit {
		return limit
	}
	return i
}

func (f *flow) rawText(n ast.Node) string { return f.b.text(n.Idx0(), f.clamp(n.Idx1())) }

func (f *flow) nodeText(n ast.Node) string { return clip(f.rawText(n)) }

func (f *flow) srcOf(from, to file.Idx) Src { return f.b.srcOf(from, f.clamp(to)) }

func (f *flow) line(n ast.Node) int { return f.b.pos(n.Idx0()).Line }

// ---- names ----

func (f *flow) collectDecls() {
	// Block-level names live in the innermost block, loop or switch around
	// them; the body is the outermost.
	walkAST(reflect.ValueOf(f.body), func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.BlockStatement:
			f.scopes = append(f.scopes, [2]int{int(x.LeftBrace), int(x.RightBrace) + 1})
		case *ast.SwitchStatement, *ast.ForStatement, *ast.ForInStatement, *ast.ForOfStatement:
			f.scopes = append(f.scopes, [2]int{int(n.Idx0()), int(n.Idx1())})
		}
		return true
	})
	add := func(kind string, list []*ast.Binding) {
		for _, bd := range list {
			line := f.line(bd)
			from := int(bd.Idx1())
			if bd.Initializer != nil {
				from = int(bd.Initializer.Idx1())
			}
			_, to := f.scopeAt(int(bd.Idx0()))
			patternNames(reflect.ValueOf(bd.Target), func(name string) {
				f.decls[name] = append(f.decls[name], decl{kind: kind, line: line, init: bd.Initializer, pat: bd.Target, from: from, to: to})
			})
		}
	}
	other := func(kind string, at ast.Node, target any) {
		line := f.line(at)
		patternNames(reflect.ValueOf(target), func(name string) {
			f.decls[name] = append(f.decls[name], decl{kind: kind, line: line})
		})
	}
	walkAST(reflect.ValueOf(f.body), func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.LexicalDeclaration:
			add(strings.ToLower(x.Token.String()), x.List)
		case *ast.VariableStatement:
			add("var", x.List)
		case *ast.ForLoopInitializerLexicalDecl:
			// The header of a for is not reached as a statement of its own.
			add(strings.ToLower(x.LexicalDeclaration.Token.String()), x.LexicalDeclaration.List)
		case *ast.ForLoopInitializerVarDeclList:
			add("var", x.List)
		case *ast.ForDeclaration:
			other("loop", x, x.Target)
		case *ast.ForIntoVar:
			other("loop", x, x.Binding.Target)
		case *ast.CatchStatement:
			other("catch", x, x.Parameter)
		case *ast.FunctionLiteral:
			if x.ParameterList != nil {
				other("param", x, x.ParameterList.List)
				other("param", x, x.ParameterList.Rest)
			}
		case *ast.ArrowFunctionLiteral:
			if x.ParameterList != nil {
				other("param", x, x.ParameterList.List)
				other("param", x, x.ParameterList.Rest)
			}
		}
		return true
	})
}

// scopeAt is the block, loop or switch that holds offset p, innermost first.
func (f *flow) scopeAt(p int) (from, to int) {
	from, to = 0, 1<<30
	for _, s := range f.scopes {
		if s[0] <= p && p < s[1] && s[0] >= from {
			from, to = s[0], s[1]
		}
	}
	return from, to
}

// pureMethods are the methods of the values a script reads that leave the
// receiver alone. Every other method call on a chain rooted at a name may
// change what it holds (push, sort, set, an author's own), and a name that may
// change is no wire.
var pureMethods = map[string]bool{
	"toString": true, "toLowerCase": true, "toUpperCase": true, "trim": true, "trimStart": true, "trimEnd": true,
	"slice": true, "substring": true, "substr": true, "charAt": true, "at": true, "indexOf": true, "lastIndexOf": true,
	"includes": true, "startsWith": true, "endsWith": true, "split": true, "concat": true, "join": true,
	"replace": true, "replaceAll": true, "padStart": true, "padEnd": true, "repeat": true, "localeCompare": true,
	"toFixed": true, "toISOString": true, "map": true, "filter": true, "find": true, "findIndex": true,
	"some": true, "every": true, "reduce": true, "flat": true, "flatMap": true, "keys": true, "values": true,
	"entries": true, "get": true, "has": true,
}

// namespaces are the globals whose methods work on their arguments and keep
// nothing of their own.
var namespaces = map[string]bool{
	"JSON": true, "Math": true, "Object": true, "Array": true, "Number": true, "String": true,
	"Date": true, "Reflect": true, "console": true, "Boolean": true,
}

// mutatingGlobals change the object they are given.
var mutatingGlobals = map[string]bool{
	"Object.assign": true, "Object.defineProperty": true, "Object.defineProperties": true,
	"Object.setPrototypeOf": true, "Reflect.set": true, "Reflect.defineProperty": true,
	"Reflect.deleteProperty": true, "Reflect.setPrototypeOf": true,
}

// findWrites collects the names a script may change after the call that made
// them. A wire says "this input is that output", and a name whose parts the
// script assigns, deletes, passes to its own function or to Object.assign no
// longer says that. Anything a host function receives is not here: the pack
// gets a copy of the data, and the diagram already trusts its calls.
//
// A part of a producer is the producer: `const t = k.items; t.push(1)` changes
// k. So every name that is bound to something that may share structure with
// another (a member chain, an object or array holding it, the result of a
// method call on it) is an alias of that name, and a change through the alias
// is a change of the name. The tracking is by name and ignores order, so a
// reassigned alias, a shadowing one or a closure that writes through it are
// covered without being followed.
func (f *flow) findWrites() {
	// aliases[a] are the names a may share structure with.
	aliases := map[string]map[string]bool{}
	link := func(to, from []string) {
		for _, t := range to {
			for _, s := range from {
				if aliases[t] == nil {
					aliases[t] = map[string]bool{}
				}
				aliases[t][s] = true
			}
		}
	}
	// returns are the expressions a script-defined function hands back, by the
	// name it is called by. A call of one is an alias of whatever they are.
	returns := map[string][]ast.Expression{}
	returnsOf := func(body any) []ast.Expression {
		var out []ast.Expression
		walkAST(reflect.ValueOf(body), func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.ReturnStatement:
				if x.Argument != nil {
					out = append(out, x.Argument)
				}
			case *ast.ExpressionBody:
				out = append(out, x.Expression)
			default:
				// A function inside returns to its own caller.
				return !isFunc(n)
			}
			return true
		})
		return out
	}
	// named are the functions bound directly to a plain name: their calls are
	// found by that name. Every other function (in an object, passed on,
	// returned, called in place) has no name to resolve a call by.
	named := map[ast.Node]bool{}
	collect := func(name string, fn ast.Node, body any) {
		named[fn] = true
		returns[name] = append(returns[name], returnsOf(body)...)
	}
	walkAST(reflect.ValueOf(f.body), func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FunctionDeclaration:
			if x.Function.Name != nil {
				collect(x.Function.Name.Name.String(), x.Function, x.Function.Body)
			}
		case *ast.Binding:
			id, ok := x.Target.(*ast.Identifier)
			if !ok {
				break
			}
			switch fn := x.Initializer.(type) {
			case *ast.FunctionLiteral:
				collect(id.Name.String(), fn, fn.Body)
			case *ast.ArrowFunctionLiteral:
				collect(id.Name.String(), fn, fn.Body)
			}
		}
		return true
	})
	resolving := map[string]bool{}
	// roots are the names a value may share structure with.
	var roots func(e ast.Expression) []string
	roots = func(e ast.Expression) []string {
		switch x := e.(type) {
		case *ast.Identifier:
			return []string{x.Name.String()}
		case *ast.DotExpression:
			return roots(x.Left)
		case *ast.BracketExpression:
			return roots(x.Left)
		case *ast.CallExpression:
			// A method may hand back the object it was called on, or one of its
			// elements; a plain call is a function the walk below judges.
			if d, ok := x.Callee.(*ast.DotExpression); ok {
				return roots(d.Left)
			}
			// A function the script defines, called by its name. One that is
			// stored or passed around is not found by name, and what it
			// returns is not a producer either, so no wire runs through it.
			if id, ok := x.Callee.(*ast.Identifier); ok && !resolving[id.Name.String()] {
				name := id.Name.String()
				resolving[name] = true
				var out []string
				for _, r := range returns[name] {
					out = append(out, roots(r)...)
				}
				delete(resolving, name)
				return out
			}
		case *ast.ObjectLiteral:
			var out []string
			for _, p := range x.Value {
				switch v := p.(type) {
				case *ast.PropertyShort:
					out = append(out, v.Name.Name.String())
				case *ast.PropertyKeyed:
					out = append(out, roots(v.Value)...)
				case *ast.SpreadElement:
					out = append(out, roots(v.Expression)...)
				}
			}
			return out
		case *ast.ArrayLiteral:
			var out []string
			for _, el := range x.Value {
				out = append(out, roots(el)...)
			}
			return out
		case *ast.SpreadElement:
			return roots(x.Expression)
		case *ast.ConditionalExpression:
			return append(roots(x.Consequent), roots(x.Alternate)...)
		case *ast.BinaryExpression:
			if x.Operator == token.LOGICAL_AND || x.Operator == token.LOGICAL_OR || x.Operator == token.COALESCE {
				return append(roots(x.Left), roots(x.Right)...)
			}
		case *ast.SequenceExpression:
			if n := len(x.Sequence); n > 0 {
				return roots(x.Sequence[n-1])
			}
		case *ast.AwaitExpression:
			return roots(x.Argument)
		}
		return nil
	}
	// A function without a name hands what it returns to whoever holds it, and
	// the call cannot be traced: what it returns may be written through, so
	// the producer is not a wire.
	walkAST(reflect.ValueOf(f.body), func(n ast.Node) bool {
		var body any
		switch x := n.(type) {
		case *ast.FunctionLiteral:
			body = x.Body
		case *ast.ArrowFunctionLiteral:
			body = x.Body
		default:
			return true
		}
		if !named[n] {
			for _, r := range returnsOf(body) {
				for _, name := range roots(r) {
					f.written[name] = true
				}
			}
		}
		return true
	})
	// targets are the names a write to e lands on, and whether it is the
	// name itself (a rebinding) or something inside it (a change).
	var mark func(e ast.Node, inside bool) []string
	mark = func(e ast.Node, inside bool) []string {
		var out []string
		note := func(name string, in bool) {
			out = append(out, name)
			if in {
				f.written[name] = true
			} else {
				f.rebound[name] = true
			}
		}
		switch x := e.(type) {
		case *ast.Identifier:
			note(x.Name.String(), inside)
		case *ast.DotExpression, *ast.BracketExpression:
			for _, r := range roots(x.(ast.Expression)) {
				note(r, true)
			}
		case *ast.PropertyShort:
			note(x.Name.Name.String(), inside)
		case *ast.PropertyKeyed:
			out = append(out, mark(x.Value, inside)...)
		case *ast.ObjectPattern:
			for _, p := range x.Properties {
				out = append(out, mark(p, inside)...)
			}
			if x.Rest != nil {
				out = append(out, mark(x.Rest, inside)...)
			}
		case *ast.ObjectLiteral:
			for _, p := range x.Value {
				out = append(out, mark(p, inside)...)
			}
		case *ast.ArrayPattern:
			for _, el := range x.Elements {
				out = append(out, mark(el, inside)...)
			}
			if x.Rest != nil {
				out = append(out, mark(x.Rest, inside)...)
			}
		case *ast.ArrayLiteral:
			for _, el := range x.Value {
				out = append(out, mark(el, inside)...)
			}
		case *ast.SpreadElement:
			out = append(out, mark(x.Expression, inside)...)
		case *ast.AssignExpression:
			// A default in a pattern: `{a = 1}` assigns a.
			out = append(out, mark(x.Left, inside)...)
		case *ast.ForIntoExpression:
			out = append(out, mark(x.Expression, inside)...)
		case *ast.ForIntoVar, *ast.ForDeclaration:
			// A declaration binds a new name.
		default:
			// Whatever else is written to: every name in it may change.
			walkAST(reflect.ValueOf(e), func(n ast.Node) bool {
				if id, ok := n.(*ast.Identifier); ok {
					note(id.Name.String(), true)
				}
				return true
			})
		}
		return out
	}
	taint := func(n any) {
		walkAST(reflect.ValueOf(n), func(x ast.Node) bool {
			switch v := x.(type) {
			case *ast.Identifier:
				f.written[v.Name.String()] = true
			case *ast.PropertyShort:
				f.written[v.Name.Name.String()] = true
			}
			return true
		})
	}
	walkAST(reflect.ValueOf(f.body), func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignExpression:
			link(mark(x.Left, false), roots(x.Right))
		case *ast.Binding:
			if x.Initializer != nil {
				var names []string
				patternNames(reflect.ValueOf(x.Target), func(name string) { names = append(names, name) })
				link(names, roots(x.Initializer))
			}
		case *ast.UnaryExpression:
			if x.Operator == token.INCREMENT || x.Operator == token.DECREMENT || x.Operator == token.DELETE {
				mark(x.Operand, false)
			}
		case *ast.ForInStatement:
			mark(x.Into, false)
		case *ast.ForOfStatement:
			// The loop variable is an element of the source, so a change
			// through it is a change of the source.
			var names []string
			switch in := x.Into.(type) {
			case *ast.ForDeclaration:
				patternNames(reflect.ValueOf(in.Target), func(name string) { names = append(names, name) })
			case *ast.ForIntoVar:
				patternNames(reflect.ValueOf(in.Binding.Target), func(name string) { names = append(names, name) })
			default:
				names = mark(x.Into, false)
			}
			link(names, roots(x.Source))
		case *ast.NewExpression:
			taint(x.ArgumentList)
		case *ast.CallExpression:
			if _, drawn := f.anchorAt[f.b.pos(x.LeftParenthesis)]; drawn {
				return true
			}
			path, croot := calleePath(x)
			if d, ok := x.Callee.(*ast.DotExpression); ok && !pureMethods[d.Identifier.Name.String()] {
				// The receiver changes and may now hold the arguments
				// (`arr.push(k)`): writing through arr then changes k.
				var rs []string
				for _, r := range roots(d.Left) {
					// JSON.stringify(k) reads k; the namespace is not state.
					if !namespaces[r] || f.g.scan.bound[r] > 0 {
						rs = append(rs, r)
						f.written[r] = true
					}
				}
				for _, a := range x.ArgumentList {
					link(rs, roots(a))
				}
			}
			if croot == "" || f.g.scan.bound[croot] > 0 || mutatingGlobals[path] {
				taint(x.ArgumentList)
			}
		}
		return true
	})
	// A change through an alias is a change of what it may share with.
	for changed := true; changed; {
		changed = false
		for a := range f.written {
			for s := range aliases[a] {
				if !f.written[s] {
					f.written[s] = true
					changed = true
				}
			}
		}
	}
	for name := range f.rebound {
		f.written[name] = true
	}
}

// findProducers applies the one rule that makes a wire: a name bound exactly
// once in the whole script, by const, to a call the diagram drew as a node.
// "Once in the whole script" is editScan.bound, the rule the threshold edit
// already trusts: a parameter, a catch binding or a block-level const of the
// same name elsewhere makes the name mean two things.
func (f *flow) findProducers() {
	if f.g.scan.bound["input"] == 0 {
		f.df.producers["input"] = &producer{name: "input", node: inputNode, whole: true, to: 1 << 30}
	}
	folded := map[string]bool{}
	for _, w := range f.g.whens {
		folded[w.Node] = true
	}
	for name, ds := range f.decls {
		if len(ds) != 1 || f.g.scan.bound[name] != 1 || ds[0].kind != "const" || f.written[name] {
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
			f.df.producers[name] = &producer{name: name, node: id, whole: true, line: ds[0].line, from: ds[0].from, to: ds[0].to, folded: n.Type == kindApproval && folded[id]}
		case *ast.ObjectPattern:
			// Destructuring binds several names with one declaration: each is
			// its own producer, on the field it names. Only an object value
			// has fields to name.
			if n.Type == kindApproval || n.Type == kindFork {
				continue
			}
			if field, ok := patternField(pat, name); ok {
				f.df.producers[name] = &producer{name: name, node: id, field: field, line: ds[0].line, from: ds[0].from, to: ds[0].to}
			}
		}
	}
	if f.written["input"] {
		delete(f.df.producers, "input")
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
			// The parser gives a pattern's key as a string literal, even
			// when it is written as a name.
			if k, ok := x.Key.(*ast.StringLiteral); ok {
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
		if d.kind != "const" || d.count != 1 || f.g.scan.bound[name] != 1 || d.init == nil {
			continue
		}
		if f.written[name] {
			continue
		}
		c := &constant{name: name, line: f.line(d.init), from: int(d.init.Idx1()), to: int(f.body.RightBrace)}
		switch {
		case scalarLiteral(d.init):
			c.value, c.src = f.rawText(d.init), f.srcOf(d.init.Idx0(), d.init.Idx1())
		default:
			// A deadline kept in a name (`const FRIST = ms("2d")`): a deadline
			// edit offers it by its const, so it has to be a node to hold the
			// field. Only the plain spelling the edit rewrites.
			arg, ok := msCall(d.init)
			if !ok {
				continue
			}
			val, plain := plainString(arg)
			if !plain || !msGrammar.MatchString(val) {
				continue
			}
			c.value, c.duration, c.src = val, true, f.srcOf(arg.Idx0(), arg.Idx1())
		}
		f.df.consts[name] = c
	}
}

// constDefault resolves a name bound once, at the top level, to
// `<expr> ?? ms("..")` into that expression: the name stands for the default,
// and the deadline edit that offers it by its const needs the `??` in the tree
// to put its field on. Anything else about the name stays what it was.
func (f *flow) constDefault(id *ast.Identifier, at string, depth int) *expr {
	name := id.Name.String()
	d := f.g.scan.tops[name]
	if d == nil || d.kind != "const" || d.count != 1 || f.g.scan.bound[name] != 1 || f.written[name] ||
		len(f.decls[name]) != 1 || f.df.consts[name] != nil || f.df.producers[name] != nil {
		return nil
	}
	bin, ok := d.init.(*ast.BinaryExpression)
	if !ok || bin.Operator != token.COALESCE {
		return nil
	}
	arg, ok := msCall(bin.Right)
	if !ok {
		return nil
	}
	if _, plain := plainString(arg); !plain || int(id.Idx0()) < int(d.init.Idx1()) {
		return nil
	}
	return f.expr(d.init, at, depth)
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
		// A destructuring assignment sets every name in its pattern.
		if _, plain := e.(*ast.Identifier); !plain {
			patternNames(reflect.ValueOf(e), func(name string) {
				if _, tracked := lines[name]; tracked {
					lines[name] = append(lines[name], f.line(at))
				}
			})
			return
		}
		name := e.(*ast.Identifier).Name.String()
		if _, tracked := lines[name]; tracked {
			lines[name] = append(lines[name], f.line(at))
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
	// continueAsNew's argument is the end node's input through the call
	// itself, which callSinks feeds; feeding it here too would put one pin
	// on the node twice.
	if c, ok := arg.(*ast.CallExpression); ok && calleeName(c) == "continueAsNew" {
		return
	}
	want := span{f.b.pos(st.Idx0()), f.b.pos(st.Idx1())}
	for _, c := range f.g.codes {
		if c.span == want && f.nodes[c.id] != nil && f.nodes[c.id].Type == kindEnd {
			f.objectSinks(c.id, arg, "a:")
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
			f.objectSinks(id, a, "a:")
		}
	case kindApproval:
		if a := arg(0); a != nil {
			f.addSink(id, "a:role", a)
		}
		if a := arg(1); a != nil {
			// Under "data." because a payload key named role or ttl would
			// otherwise land on the pin of the option that is not it.
			f.objectSinks(id, a, "a:data.")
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
			f.objectSinks(id, a, "a:")
		}
	}
}

// objectSinks gives each key of an object written out its own pin under
// prefix; a value that is not one object literal is one pin for the whole.
//
// The pins say what the object has, not what was written: a key written twice
// is its last value (the earlier one is gone, so no wire to it), a spread or
// computed key may overwrite any key before it (so those keys keep their
// text but lose their wires), and what has no name the script gave is
// numbered "#0", "#1" so two of them never share a pin.
func (f *flow) objectSinks(node string, e ast.Expression, prefix string) {
	o, ok := e.(*ast.ObjectLiteral)
	if !ok {
		f.addSink(node, strings.TrimSuffix(prefix, "."), e)
		return
	}
	type entry struct {
		key string
		val ast.Expression
		p   ast.Property
	}
	var es []entry
	for _, p := range o.Value {
		k, v := f.keyed(p)
		if k == "" {
			v = nil
		}
		es = append(es, entry{k, v, p})
	}
	last := map[string]int{}
	for i, x := range es {
		if x.val != nil {
			last[x.key] = i
		}
	}
	unnamed, anyAfter := 0, make([]bool, len(es)+1)
	for i := len(es) - 1; i >= 0; i-- {
		anyAfter[i] = anyAfter[i+1] || es[i].val == nil
	}
	for i, x := range es {
		pin := ""
		switch {
		case x.val == nil:
			pin = prefix + "#" + strconv.Itoa(unnamed)
			unnamed++
		case last[x.key] != i:
			continue
		default:
			pin = prefix + escapeKey(x.key)
		}
		if x.val == nil || anyAfter[i+1] {
			// Text without inputs: the diagram cannot say this value is the
			// one the pin ends up holding.
			n := ast.Node(x.p)
			if x.val != nil {
				n = x.val
			}
			text := f.nodeText(n)
			if _, spread := x.p.(*ast.SpreadElement); spread {
				// The parser's span starts after the dots.
				text = "..." + text
			}
			f.df.sinks = append(f.df.sinks, &sink{node: node, pin: pin, line: f.line(n),
				expr: &expr{id: sinkID(node, pin), kind: exprExpr, text: text, src: f.srcOf(n.Idx0(), n.Idx1())}})
			continue
		}
		f.addSink(node, pin, x.val)
	}
}

// escapeKey makes an object key safe inside a pin and the ids built on it: "."
// and "#" are what separate the parts of a data node's id.
func escapeKey(k string) string {
	return strings.ReplaceAll(escapeID(k), ".", "%2E")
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
	out := &expr{id: id, text: f.nodeText(e), src: f.srcOf(e.Idx0(), e.Idx1())}
	node := func(kind, op string, ops ...ast.Expression) *expr {
		// Only an operator costs depth: a value at the limit is still a value.
		if depth >= maxExprDepth {
			return f.opaque(out, e)
		}
		out.kind, out.op = kind, op
		for i, o := range ops {
			out.inputs = append(out.inputs, f.expr(o, id+"."+strconv.Itoa(i), depth+1))
		}
		return out
	}
	switch x := e.(type) {
	case *ast.NumberLiteral, *ast.StringLiteral, *ast.BooleanLiteral, *ast.NullLiteral:
		out.kind, out.value = exprLiteral, f.rawText(e)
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
			out.kind, out.value = exprLiteral, f.rawText(e)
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
		if i, ok := e.(*ast.Identifier); ok {
			if r := f.constDefault(i, id, depth); r != nil {
				return r
			}
		}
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
		r := f.reference(x, &expr{text: f.nodeText(x), src: f.srcOf(x.Idx0(), x.Idx1())})
		if r != nil {
			add(r)
		}
		return r != nil
	}
	var visit func(n ast.Node) bool
	visit = func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.SpreadElement:
			// What a spread adds is not a name the script gave.
			return false
		case *ast.CallExpression:
			// `k.email.toLowerCase()` reads email: the method is the
			// call, not a field of the output.
			if d, ok := x.Callee.(*ast.DotExpression); ok {
				if !try(d.Left) {
					walkAST(reflect.ValueOf(d.Left), visit)
				}
				walkAST(reflect.ValueOf(x.ArgumentList), visit)
				return false
			}
		case *ast.Identifier, *ast.DotExpression:
			return !try(x.(ast.Expression))
		case *ast.PropertyShort:
			try(&x.Name)
		}
		return !isFunc(n)
	}
	walkAST(reflect.ValueOf(e), visit)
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
	at := int(id.Idx0())
	in := func(from, to int) bool { return from <= at && at < to }
	rest := func(from int) string {
		if from >= len(names) {
			return ""
		}
		return "." + strings.Join(names[from:], ".")
	}
	if p := f.df.producers[name]; p != nil && in(p.from, p.to) {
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
	if c := f.df.consts[name]; c != nil && len(names) == 0 && in(c.from, c.to) {
		out.kind, out.name, out.value = exprConst, name, c.value
		return out
	}
	if v := f.df.variables[name]; v != nil {
		out.kind, out.name, out.lines = exprVariable, name, v.lines
		return out
	}
	return nil
}
