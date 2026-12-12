package diagram

import (
	"fmt"
	"reflect"
	"strings"

	"github.com/dop251/goja/ast"
	"github.com/dop251/goja/file"
	"github.com/dop251/goja/token"
	"github.com/mind-vm/thinking-core/workflow/scriptcheck"
)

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
			g, err = nil, fmt.Errorf("the diagram could not be generated (internal error: %v)", r)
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
		g:    &Graph{Branches: map[string][]Arm{}},
		prog: prog, src: prog.File.Source(), base: prog.File.Base(), opt: o,
		ids: map[string]int{}, ords: map[string]int{}, byID: map[string]*Node{},
	}
	b.codeEnd = body.RightBrace - 1
	b.prepass(body)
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

// scope is the innermost loop or switch, what break and continue refer to.
type scope struct {
	loop          bool
	breaks, conts []end
}

// runAcc collects consecutive statements that call something the diagram has
// no name for, so a stretch of plain code is one box, not one per line.
type runAcc struct {
	first, last ast.Statement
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
	run    *runAcc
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

func (b *builder) text(from, to file.Idx) string {
	return b.src[int(from)-b.base : int(to)-b.base]
}

func (b *builder) nodeText(n ast.Node) string { return clip(b.text(n.Idx0(), n.Idx1())) }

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
		if isFunc(n) && !thunk[n] {
			b.g.opaque = append(b.g.opaque, span{b.pos(n.Idx0()), b.pos(n.Idx1())})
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
	if data == nil {
		data = map[string]any{}
	}
	data["label"] = label
	data["stage"] = b.stage
	data["src"] = b.srcOf(from, to)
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
	n := b.newNode(kindCode, b.ordinal(kindCode), labelProcessing, r.first.Idx0(), r.last.Idx1(), map[string]any{"calls": r.calls})
	b.codeSpan(r.first.Idx0(), r.last.Idx1(), n)
}

// snapshot and restore let the generator try something and take it back:
// a loop whose body draws nothing is code, not a loop, and that is known
// only after the body was walked.
type snapshot struct {
	nodes, edges, anchors, codes, warns int
	cur                                 []end
	ids, ords                           map[string]int
	run                                 *runAcc
	order, scopes, sig                  int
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
	return snapshot{len(b.g.Nodes), len(b.g.Edges), len(b.g.anchors), len(b.g.codes), len(b.g.Warnings),
		append([]end(nil), b.cur...), copyCounts(b.ids), copyCounts(b.ords), run, b.order, len(b.scopes), b.sig}
}

func (b *builder) restore(s snapshot) {
	for _, n := range b.g.Nodes[s.nodes:] {
		delete(b.byID, n.ID)
		delete(b.g.Branches, n.ID)
	}
	b.g.Nodes, b.g.Edges = b.g.Nodes[:s.nodes], b.g.Edges[:s.edges]
	b.g.anchors, b.g.codes, b.g.Warnings = b.g.anchors[:s.anchors], b.g.codes[:s.codes], b.g.Warnings[:s.warns]
	b.cur, b.ids, b.ords, b.run, b.order, b.scopes, b.sig = s.cur, s.ids, s.ords, s.run, s.order, b.scopes[:s.scopes], s.sig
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
	case "agent", "approve", "all", "race", "sleep", "continueAsNew", "stage":
		return name
	case "":
		return ""
	default:
		if b.opt.Effects[name] {
			return kindEffect
		}
		if b.opt.Packs[name] {
			return callPack
		}
	}
	return ""
}

// strong calls are the ones that wait or act on the world; unlike a plain
// call they must not hide inside another expression.
func strong(kind string) bool {
	switch kind {
	case "agent", "approve", "all", "race", "sleep", "continueAsNew", kindEffect:
		return true
	}
	return false
}

// countable is a call that makes a statement "processing": everything except
// the two helpers that exist for the diagram and the runtime.
func countable(c *ast.CallExpression) bool {
	n := calleeName(c)
	return n != "when" && n != "ms"
}

func (b *builder) calleeText(c *ast.CallExpression) string {
	if n := calleeName(c); n != "" {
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
		b.stmt(s.Statement)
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
		b.loop(s, nil, s.Body, false, s.Idx0(), s.Body.Idx0(), clip(b.text(s.Into.Idx0(), s.Into.Idx1())+" of "+b.text(s.Source.Idx0(), s.Source.Idx1())))
	case *ast.ForInStatement:
		b.loop(s, nil, s.Body, false, s.Idx0(), s.Body.Idx0(), clip(b.text(s.Into.Idx0(), s.Into.Idx1())+" in "+b.text(s.Source.Idx0(), s.Source.Idx1())))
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
		n := b.newNode(kindStage, name, name, top.Idx0(), top.Idx1(), nil)
		b.anchorAt(top, n)
		b.codeSpan(st.Idx0(), st.Idx1(), n)
		return n
	}
	nested := b.strongNames(st, top)
	switch {
	case top != nil && tk != "" && len(nested) == 0:
		b.flush()
		return b.step(top, tk, st.Idx0(), st.Idx1())
	case len(nested) > 0:
		names := nested
		if top != nil && strong(tk) {
			names = append([]string{calleeName(top)}, nested...)
		}
		return b.nestedCode(st.Idx0(), st.Idx1(), names)
	default:
		var names []string
		for _, c := range callsIn(st) {
			if countable(c) {
				names = append(names, b.calleeText(c))
			}
		}
		if len(names) > 0 {
			if b.run == nil {
				b.run = &runAcc{first: st}
			}
			b.run.last = st
			b.run.calls = appendUnique(b.run.calls, names...)
		}
	}
	return nil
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
		n = b.newNode(kindAgent, name, name, c.Idx0(), c.Idx1(), data)
	case "approve":
		role, _ := litString(c.ArgumentList[0])
		data := map[string]any{"role": role}
		if ttl := b.optionText(c, 2, "ttl"); ttl != "" {
			data["ttl"] = ttl
		}
		n = b.newNode(kindApproval, role, approvalLabel(role), c.Idx0(), c.Idx1(), data)
		b.g.Branches[n.ID] = []Arm{{Handle: "approved"}, {Handle: "rejected"}}
		b.cur = []end{{node: n, handle: "approved"}, {node: n, handle: "rejected"}}
	case "sleep":
		data := map[string]any{}
		if len(c.ArgumentList) > 0 {
			data["duration"] = b.nodeText(c.ArgumentList[0])
		}
		n = b.newNode(kindWait, b.ordinal(kindWait), labelWait, c.Idx0(), c.Idx1(), data)
	case "all", "race":
		return b.parallel(c, kind, from, to)
	case kindEffect:
		name := calleeName(c)
		n = b.newNode(kindEffect, name, name, c.Idx0(), c.Idx1(), map[string]any{"function": name})
	case callPack:
		name := calleeName(c)
		n = b.newNode(kindCode, name, name, c.Idx0(), c.Idx1(), map[string]any{"function": name})
	default:
		// A thunk's call that the diagram has no name for.
		n = b.newNode(kindCode, b.ordinal(kindCode), labelProcessing, c.Idx0(), c.Idx1(), map[string]any{"calls": []string{b.calleeText(c)}})
	}
	b.anchorAt(c, n)
	b.codeSpan(from, to, n)
	return n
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
	fork := b.newNode(kindFork, b.ordinal(kindFork), label, c.Idx0(), c.Idx1(), data)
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
				b.step(tc, k, arrow.Idx0(), arrow.Idx1())
			})
			outs = append(outs, b.cur...)
		}
	}
	if len(outs) == 0 {
		outs = []end{{node: fork, handle: "out"}}
	}
	b.cur = outs
	b.newNode(kindJoin, b.ordinal(kindJoin), labelJoin, c.Idx0(), c.Idx1(), map[string]any{"mode": mode})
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
		b.nestedCode(e.Idx0(), e.Idx1(), names)
	}
}

// ifStart finds the `if` keyword by looking back from the test: goja never
// fills IfStatement.If, so its Idx0 is 0 and would put the node at line 0.
func (b *builder) ifStart(s *ast.IfStatement) file.Idx {
	head := b.src[:int(s.Test.Idx0())-b.base]
	return file.Idx(strings.LastIndex(head, "if") + b.base)
}

func (b *builder) ifStmt(s *ast.IfStatement) {
	b.flush()
	label, cond, ok := whenParts(s.Test)
	if !ok {
		label = b.nodeText(s.Test)
	} else {
		b.condition(cond)
	}
	n := b.newNode(kindBranch, label, label, b.ifStart(s), s.Test.Idx1(), map[string]any{"kind": "if"})
	b.codeSpan(s.Test.Idx0(), s.Test.Idx1(), n)
	b.g.Branches[n.ID] = []Arm{{Handle: "when:" + label, Label: label}, {Handle: "else"}}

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
//	const ok = approve("finance", ...);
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
	switch x := cond.(type) {
	case *ast.Identifier:
		if x.Name.String() == name {
			handle = "approved"
		}
	case *ast.UnaryExpression:
		if id, isID := x.Operand.(*ast.Identifier); isID && x.Operator == token.NOT && !x.Postfix && id.Name.String() == name {
			handle = "rejected"
		}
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
	b.g.Branches[n.ID] = []Arm{{Handle: "approved"}, {Handle: "rejected"}}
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

// approvalDecl matches `const ok = approve(...)` (let and var alike).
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
	if !ok || !isCall || calleeName(call) != "approve" {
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
	n := b.newNode(kindBranch, label, label, s.Idx0(), s.Discriminant.Idx1(), map[string]any{"kind": "switch"})
	b.codeSpan(s.Discriminant.Idx0(), s.Discriminant.Idx1(), n)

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

	sc := &scope{}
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
// arm leaves; the end of the body (and every continue) goes back to the
// branch. A loop whose body draws nothing is not drawn: a counting loop in
// plain code is processing, and a box with an arrow into itself says nothing.
func (b *builder) loop(st ast.Statement, test ast.Expression, body ast.Statement, doWhile bool, from, headEnd file.Idx, name string) {
	pre := b.snap()
	b.flush()
	sc := &scope{loop: true}
	b.scopes = append(b.scopes, sc)
	var n *Node
	mk := func() {
		b.condition(test)
		n = b.newNode(kindBranch, name, name, from, headEnd, map[string]any{"kind": "loop", "loop": loopKind(st)})
		b.codeSpan(from, headEnd, n)
		b.g.Branches[n.ID] = []Arm{{Handle: "when:" + name, Label: name}, {Handle: "else"}}
	}
	var bodyNodes int
	var first *Node
	var sig0 int
	if doWhile {
		sig0 = b.sig
		start := len(b.g.Nodes)
		b.withOrder(0, func() { b.block(body) })
		bodyNodes = len(b.g.Nodes) - start
		if bodyNodes > 0 {
			first = b.g.Nodes[start]
		}
		b.cur = append(b.cur, sc.conts...)
		mk()
		if first != nil {
			b.addEdge(end{node: n, handle: "when:" + name}, first, true)
		}
	} else {
		mk()
		sig0 = b.sig
		b.cur = []end{{node: n, handle: "when:" + name}}
		start := len(b.g.Nodes)
		b.withOrder(0, func() { b.block(body) })
		bodyNodes = len(b.g.Nodes) - start
		for _, e := range append(append([]end(nil), b.cur...), sc.conts...) {
			if e.node != n {
				b.addEdge(e, n, true)
			}
		}
	}
	b.scopes = b.scopes[:len(b.scopes)-1]
	if b.sig == sig0 {
		b.restore(pre)
		b.plain(st)
		return
	}
	b.cur = append([]end{{node: n, handle: "else"}}, sc.breaks...)
}

// plain counts a statement the diagram does not draw as processing.
func (b *builder) plain(st ast.Statement) {
	var names []string
	for _, c := range callsIn(st) {
		if countable(c) {
			names = append(names, b.calleeText(c))
		}
	}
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

func (b *builder) branchStmt(s *ast.BranchStatement) {
	b.flush()
	if s.Label != nil {
		b.g.Warnings = append(b.g.Warnings, fmt.Sprintf("Zeile %d: break/continue mit Sprungmarke wird wie ohne Sprungmarke gezeichnet.", b.pos(s.Idx0()).Line))
	}
	for i := len(b.scopes) - 1; i >= 0; i-- {
		sc := b.scopes[i]
		switch {
		case s.Token == token.BREAK:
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

func (b *builder) tryStmt(s *ast.TryStatement) {
	b.flush()
	catches := s.Catch != nil && b.draws(func() { b.stmts(s.Catch.Body.List) })
	if !catches {
		// An empty catch is a script that says "go on whatever happens":
		// nothing to show, so the try body is simply part of the line.
		b.stmts(s.Body.List)
	} else {
		n := b.newNode(kindBranch, labelCatch, labelCatch, s.Idx0(), s.Body.Idx0(), map[string]any{"kind": "try", "catch": true})
		b.g.Branches[n.ID] = []Arm{{Handle: "when:" + labelCatch, Label: labelCatch}, {Handle: "else"}}
		b.cur = []end{{node: n, handle: "else"}}
		b.withOrder(0, func() { b.stmts(s.Body.List) })
		outs := b.cur
		b.cur = []end{{node: n, handle: "when:" + labelCatch}}
		b.withOrder(1, func() { b.stmts(s.Catch.Body.List) })
		b.cur = append(outs, b.cur...)
	}
	if s.Finally != nil && !b.dead() {
		b.stmts(s.Finally.List)
	}
}

// ---- ends ----

// exit draws return and throw. A call that waits or acts in the result is
// drawn first, because it runs first.
func (b *builder) exit(st ast.Statement, arg ast.Expression, throw bool) {
	b.flush()
	var cont *ast.CallExpression
	if arg != nil {
		top := topCall(arg)
		if top != nil && calleeName(top) == "continueAsNew" && !throw {
			cont = top
		}
		if names := b.strongNames(arg, cont); len(names) > 0 {
			if top != nil && cont == nil && strong(b.kindOf(top)) && len(names) == 1 {
				b.step(top, b.kindOf(top), arg.Idx0(), arg.Idx1())
			} else {
				b.nestedCode(arg.Idx0(), arg.Idx1(), names)
			}
		}
	}
	b.endNode(st, arg, cont, throw)
}

func (b *builder) endNode(st ast.Statement, arg ast.Expression, cont *ast.CallExpression, throw bool) {
	label := labelEnd
	data := map[string]any{}
	// Falling off the end has no statement: it sits, zero-width, where the
	// author's code ends (just before the wrapper's closing line).
	from, to := b.codeEnd, b.codeEnd
	if st != nil {
		from, to = st.Idx0(), st.Idx1()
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
