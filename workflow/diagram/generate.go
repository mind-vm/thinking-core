package diagram

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/mind-vm/goja/ast"
	"github.com/mind-vm/goja/file"
	"github.com/mind-vm/goja/token"
	"github.com/mind-vm/thinking-core/workflow/scriptcheck"
)

// ErrInternal marks a failure of the generator itself, as opposed to a script
// it refuses: the first is the server's fault (a 500), the second the
// author's (a 400).
var ErrInternal = errors.New("the diagram could not be generated (internal error)")

// Generate derives the diagram of a workflow script.
//
// It refuses what scriptcheck.CheckWorkflow refuses: the check is what
// guarantees that a builtin seen in the tree is the call that runs, and a
// diagram of a script that may do something else would be a picture of
// something else. The error is the check's, for the author to act on.
func Generate(code string, o Options) (g *Graph, err error) {
	// Fail closed: the walk is reflective over a parser's tree that may grow,
	// and a panic here must refuse the diagram, not take down the caller.
	defer func() {
		if r := recover(); r != nil {
			g, err = nil, fmt.Errorf("%w: %v", ErrInternal, r)
		}
	}()
	agents := map[string]bool{}
	for n := range o.Agents {
		agents[n] = true
	}
	if err := scriptcheck.CheckWorkflow(code, agents); err != nil {
		return nil, err
	}
	prog, body, err := scriptcheck.ParseWorkflow(code)
	if err != nil {
		return nil, err
	}
	b := &builder{
		g:    &Graph{Branches: map[string][]Arm{}, sites: map[string]*editSite{}, starts: map[string]int{}},
		prog: prog, src: prog.File.Source(), base: prog.File.Base(), opt: o,
		ids: map[string]int{}, ords: map[string]int{}, byID: map[string]*Node{}, local: map[string]bool{},
	}
	b.codeEnd = body.RightBrace - 1
	b.prepass(body)
	b.scanEdits(body)
	b.stmts(body.List)
	// Falling off the end is an end like any return, and the only one with
	// no statement to point at.
	if !b.dead() {
		b.endNode(nil, nil, nil, false)
	}
	b.g.assignRanks()
	return b.g, nil
}

// end is an open loose end of the graph under construction: the next node
// built connects to it.
type end struct {
	node          *Node
	handle, label string
}

// scope is what break and continue refer to: a loop, a switch, or a labelled
// block (which only a labelled break can leave).
type scope struct {
	loop, block   bool
	label         string
	breaks, conts []end
}

// Catch modes of a try.
const (
	catchNone        = iota // try/finally only
	catchTransparent        // an empty catch: the script goes on whatever happens
	catchReal               // a catch that does something
)

// tryCtx is a try the builder is inside of. A throw inside its body goes to
// the catch (or past the try when the catch is transparent), and a return or
// throw that must run a finally waits in pending until the finally is drawn,
// so the finally is drawn once, before the end.
type tryCtx struct {
	mode       int
	hasFinally bool
	inBody     bool
	throws     []end
	pending    []pendingExit
}

type pendingExit struct {
	ends  []end
	st    ast.Statement
	arg   ast.Expression
	cont  *ast.CallExpression
	throw bool
	stmt  *Stmt // of Draw, instead of st, arg and cont
}

// runAcc collects consecutive statements that call something the diagram has
// no name for, so a stretch of plain code is one box, not one per line.
type runAcc struct {
	first, last ast.Statement
	span        Span // of Draw, instead of first and last
	calls       []string
}

type builder struct {
	g    *Graph
	prog *ast.Program
	src  string
	base int
	opt  Options

	codeEnd file.Idx
	stage   string
	ids     map[string]int
	ords    map[string]int
	byID    map[string]*Node

	// sig counts the nodes that say something a customer cares about: every
	// kind but a box of plain processing. A loop is drawn only if its body
	// adds some.
	sig    int
	cur    []end
	order  int
	scopes []*scope
	tries  []*tryCtx
	run    *runAcc

	// pendingLabel is the label of the statement about to be built, taken by
	// the loop or switch that follows it.
	pendingLabel string
	// local holds every name the script declares itself. A declaration named
	// like a pack or effect function hides it, so the call is the script's
	// own helper and not the gated function.
	local map[string]bool

	// scan is what the edits a node offers are read from.
	scan *editScan
}

func (b *builder) dead() bool { return len(b.cur) == 0 && len(b.g.Nodes) > 0 }

// ---- positions and text ----

func (b *builder) pos(i file.Idx) Pos {
	// Position wants the offset, not the Idx: Idx counts from the file's
	// base, and passing it as is would put every column one too far right.
	p := b.prog.File.Position(int(i) - b.base)
	return Pos{Line: p.Line - 1, Col: p.Column}
}

func (b *builder) srcOf(from, to file.Idx) Src {
	a, z := b.pos(from), b.pos(to)
	return Src{Line: a.Line, Col: a.Col, EndLine: z.Line, EndCol: z.Col}
}

// end is where n ends. Never n.Idx1(): goja measures an identifier by its
// decoded name, not by the source, so a node ending on a non-ASCII or escaped
// name ends at the wrong byte (or past the source) by that count.
func (b *builder) end(n ast.Node) file.Idx { return scriptcheck.NodeEnd(b.prog, n) }

func (b *builder) text(from, to file.Idx) string {
	return b.src[int(from)-b.base : int(to)-b.base]
}

func (b *builder) nodeText(n ast.Node) string { return clip(b.text(n.Idx0(), b.end(n))) }

// clip is a one-line, bounded excerpt of source, for labels and data.
func clip(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 60 {
		return string(r[:60]) + "…"
	}
	return s
}

func litString(e ast.Expression) (string, bool) {
	switch k := e.(type) {
	case *ast.StringLiteral:
		return k.Value.String(), true
	case *ast.TemplateLiteral:
		if k.Tag == nil && len(k.Expressions) == 0 && len(k.Elements) == 1 {
			return k.Elements[0].Parsed.String(), true
		}
	}
	return "", false
}

// whenCall is the call when the expression is `when(label, cond)`, whatever
// its label: a branch is observed at that call even when the label is not a
// literal and the diagram names the branch by its condition's text.
func whenCall(e ast.Expression) *ast.CallExpression {
	c, isCall := e.(*ast.CallExpression)
	if !isCall || calleeName(c) != "when" || len(c.ArgumentList) != 2 {
		return nil
	}
	return c
}

// whenParts splits `when("label", cond)`. A test that is not one (loops, which
// the check does not require it for) has no label, and the caller shows the
// condition as written: nothing is invented.
func whenParts(e ast.Expression) (label string, cond ast.Expression, ok bool) {
	c, isCall := e.(*ast.CallExpression)
	if !isCall || calleeName(c) != "when" || len(c.ArgumentList) != 2 {
		return "", nil, false
	}
	l, ok := litString(c.ArgumentList[0])
	return l, c.ArgumentList[1], ok
}

// ---- the prepass: where code is opaque ----

// prepass records every function the script defines and that is not a thunk of
// all/race as opaque. A call made inside one says nothing about where in the
// workflow it happens (the function may be called from anywhere), so Locate
// skips to the call site that invoked it.
func (b *builder) prepass(body *ast.BlockStatement) {
	thunk := map[ast.Node]bool{}
	walkAST(reflect.ValueOf(body), func(n ast.Node) bool {
		if c, ok := n.(*ast.CallExpression); ok && (calleeName(c) == "all" || calleeName(c) == "race") && len(c.ArgumentList) > 0 {
			if arr, ok := c.ArgumentList[0].(*ast.ArrayLiteral); ok {
				for _, el := range arr.Value {
					if a, ok := el.(*ast.ArrowFunctionLiteral); ok {
						thunk[a] = true
					}
				}
			}
		}
		return true
	})
	walkAST(reflect.ValueOf(body), func(n ast.Node) bool {
		var name string
		switch x := n.(type) {
		case *ast.Binding:
			if id, ok := x.Target.(*ast.Identifier); ok {
				name = id.Name.String()
			} else {
				// Destructuring declares every identifier in the pattern.
				// Taking the defaults' references along too only makes a
				// name local, which draws a call as a plain step, never a
				// step that is not there.
				patternNames(reflect.ValueOf(x.Target), func(n string) { b.local[n] = true })
			}
		case *ast.CatchStatement:
			if id, ok := x.Parameter.(*ast.Identifier); ok {
				name = id.Name.String()
			}
		case *ast.FunctionLiteral:
			if x.Name != nil {
				name = x.Name.Name.String()
			}
		}
		if name != "" && !b.local[name] {
			b.local[name] = true
			if b.opt.Effects[name] {
				b.g.Warnings = append(b.g.Warnings, warnShadow(b.pos(n.Idx0()).Line, name))
			}
		}
		return true
	})
	walkAST(reflect.ValueOf(body), func(n ast.Node) bool {
		if isFunc(n) && !thunk[n] {
			b.g.opaque = append(b.g.opaque, span{b.pos(n.Idx0()), b.pos(b.end(n))})
			return false
		}
		return true
	})
}

// ---- building blocks ----

func (b *builder) addEdge(e end, to *Node, back bool) {
	id := edgeID(e.node.ID, e.handle, to.ID)
	for _, x := range b.g.Edges {
		if x.ID == id {
			return
		}
	}
	label := e.label
	if label == "" && strings.HasPrefix(e.handle, "when:") {
		label = strings.TrimPrefix(e.handle, "when:")
	}
	b.g.Edges = append(b.g.Edges, &Edge{ID: id, Source: e.node.ID, SourceHandle: e.handle, Target: to.ID, TargetHandle: "in", Label: label, back: back})
}

// newNode adds a node after the open ends and leaves its "out" open. Kinds
// with other ways out (branch, approval, end) set b.cur themselves.
func (b *builder) newNode(kind, name, label string, from, to file.Idx, data map[string]any) *Node {
	n := b.addNode(kind, name, label, b.srcOf(from, to), data)
	b.g.starts[n.ID] = b.offset(from)
	return n
}

// addNode is newNode for a place that is not one of the parser's.
func (b *builder) addNode(kind, name, label string, src Src, data map[string]any) *Node {
	if data == nil {
		data = map[string]any{}
	}
	data["label"] = label
	data["stage"] = b.stage
	data["src"] = src
	n := &Node{ID: b.nodeID(kind, name), Type: kind, Data: data, Layout: &Layout{Order: b.order}}
	b.g.Nodes = append(b.g.Nodes, n)
	b.byID[n.ID] = n
	if kind != kindCode || data["function"] != nil {
		b.sig++
	}
	for _, e := range b.cur {
		b.addEdge(e, n, false)
	}
	b.cur = nil
	if kind != kindEnd {
		b.cur = []end{{node: n, handle: "out"}}
	}
	return n
}

// whenAt records where a when() call is, so that a run which logged the call
// can be told which branch it decided and which way. The handles are the arms
// a true and a false value take; empty when the value names no arm.
func (b *builder) whenAt(c *ast.CallExpression, n *Node, onTrue, onFalse string) {
	b.g.whens = append(b.g.whens, when{at: b.pos(c.LeftParenthesis), When: When{Node: n.ID, True: onTrue, False: onFalse}})
}

func (b *builder) anchorAt(c *ast.CallExpression, n *Node) {
	b.g.anchors = append(b.g.anchors, anchor{at: b.pos(c.LeftParenthesis), id: n.ID})
}

func (b *builder) codeSpan(from, to file.Idx, n *Node) {
	b.g.codes = append(b.g.codes, codeSpan{span{b.pos(from), b.pos(to)}, n.ID})
}

func (b *builder) withOrder(o int, f func()) {
	saved := b.order
	b.order = o
	f()
	b.order = saved
}

// flush turns the collected plain statements into one box.
func (b *builder) flush() {
	r := b.run
	if r == nil {
		return
	}
	b.run = nil
	n := b.newNode(kindCode, b.ordinal(kindCode), labelProcessing, r.first.Idx0(), b.end(r.last), map[string]any{"calls": r.calls})
	b.codeSpan(r.first.Idx0(), b.end(r.last), n)
}

// snapshot and restore let the generator try something and take it back:
// a loop whose body draws nothing is code, not a loop, and that is known
// only after the body was walked.
type snapshot struct {
	nodes, edges, anchors, codes, warns, whens int
	cur                                        []end
	ids, ords                                  map[string]int
	run                                        *runAcc
	order, scopes, sig                         int
	scopeLens                                  [][2]int
	tries                                      int
	tryLens                                    [][2]int
}

func copyCounts(m map[string]int) map[string]int {
	c := make(map[string]int, len(m))
	for k, v := range m {
		c[k] = v
	}
	return c
}

func (b *builder) snap() snapshot {
	var run *runAcc
	if b.run != nil {
		r := *b.run
		r.calls = append([]string(nil), r.calls...)
		run = &r
	}
	s := snapshot{nodes: len(b.g.Nodes), edges: len(b.g.Edges), anchors: len(b.g.anchors), whens: len(b.g.whens), codes: len(b.g.codes), warns: len(b.g.Warnings),
		cur: append([]end(nil), b.cur...), ids: copyCounts(b.ids), ords: copyCounts(b.ords), run: run,
		order: b.order, scopes: len(b.scopes), sig: b.sig, tries: len(b.tries)}
	// What a probe adds to the break, continue, throw and pending lists of
	// the scopes around it must go too, or an edge from a node that no
	// longer exists is left behind.
	for _, sc := range b.scopes {
		s.scopeLens = append(s.scopeLens, [2]int{len(sc.breaks), len(sc.conts)})
	}
	for _, tc := range b.tries {
		s.tryLens = append(s.tryLens, [2]int{len(tc.throws), len(tc.pending)})
	}
	return s
}

func (b *builder) restore(s snapshot) {
	for _, n := range b.g.Nodes[s.nodes:] {
		delete(b.byID, n.ID)
		delete(b.g.Branches, n.ID)
		delete(b.g.sites, n.ID)
		delete(b.g.starts, n.ID)
	}
	b.g.Nodes, b.g.Edges = b.g.Nodes[:s.nodes], b.g.Edges[:s.edges]
	b.g.anchors, b.g.codes, b.g.Warnings = b.g.anchors[:s.anchors], b.g.codes[:s.codes], b.g.Warnings[:s.warns]
	b.g.whens = b.g.whens[:s.whens]
	b.cur, b.ids, b.ords, b.run, b.order, b.sig = s.cur, s.ids, s.ords, s.run, s.order, s.sig
	b.scopes, b.tries = b.scopes[:s.scopes], b.tries[:s.tries]
	for i, l := range s.scopeLens {
		b.scopes[i].breaks, b.scopes[i].conts = b.scopes[i].breaks[:l[0]], b.scopes[i].conts[:l[1]]
	}
	for i, l := range s.tryLens {
		b.tries[i].throws, b.tries[i].pending = b.tries[i].throws[:l[0]], b.tries[i].pending[:l[1]]
	}
}

// draws reports whether f would add a node, and leaves no trace.
func (b *builder) draws(f func()) bool {
	s := b.snap()
	b.cur = []end{{node: &Node{ID: "\x00probe"}, handle: "out"}}
	f()
	b.flush()
	n := len(b.g.Nodes) > s.nodes
	b.restore(s)
	return n
}

// ---- what a call is ----

const (
	callPack = "pack"
)

// kindOf classifies a call by its callee name: a workflow builtin, an effect,
// a pack function, or nothing the diagram knows.
func (b *builder) kindOf(c *ast.CallExpression) string {
	switch name := calleeName(c); name {
	case "agent", "approve", "review", "all", "race", "sleep", "signal", "continueAsNew", "stage":
		return name
	}
	// A pack call is any call whose callee is rooted in a free identifier: one
	// the script does not declare, the workflow does not give it and the
	// language and the sandbox do not install. In a script CheckWorkflow
	// accepted, such a name that no pack binds throws a ReferenceError when it
	// is called, so every one that runs is a host function behind the gate.
	// That is what the worker gates, found without building a single
	// capability: building runs host code (it may block, fail for want of a
	// run, or leak), misses functions an AlwaysOn capability or an Install
	// binds, and the answer would differ between the server and the worker.
	path, root := calleePath(c)
	if root == "" || b.local[root] || nonPackGlobals[root] {
		return ""
	}
	if path == root && b.opt.Effects[root] {
		return kindEffect
	}
	return callPack
}

// strong calls are the ones that wait or act on the world; unlike a plain
// call they must not hide inside another expression.
func strong(kind string) bool {
	switch kind {
	case "agent", "approve", "review", "all", "race", "sleep", "signal", "continueAsNew", kindEffect:
		return true
	}
	return false
}

// countable is a call that makes a statement "processing": everything except
// the two helpers that exist for the diagram and the runtime.
func countable(c *ast.CallExpression) bool {
	n := calleeName(c)
	return n != "when" && n != "ms" && n != "correlate" && n != "version"
}

func (b *builder) calleeText(c *ast.CallExpression) string {
	if n, _ := calleePath(c); n != "" {
		return n
	}
	return b.nodeText(c.Callee)
}

// strongNames lists the strong calls in n other than skip, in source order.
func (b *builder) strongNames(n any, skip *ast.CallExpression) []string {
	var names []string
	for _, c := range callsIn(n) {
		if c != skip && strong(b.kindOf(c)) {
			names = append(names, calleeName(c))
		}
	}
	return names
}

// nestedCode draws a statement whose waiting or acting call sits inside a
// larger expression as one box, and says so: the script is still drawn as it
// runs, but the author learns why that step has no box of its own.
func (b *builder) nestedCode(from, to file.Idx, names []string) *Node {
	b.flush()
	n := b.newNode(kindCode, b.ordinal(kindCode), labelProcessing, from, to, map[string]any{"calls": names})
	b.sig++ // it hides a step: the loop around it is worth drawing
	b.codeSpan(from, to, n)
	b.g.Warnings = append(b.g.Warnings, warnNested(b.pos(from).Line, strings.Join(names, ", ")))
	return n
}

// ---- statements ----

func (b *builder) stmts(list []ast.Statement) {
	for i := 0; i < len(list); i++ {
		if b.dead() {
			// Everything after a return is unreachable; drawing it would put
			// boxes in the diagram that no run can enter.
			break
		}
		if i+1 < len(list) && b.foldApproval(list[i], list[i+1]) {
			i++
			continue
		}
		b.stmt(list[i])
	}
	b.flush()
}

func (b *builder) block(s ast.Statement) {
	if blk, ok := s.(*ast.BlockStatement); ok {
		b.stmts(blk.List)
		return
	}
	b.stmts([]ast.Statement{s})
}

func (b *builder) stmt(st ast.Statement) {
	switch s := st.(type) {
	case *ast.EmptyStatement, *ast.DebuggerStatement, *ast.FunctionDeclaration, *ast.ClassDeclaration:
	case *ast.BlockStatement:
		b.flush()
		b.stmts(s.List)
	case *ast.LabelledStatement:
		b.labelled(s)
	case *ast.IfStatement:
		b.ifStmt(s)
	case *ast.SwitchStatement:
		b.switchStmt(s)
	case *ast.WhileStatement:
		b.loop(s, s.Test, s.Body, false, s.Idx0(), s.Body.Idx0(), b.loopName(s.Test))
	case *ast.DoWhileStatement:
		b.loop(s, s.Test, s.Body, true, s.Idx0(), s.RightParenthesis, b.loopName(s.Test))
	case *ast.ForStatement:
		b.loop(s, s.Test, s.Body, false, s.Idx0(), s.Body.Idx0(), b.loopName(s.Test))
	case *ast.ForOfStatement:
		b.flush()
		b.condition(s.Source)
		b.loop(s, nil, s.Body, false, s.Idx0(), s.Body.Idx0(), clip(b.text(s.Into.Idx0(), b.end(s.Into))+" of "+b.text(s.Source.Idx0(), b.end(s.Source))))
	case *ast.ForInStatement:
		b.flush()
		b.condition(s.Source)
		b.loop(s, nil, s.Body, false, s.Idx0(), s.Body.Idx0(), clip(b.text(s.Into.Idx0(), b.end(s.Into))+" in "+b.text(s.Source.Idx0(), b.end(s.Source))))
	case *ast.TryStatement:
		b.tryStmt(s)
	case *ast.ReturnStatement:
		b.exit(s, s.Argument, false)
	case *ast.ThrowStatement:
		b.exit(s, s.Argument, true)
	case *ast.BranchStatement:
		b.branchStmt(s)
	default:
		b.simple(st)
	}
}

func (b *builder) loopName(test ast.Expression) string {
	if test == nil {
		return "unbegrenzt"
	}
	if l, _, ok := whenParts(test); ok {
		return l
	}
	return b.nodeText(test)
}

// simple draws a statement that is a plain sequence step: a stage, a call the
// diagram knows, or code. It returns the node it drew, if any.
func (b *builder) simple(st ast.Statement) *Node {
	expr := stmtExpr(st)
	var top *ast.CallExpression
	if expr != nil {
		top = topCall(expr)
	}
	tk := ""
	if top != nil {
		tk = b.kindOf(top)
	}
	if tk == "stage" {
		b.flush()
		name, _ := litString(top.ArgumentList[0])
		b.stage = name
		n := b.newNode(kindStage, name, name, top.Idx0(), b.end(top), nil)
		b.anchorAt(top, n)
		b.codeSpan(st.Idx0(), b.end(st), n)
		return n
	}
	nested := b.strongNames(st, top)
	switch {
	case top != nil && tk != "" && len(nested) == 0:
		b.flush()
		n := b.step(top, tk, st.Idx0(), b.end(st))
		b.approvalEdit(n, st)
		return n
	case len(nested) > 0:
		names := nested
		if top != nil && strong(tk) {
			names = append([]string{calleeName(top)}, nested...)
		}
		return b.nestedCode(st.Idx0(), b.end(st), names)
	default:
		b.plain(st)
	}
	return nil
}

// plainNames lists what a statement calls that the diagram has no box for.
// Besides call expressions that is `new f()` and a tagged template, which
// the runtime calls like any function: left out, a gated call in one would
// have no box to land in.
func (b *builder) plainNames(n any) []string {
	var names []string
	walkAST(reflect.ValueOf(n), func(x ast.Node) bool {
		if isFunc(x) {
			return false
		}
		switch c := x.(type) {
		case *ast.CallExpression:
			if countable(c) {
				names = append(names, b.calleeText(c))
			}
		case *ast.NewExpression:
			names = append(names, b.nodeText(c.Callee))
		case *ast.TemplateLiteral:
			if c.Tag != nil {
				names = append(names, b.nodeText(c.Tag))
			}
		}
		return true
	})
	return names
}

func appendUnique(list []string, add ...string) []string {
	for _, a := range add {
		found := false
		for _, l := range list {
			found = found || l == a
		}
		if !found {
			list = append(list, a)
		}
	}
	return list
}

// step draws one call as the node its kind says. from and to are the range of
// the statement (or thunk) that holds it; anything a script computes inside
// that range, and no box of its own, belongs to this box.
func (b *builder) step(c *ast.CallExpression, kind string, from, to file.Idx) *Node {
	var n *Node
	switch kind {
	case "agent":
		name, _ := litString(c.ArgumentList[0])
		data := map[string]any{"agent": name}
		if d := b.opt.Agents[name].Description; d != "" {
			data["description"] = d
		}
		n = b.newNode(kindAgent, name, name, c.Idx0(), b.end(c), data)
	case "approve", "review":
		role, _ := litString(c.ArgumentList[0])
		data := map[string]any{"role": role}
		if ttl := b.optionText(c, 2, "ttl"); ttl != "" {
			data["ttl"] = ttl
		}
		if kind == "review" {
			data[reviewKey] = true
		}
		waitData(data, b.optionText(c, 2, "remind"), b.optionText(c, 2, "postpone"), b.handOverRoles(c, 2))
		n = b.newNode(kindApproval, role, approvalLabel(role), c.Idx0(), b.end(c), data)
		b.optionDeadline(n, c, 2, "ttl")
		b.g.Branches[n.ID] = []Arm{{Handle: "approved"}, {Handle: "rejected"}}
		b.cur = []end{{node: n, handle: "approved"}, {node: n, handle: "rejected"}}
	case "sleep":
		data := map[string]any{}
		if len(c.ArgumentList) > 0 {
			data["duration"] = b.nodeText(c.ArgumentList[0])
		}
		n = b.newNode(kindWait, b.ordinal(kindWait), labelWait, c.Idx0(), b.end(c), data)
		if len(c.ArgumentList) > 0 {
			b.deadlineEdit(n, "duration", c.ArgumentList[0])
		}
	case "signal":
		name := ""
		if len(c.ArgumentList) > 0 {
			name, _ = litString(c.ArgumentList[0])
		}
		data := map[string]any{"signal": name}
		if t := b.optionText(c, 1, "timeout"); t != "" {
			data["timeout"] = t
		}
		// The prefix keeps the ID apart from a sleep's ordinal: a signal may be
		// called "1", and "wait:1" is already the first sleep of the stage.
		n = b.newNode(kindWait, "signal "+name, signalLabel(name), c.Idx0(), b.end(c), data)
		b.optionDeadline(n, c, 1, "timeout")
	case "all", "race":
		return b.parallel(c, kind, from, to)
	case kindEffect:
		name := calleeName(c)
		n = b.newNode(kindEffect, name, name, c.Idx0(), b.end(c), map[string]any{"function": name})
	case callPack:
		name, _ := calleePath(c)
		n = b.newNode(kindCode, name, name, c.Idx0(), b.end(c), map[string]any{"function": name})
	default:
		// A thunk's call that the diagram has no name for.
		n = b.newNode(kindCode, b.ordinal(kindCode), labelProcessing, c.Idx0(), b.end(c), map[string]any{"calls": []string{b.calleeText(c)}})
	}
	b.anchorAt(c, n)
	b.codeSpan(from, to, n)
	return n
}

// handOverRoles are the roles an unanswered question goes on to, in order. One
// that is not written out is shown as its source.
func (b *builder) handOverRoles(c *ast.CallExpression, i int) []string {
	e, present, unreadable := b.optionExpr(c, i, "then")
	if e == nil || !present || unreadable {
		return nil
	}
	list := []ast.Expression{e}
	if a, ok := e.(*ast.ArrayLiteral); ok {
		list = a.Value
	}
	var out []string
	for _, s := range list {
		name := b.nodeText(s)
		if o, ok := s.(*ast.ObjectLiteral); ok {
			for _, p := range o.Value {
				if kv, ok := p.(*ast.PropertyKeyed); ok {
					if k, _ := litString(kv.Key); k == "role" {
						if name, ok = litString(kv.Value); !ok {
							name = b.nodeText(kv.Value)
						}
					}
				}
			}
		}
		out = append(out, name)
	}
	return out
}

// optionText is the source of option key in argument i, when that argument is
// an object written out.
func (b *builder) optionText(c *ast.CallExpression, i int, key string) string {
	if i >= len(c.ArgumentList) {
		return ""
	}
	obj, ok := c.ArgumentList[i].(*ast.ObjectLiteral)
	if !ok {
		return ""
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
			return b.nodeText(kv.Value)
		}
	}
	return ""
}

func (b *builder) parallel(c *ast.CallExpression, mode string, from, to file.Idx) *Node {
	label := labelForkAll
	if mode == "race" {
		label = labelForkRace
	}
	data := map[string]any{"mode": mode}
	if t := b.optionText(c, 1, "timeout"); t != "" {
		data["timeout"] = t
	}
	fork := b.newNode(kindFork, b.ordinal(kindFork), label, c.Idx0(), b.end(c), data)
	b.optionDeadline(fork, c, 1, "timeout")
	b.anchorAt(c, fork)
	b.codeSpan(from, to, fork)
	var outs []end
	arr, _ := c.ArgumentList[0].(*ast.ArrayLiteral)
	if arr != nil {
		for i, el := range arr.Value {
			arrow, ok := el.(*ast.ArrowFunctionLiteral)
			if !ok {
				continue
			}
			eb, _ := arrow.Body.(*ast.ExpressionBody)
			tc, _ := eb.Expression.(*ast.CallExpression)
			if tc == nil {
				continue
			}
			b.cur = []end{{node: fork, handle: "out"}}
			b.withOrder(i, func() {
				k := b.kindOf(tc)
				if k == "all" || k == "race" || k == "stage" || k == "continueAsNew" {
					k = ""
				}
				b.thunkEdit(b.step(tc, k, arrow.Idx0(), b.end(arrow)))
			})
			outs = append(outs, b.cur...)
		}
	}
	if len(outs) == 0 {
		outs = []end{{node: fork, handle: "out"}}
	}
	b.cur = outs
	b.newNode(kindJoin, b.ordinal(kindJoin), labelJoin, c.Idx0(), b.end(c), map[string]any{"mode": mode})
	return fork
}

// ---- branches ----

// condition draws, before a branch, the waiting or acting calls that sit in
// its condition: they run first, whatever the branch decides.
func (b *builder) condition(e ast.Expression) {
	if e == nil {
		return
	}
	if names := b.strongNames(e, nil); len(names) > 0 {
		b.nestedCode(e.Idx0(), b.end(e), names)
	}
}

// ifStart finds the `if` keyword by looking back from the test: goja never
// fills IfStatement.If, so its Idx0 is 0 and would put the node at line 0.
// The candidate must be followed by nothing but comments, white space and the
// one "(": a plain search for "if" lands in `if /* verify if */ (...)`.
func (b *builder) ifStart(s *ast.IfStatement) file.Idx {
	end := int(s.Test.Idx0()) - b.base
	for i := end; i >= 2; i-- {
		i = strings.LastIndex(b.src[:i], "if")
		if i < 0 {
			break
		}
		if i > 0 {
			if r, _ := utf8.DecodeLastRuneInString(b.src[:i]); unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '$' {
				continue
			}
		}
		if strings.TrimSpace(stripComments(b.src[i+2:end])) == "(" {
			return file.Idx(i + b.base)
		}
	}
	return s.Test.Idx0()
}

// stripComments removes /* */ and // comments from a stretch of source that
// holds no strings.
func stripComments(s string) string {
	var sb strings.Builder
	for i := 0; i < len(s); i++ {
		switch {
		case strings.HasPrefix(s[i:], "/*"):
			j := strings.Index(s[i+2:], "*/")
			if j < 0 {
				return s
			}
			i += j + 3
			sb.WriteByte(' ')
		case strings.HasPrefix(s[i:], "//"):
			j := strings.IndexByte(s[i:], '\n')
			if j < 0 {
				return sb.String()
			}
			i += j
		default:
			sb.WriteByte(s[i])
		}
	}
	return sb.String()
}

func (b *builder) ifStmt(s *ast.IfStatement) {
	b.flush()
	label, cond, ok := whenParts(s.Test)
	if !ok {
		label = b.nodeText(s.Test)
	} else {
		b.condition(cond)
	}
	n := b.newNode(kindBranch, label, label, b.ifStart(s), b.end(s.Test), map[string]any{"kind": "if"})
	b.codeSpan(s.Test.Idx0(), b.end(s.Test), n)
	if ok {
		b.thresholdEdit(n, whenCall(s.Test).ArgumentList[0], cond)
	}
	b.g.Branches[n.ID] = []Arm{{Handle: "when:" + label, Label: label}, {Handle: "else"}}
	if c := whenCall(s.Test); c != nil {
		b.whenAt(c, n, "when:"+label, "else")
	}

	b.cur = []end{{node: n, handle: "when:" + label}}
	b.withOrder(0, func() { b.block(s.Consequent) })
	outs := b.cur
	b.cur = []end{{node: n, handle: "else"}}
	if s.Alternate != nil {
		b.withOrder(1, func() { b.block(s.Alternate) })
	}
	b.cur = append(outs, b.cur...)
}

// foldApproval recognises the shape the lead example writes,
//
//	const ok = approve("finance", ...);   // or: const r = review(...)
//	if (when("nicht freigegeben", !ok)) ...
//
// and draws it as the approval's own two ways out. A separate branch box
// right behind the approval would show the customer the same decision twice.
func (b *builder) foldApproval(decl, next ast.Statement) bool {
	call, name := approvalDecl(decl)
	ifs, isIf := next.(*ast.IfStatement)
	if call == nil || !isIf {
		return false
	}
	label, cond, ok := whenParts(ifs.Test)
	if !ok {
		return false
	}
	handle := ""
	review := calleeName(call) == "review"
	if asksFor(cond, name, review) {
		handle = "approved"
	} else if x, isNot := cond.(*ast.UnaryExpression); isNot && x.Operator == token.NOT && !x.Postfix && asksFor(x.Operand, name, review) {
		handle = "rejected"
	}
	if handle == "" {
		return false
	}
	other, first, second := "approved", 1, 0
	if handle == "approved" {
		other, first, second = "rejected", 0, 1
	}
	b.flush()
	n := b.simple(decl)
	if n == nil || n.Type != kindApproval {
		return false
	}
	n.Data["when"] = label
	if site := b.g.sites[n.ID]; site != nil && site.ins != nil {
		// "After" a folded approval is after its if: the pair is one box.
		site.ins.afterEnd = b.stmtEnd(b.end(ifs))
		rejecting := ifs.Consequent
		if handle == "approved" {
			rejecting = ifs.Alternate
		}
		if rejecting != nil {
			site.ins.rejectText = b.rejectReturn(rejecting)
		}
		// A new approval "after" the pair is drawn after the whole if. That is
		// only after the approval when the refusal leaves the workflow and
		// nothing else hangs on the question: with an else, or a refusal that
		// falls through, the steps the approval guards would run first.
		if !(handle == "rejected" && ifs.Alternate == nil && exits(ifs.Consequent)) {
			site.ins.afterWhy = enAfterFolded(label)
			n.Data[editsKey].(map[string]any)[editAddApproval] = map[string]any{"positions": []string{positionBefore}}
		}
	}
	b.g.Branches[n.ID] = []Arm{{Handle: "approved"}, {Handle: "rejected"}}
	// when(label, ok) is true on the approved way out, when(label, !ok) on
	// the rejected one.
	b.whenAt(whenCall(ifs.Test), n, handle, other)
	b.cur = []end{{node: n, handle: handle, label: label}}
	b.withOrder(first, func() { b.block(ifs.Consequent) })
	outs := b.cur
	b.cur = []end{{node: n, handle: other}}
	if ifs.Alternate != nil {
		b.withOrder(second, func() { b.block(ifs.Alternate) })
	}
	b.cur = append(outs, b.cur...)
	return true
}

// asksFor reports whether e is the yes of the approval held by name: the name
// itself for approve(), name.approved for review().
func asksFor(e ast.Expression, name string, review bool) bool {
	if review {
		dot, ok := e.(*ast.DotExpression)
		if !ok || dot.Identifier.Name.String() != "approved" {
			return false
		}
		e = dot.Left
	}
	id, ok := e.(*ast.Identifier)
	return ok && id.Name.String() == name
}

// approvalDecl matches `const ok = approve(...)` and `const r = review(...)`
// (let and var alike).
func approvalDecl(s ast.Statement) (*ast.CallExpression, string) {
	var list []*ast.Binding
	switch x := s.(type) {
	case *ast.LexicalDeclaration:
		list = x.List
	case *ast.VariableStatement:
		list = x.List
	}
	if len(list) != 1 {
		return nil, ""
	}
	id, ok := list[0].Target.(*ast.Identifier)
	call, isCall := list[0].Initializer.(*ast.CallExpression)
	if !ok || !isCall || (calleeName(call) != "approve" && calleeName(call) != "review") {
		return nil, ""
	}
	return call, id.Name.String()
}

func (b *builder) switchStmt(s *ast.SwitchStatement) {
	b.flush()
	label, cond, ok := whenParts(s.Discriminant)
	if !ok {
		label = b.nodeText(s.Discriminant)
	} else {
		b.condition(cond)
	}
	for _, cs := range s.Body {
		if cs.Test != nil {
			b.condition(cs.Test)
		}
	}
	n := b.newNode(kindBranch, label, label, s.Idx0(), b.end(s.Discriminant), map[string]any{"kind": "switch"})
	b.codeSpan(s.Discriminant.Idx0(), b.end(s.Discriminant), n)
	if c := whenCall(s.Discriminant); c != nil {
		// The value is the discriminant, not a verdict: it says the switch
		// was reached, and no arm.
		b.whenAt(c, n, "", "")
	}
	// A call in a case test runs when the switch is entered, so it belongs to
	// the branch box.
	for _, cs := range s.Body {
		if cs.Test != nil && len(b.plainNames(cs.Test)) > 0 {
			b.codeSpan(cs.Test.Idx0(), b.end(cs.Test), n)
		}
	}

	var arms []Arm
	hasDefault := false
	handles := make([]string, len(s.Body))
	for i, cs := range s.Body {
		if cs.Test == nil {
			hasDefault = true
			handles[i] = "else"
			continue
		}
		t, isLit := litString(cs.Test)
		if !isLit {
			t = b.nodeText(cs.Test)
		}
		handles[i] = "when:" + t
		arms = append(arms, Arm{Handle: handles[i], Label: t})
	}
	arms = append(arms, Arm{Handle: "else"})
	b.g.Branches[n.ID] = arms

	sc := &scope{label: b.takeLabel()}
	b.scopes = append(b.scopes, sc)
	var carry []end
	for i, cs := range s.Body {
		// A case that does not break runs into the next one, so the open
		// ends of one case join the entry of the next.
		b.cur = append(append([]end(nil), carry...), end{node: n, handle: handles[i]})
		b.withOrder(i, func() { b.stmts(cs.Consequent) })
		carry = b.cur
	}
	b.scopes = b.scopes[:len(b.scopes)-1]
	b.cur = append(carry, sc.breaks...)
	if !hasDefault {
		b.cur = append(b.cur, end{node: n, handle: "else"})
	}
}

// loop draws a loop as a branch whose "when" arm is the body and whose "else"
// arm leaves; the end of the body (and every continue) goes back to the head
// of the loop, which is the branch, or the box for a waiting call in its
// condition when there is one (the condition runs again each time). A loop
// with nothing in it a customer cares about, neither a step in the body nor
// one in the condition, is not drawn: a counting loop in plain code is
// processing, and a box with an arrow into itself says nothing.
func (b *builder) loop(st ast.Statement, test ast.Expression, body ast.Statement, doWhile bool, from, headEnd file.Idx, name string) {
	pre := b.snap()
	b.flush()
	sc := &scope{loop: true, label: b.takeLabel()}
	b.scopes = append(b.scopes, sc)
	var n, head *Node
	var condSig bool
	mk := func() {
		m0, s0 := len(b.g.Nodes), b.sig
		b.condition(test)
		condSig = b.sig > s0
		n = b.newNode(kindBranch, name, name, from, headEnd, map[string]any{"kind": "loop", "loop": loopKind(st)})
		b.codeSpan(from, headEnd, n)
		b.g.Branches[n.ID] = []Arm{{Handle: "when:" + name, Label: name}, {Handle: "else"}}
		head = n
		if len(b.g.Nodes)-1 > m0 {
			head = b.g.Nodes[m0]
		}
	}
	// Body significance is measured around the body alone: the branch node
	// itself always counts as a node and would make every loop look drawn.
	var sig0, bodySig int
	if doWhile {
		sig0 = b.sig
		start := len(b.g.Nodes)
		b.withOrder(0, func() { b.block(body) })
		bodySig = b.sig - sig0
		var first *Node
		if len(b.g.Nodes) > start {
			first = b.g.Nodes[start]
		}
		b.cur = append(b.cur, sc.conts...)
		mk()
		if first == nil && head != n {
			first = head
		}
		if first != nil {
			b.addEdge(end{node: n, handle: "when:" + name}, first, true)
		}
	} else {
		mk()
		sig0 = b.sig
		b.cur = []end{{node: n, handle: "when:" + name}}
		b.withOrder(0, func() { b.block(body) })
		bodySig = b.sig - sig0
		for _, e := range append(append([]end(nil), b.cur...), sc.conts...) {
			if e.node != head {
				b.addEdge(e, head, true)
			}
		}
	}
	b.scopes = b.scopes[:len(b.scopes)-1]
	if !condSig && bodySig == 0 {
		b.restore(pre)
		b.plain(st)
		return
	}
	b.cur = append([]end{{node: n, handle: "else"}}, sc.breaks...)
}

// takeLabel hands the label of the labelled statement being built to the
// loop or switch that follows it.
func (b *builder) takeLabel() string {
	l := b.pendingLabel
	b.pendingLabel = ""
	return l
}

// plain counts a statement the diagram does not draw as processing.
func (b *builder) plain(st ast.Statement) {
	names := b.plainNames(st)
	if len(names) == 0 {
		return
	}
	if b.run == nil {
		b.run = &runAcc{first: st}
	}
	b.run.last = st
	b.run.calls = appendUnique(b.run.calls, names...)
}

func loopKind(st ast.Statement) string {
	switch st.(type) {
	case *ast.WhileStatement:
		return "while"
	case *ast.DoWhileStatement:
		return "do-while"
	case *ast.ForStatement:
		return "for"
	case *ast.ForOfStatement:
		return "for-of"
	}
	return "for-in"
}

// branchStmt sends the open ends to where break or continue leads: the
// innermost loop or switch, or, with a label, the statement of that name.
func (b *builder) branchStmt(s *ast.BranchStatement) {
	b.flush()
	label := ""
	if s.Label != nil {
		label = s.Label.Name.String()
	}
	for i := len(b.scopes) - 1; i >= 0; i-- {
		sc := b.scopes[i]
		if label != "" && sc.label != label {
			continue
		}
		switch {
		case s.Token == token.BREAK && (label != "" || !sc.block):
			sc.breaks = append(sc.breaks, b.cur...)
		case s.Token == token.CONTINUE && sc.loop:
			sc.conts = append(sc.conts, b.cur...)
		default:
			continue
		}
		b.cur = nil
		return
	}
}

// labelled builds `name: statement`. A loop or switch takes the label for its
// own scope; any other statement becomes a block that `break name` leaves.
func (b *builder) labelled(s *ast.LabelledStatement) {
	label := s.Label.Name.String()
	switch s.Statement.(type) {
	case *ast.WhileStatement, *ast.DoWhileStatement, *ast.ForStatement, *ast.ForOfStatement, *ast.ForInStatement, *ast.SwitchStatement:
		b.pendingLabel = label
		b.stmt(s.Statement)
		b.pendingLabel = ""
		return
	}
	b.flush()
	sc := &scope{block: true, label: label}
	b.scopes = append(b.scopes, sc)
	b.stmt(s.Statement)
	b.flush()
	b.scopes = b.scopes[:len(b.scopes)-1]
	b.cur = append(b.cur, sc.breaks...)
}

// tryStmt draws a try. An empty catch is a script that says "go on whatever
// happens": nothing to show, the try body is part of the line. A catch that
// does something (draws a step, or breaks or continues the loop around it) is
// a branch "bei Fehler" ahead of the body, and every node that can fail inside
// the body has an "error" edge to what the catch does, so a path that went
// from a step into the catch has an edge to follow.
func (b *builder) tryStmt(s *ast.TryStatement) {
	b.flush()
	real := s.Catch != nil && (b.draws(func() { b.stmts(s.Catch.Body.List) }) || jumps(s.Catch.Body))
	tc := &tryCtx{hasFinally: s.Finally != nil}
	switch {
	case real:
		tc.mode = catchReal
	case s.Catch != nil:
		tc.mode = catchTransparent
	}
	b.tries = append(b.tries, tc)
	if !real {
		tc.inBody = true
		b.stmts(s.Body.List)
		tc.inBody = false
		b.cur = append(b.cur, tc.throws...)
	} else {
		n := b.newNode(kindBranch, labelCatch, labelCatch, s.Idx0(), s.Body.Idx0(), map[string]any{"kind": "try", "catch": true})
		b.g.Branches[n.ID] = []Arm{{Handle: "when:" + labelCatch, Label: labelCatch}, {Handle: "else"}}
		b.cur = []end{{node: n, handle: "else"}}
		start := len(b.g.Nodes)
		tc.inBody = true
		b.withOrder(0, func() { b.stmts(s.Body.List) })
		tc.inBody = false
		outs := b.cur
		catchIn := []end{{node: n, handle: "when:" + labelCatch}}
		for _, x := range b.g.Nodes[start:] {
			switch x.Type {
			case kindAgent, kindApproval, kindEffect, kindCode, kindWait, kindJoin:
				catchIn = append(catchIn, end{node: x, handle: "error", label: labelCatch})
			}
		}
		b.cur = append(catchIn, tc.throws...)
		b.withOrder(1, func() { b.stmts(s.Catch.Body.List) })
		b.cur = append(outs, b.cur...)
	}
	if s.Finally == nil {
		b.tries = b.tries[:len(b.tries)-1]
		return
	}
	// The finally runs on every way out of the try, including a return, so it
	// is drawn once, before the ends those returns lead to.
	normal := len(b.cur) > 0
	for _, p := range tc.pending {
		b.cur = append(b.cur, p.ends...)
	}
	if len(b.cur) > 0 {
		b.stmts(s.Finally.List)
	}
	b.tries = b.tries[:len(b.tries)-1]
	fin := b.cur
	for _, p := range tc.pending {
		b.cur = fin
		b.leave(p)
	}
	b.cur = nil
	if normal {
		b.cur = fin
	}
}

// jumps reports whether a block breaks or continues something: a catch that
// only does that is not empty, it changes where the script goes.
func jumps(blk *ast.BlockStatement) bool {
	found := false
	walkAST(reflect.ValueOf(blk), func(n ast.Node) bool {
		if isFunc(n) {
			return false
		}
		if _, ok := n.(*ast.BranchStatement); ok {
			found = true
		}
		return !found
	})
	return found
}

// leave ends the run at a return or throw, unless a try around it takes it
// first: its catch (a throw), or its finally (any exit), which must run
// before the end.
func (b *builder) leave(p pendingExit) {
	for i := len(b.tries) - 1; i >= 0; i-- {
		tc := b.tries[i]
		if p.throw && tc.inBody && tc.mode != catchNone {
			tc.throws = append(tc.throws, b.cur...)
			b.cur = nil
			return
		}
		if tc.hasFinally {
			p.ends = b.cur
			tc.pending = append(tc.pending, p)
			b.cur = nil
			return
		}
	}
	b.endNode(p.st, p.arg, p.cont, p.throw)
}

// ---- ends ----

// exit draws return and throw. A call that waits or acts in the result is
// drawn first, because it runs first; so is a pack function the result is
// the value of (`return createInvoice(k)`).
func (b *builder) exit(st ast.Statement, arg ast.Expression, throw bool) {
	b.flush()
	var cont *ast.CallExpression
	if arg != nil {
		top := topCall(arg)
		if top != nil && calleeName(top) == "continueAsNew" && !throw {
			cont = top
		}
		names := b.strongNames(arg, cont)
		switch {
		case len(names) > 0 && top != nil && cont == nil && strong(b.kindOf(top)) && len(names) == 1:
			b.step(top, b.kindOf(top), arg.Idx0(), b.end(arg))
		case len(names) > 0:
			b.nestedCode(arg.Idx0(), b.end(arg), names)
		case top != nil && cont == nil && b.kindOf(top) == callPack:
			b.step(top, callPack, arg.Idx0(), b.end(arg))
		}
	}
	b.leave(pendingExit{st: st, arg: arg, cont: cont, throw: throw})
}

func (b *builder) endNode(st ast.Statement, arg ast.Expression, cont *ast.CallExpression, throw bool) {
	label := labelEnd
	data := map[string]any{}
	// Falling off the end has no statement: it sits, zero-width, where the
	// author's code ends (just before the wrapper's closing line).
	from, to := b.codeEnd, b.codeEnd
	if st != nil {
		from, to = st.Idx0(), b.end(st)
	}
	switch {
	case cont != nil:
		label = labelContinue
		data["continue"] = true
		if len(cont.ArgumentList) > 0 {
			data["result"] = b.nodeText(cont.ArgumentList[0])
		}
	case arg != nil && throw:
		label = labelThrow
		data["throws"] = b.nodeText(arg)
	case arg != nil:
		data["result"] = b.nodeText(arg)
	}
	n := b.newNode(kindEnd, b.ordinal(kindEnd), label, from, to, data)
	if st != nil {
		b.codeSpan(from, to, n)
	}
	if cont != nil {
		b.anchorAt(cont, n)
	}
}
