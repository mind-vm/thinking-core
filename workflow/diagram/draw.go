package diagram

import (
	"fmt"
	"strings"
)

// Draw derives the diagram of a script in another language than JavaScript. It
// follows the rules of Generate, so the same workflow has the same nodes, IDs
// and handles whatever it is written in; the edits of ADR-0037 are missing.
func Draw(s Script, o Options) (g *Graph, err error) {
	defer func() {
		if r := recover(); r != nil {
			g, err = nil, fmt.Errorf("%w: %v", ErrInternal, r)
		}
	}()
	d := drawer{&builder{
		g:   &Graph{Branches: map[string][]Arm{}, sites: map[string]*editSite{}, starts: map[string]int{}, Warnings: append([]string(nil), s.Warnings...)},
		opt: o, ids: map[string]int{}, ords: map[string]int{}, byID: map[string]*Node{},
	}}
	for _, o := range s.Opaque {
		d.g.opaque = append(d.g.opaque, span{o.From, o.To})
	}
	d.stmts(s.Body)
	if !d.dead() {
		d.end(&Stmt{Kind: StmtPlain, Span: Span{s.End, s.End}})
	}
	d.g.assignRanks()
	return d.g, nil
}

// drawer builds a graph from a Script with the parts of builder that know
// nothing of JavaScript.
type drawer struct{ *builder }

func (d drawer) node(kind, name, label string, at Span, data map[string]any) *Node {
	return d.addNode(kind, name, label, at.src(), data)
}

func (d drawer) code(at Span, n *Node) {
	d.g.codes = append(d.g.codes, codeSpan{span{at.From, at.To}, n.ID})
}

func (d drawer) anchor(c *Call, n *Node) {
	d.g.anchors = append(d.g.anchors, anchor{at: c.At, id: n.ID})
}

func (d drawer) when(at *Pos, n *Node, onTrue, onFalse string) {
	if at != nil {
		d.g.whens = append(d.g.whens, when{at: *at, When: When{Node: n.ID, True: onTrue, False: onFalse}})
	}
}

// flush turns the collected plain statements into one box.
func (d drawer) flush() {
	r := d.run
	if r == nil {
		return
	}
	d.run = nil
	d.code(r.span, d.node(kindCode, d.ordinal(kindCode), labelProcessing, r.span, map[string]any{"calls": r.calls}))
}

func (d drawer) draws(f func()) bool {
	s := d.snap()
	d.cur = []end{{node: &Node{ID: "\x00probe"}, handle: "out"}}
	f()
	d.flush()
	n := len(d.g.Nodes) > s.nodes
	d.restore(s)
	return n
}

// ---- calls ----

func strongCalls(calls []Call, skip *Call) []string {
	var names []string
	for _, c := range calls {
		if (skip == nil || c.At != skip.At) && strong(c.Kind) {
			names = append(names, c.Written)
		}
	}
	return names
}

func (d drawer) plain(at Span, calls []Call) {
	var names []string
	for _, c := range calls {
		if !c.Silent {
			names = append(names, c.Written)
		}
	}
	if len(names) == 0 {
		return
	}
	if d.run == nil {
		d.run = &runAcc{span: at}
	}
	d.run.span.To = at.To
	d.run.calls = appendUnique(d.run.calls, names...)
}

func (d drawer) nested(at Span, names []string) {
	d.flush()
	n := d.node(kindCode, d.ordinal(kindCode), labelProcessing, at, map[string]any{"calls": names})
	d.sig++
	d.code(at, n)
	d.g.Warnings = append(d.g.Warnings, warnNested(at.From.Line, strings.Join(names, ", ")))
}

func (d drawer) step(c *Call, at Span) *Node {
	var n *Node
	deadline := func(data map[string]any, key string) map[string]any {
		if c.Deadline != "" {
			data[key] = clip(c.Deadline)
		}
		return data
	}
	switch c.Kind {
	case CallStage:
		d.stage = c.Name
		n = d.node(kindStage, c.Name, c.Name, c.Span, nil)
	case CallAgent:
		data := map[string]any{"agent": c.Name}
		if s := d.opt.Agents[c.Name].Description; s != "" {
			data["description"] = s
		}
		n = d.node(kindAgent, c.Name, c.Name, c.Span, deadline(data, "timeout"))
	case CallApprove, CallReview:
		n = d.node(kindApproval, c.Name, approvalLabel(c.Name), c.Span, deadline(map[string]any{"role": c.Name}, "ttl"))
		waitData(n.Data, c.Remind, c.Postpone, c.Then)
		if c.Kind == CallReview {
			n.Data[reviewKey] = true
		}
		d.g.Branches[n.ID] = []Arm{{Handle: "approved"}, {Handle: "rejected"}}
		d.cur = []end{{node: n, handle: "approved"}, {node: n, handle: "rejected"}}
	case CallSignal:
		n = d.node(kindWait, "signal "+c.Name, signalLabel(c.Name), c.Span, deadline(map[string]any{"signal": c.Name}, "timeout"))
	case CallAll, CallRace:
		return d.parallel(c, at)
	case CallEffect:
		n = d.node(kindEffect, c.Name, c.Name, c.Span, map[string]any{"function": c.Name})
	case CallPack:
		n = d.node(kindCode, c.Name, c.Name, c.Span, map[string]any{"function": c.Name})
	default:
		n = d.node(kindCode, d.ordinal(kindCode), labelProcessing, c.Span, map[string]any{"calls": []string{c.Written}})
	}
	if len(c.Args) > 0 {
		args := make([]string, len(c.Args))
		for i, a := range c.Args {
			args[i] = clipLong(a)
		}
		n.Data["args"] = args
	}
	d.anchor(c, n)
	d.code(at, n)
	return n
}

func (d drawer) parallel(c *Call, at Span) *Node {
	label := labelForkAll
	if c.Kind == CallRace {
		label = labelForkRace
	}
	data := map[string]any{"mode": c.Kind}
	if c.Deadline != "" {
		data["timeout"] = clip(c.Deadline)
	}
	fork := d.node(kindFork, d.ordinal(kindFork), label, c.Span, data)
	d.anchor(c, fork)
	d.code(at, fork)
	var outs []end
	for i := range c.Branches {
		br := &c.Branches[i]
		d.cur = []end{{node: fork, handle: "out"}}
		d.withOrder(i, func() {
			n := d.step(&br.Call, br.Span)
			if br.Each != "" {
				n.Data["each"] = clip(br.Each)
			}
		})
		outs = append(outs, d.cur...)
	}
	if len(outs) == 0 {
		outs = []end{{node: fork, handle: "out"}}
	}
	d.cur = outs
	d.node(kindJoin, d.ordinal(kindJoin), labelJoin, c.Span, map[string]any{"mode": c.Kind})
	return fork
}

// ---- statements ----

func (d drawer) stmts(list []Stmt) {
	for i := 0; i < len(list) && !d.dead(); i++ {
		if i+1 < len(list) && d.foldApproval(&list[i], &list[i+1]) {
			i++
			continue
		}
		d.stmt(&list[i])
	}
	d.flush()
}

func (d drawer) stmt(s *Stmt) {
	switch s.Kind {
	case StmtPlain:
		d.simple(s)
	case StmtBlock:
		d.flush()
		d.stmts(s.Body)
	case StmtIf:
		d.ifStmt(s)
	case StmtSwitch:
		d.switchStmt(s)
	case StmtLoop:
		d.loop(s)
	case StmtTry:
		d.tryStmt(s)
	case StmtReturn, StmtThrow:
		d.exit(s)
	case StmtBreak, StmtContinue:
		d.flush()
		if len(d.scopes) > 0 {
			sc := d.scopes[len(d.scopes)-1]
			if s.Kind == StmtBreak {
				sc.breaks = append(sc.breaks, d.cur...)
			} else {
				sc.conts = append(sc.conts, d.cur...)
			}
		}
		d.cur = nil
	}
}

func (d drawer) simple(s *Stmt) *Node {
	names := strongCalls(s.Calls, s.Top)
	switch {
	case s.Top != nil && s.Top.Kind != CallPlain && len(names) == 0:
		d.flush()
		return d.step(s.Top, s.Span)
	case len(names) > 0:
		if s.Top != nil && strong(s.Top.Kind) {
			names = append([]string{s.Top.Written}, names...)
		}
		d.nested(s.Span, names)
	default:
		d.plain(s.Span, s.Calls)
	}
	return nil
}

// condition draws, before a branch, the waiting or acting calls in its
// condition: they run first, whatever it decides.
func (d drawer) condition(at Span, calls []Call) {
	if names := strongCalls(calls, nil); len(names) > 0 {
		d.nested(at, names)
	}
}

// arms draws the two ways out of an if and leaves their open ends.
func (d drawer) arms(first, second end, orders [2]int, body, els []Stmt) {
	d.cur = []end{first}
	d.withOrder(orders[0], func() { d.stmts(body) })
	outs := d.cur
	d.cur = []end{second}
	if len(els) > 0 {
		d.withOrder(orders[1], func() { d.stmts(els) })
	}
	d.cur = append(outs, d.cur...)
}

// say adds what the code compares to a node that shows only a label.
func say(n *Node, t *Test) {
	if t.Condition != "" {
		n.Data["condition"] = clipLong(t.Condition)
	}
}

// clipLong is clip for text that is read and not part of an ID.
func clipLong(s string) string {
	return clipRunes(strings.Join(strings.Fields(s), " "), 300)
}

func (d drawer) ifStmt(s *Stmt) {
	d.flush()
	if d.askingIf(s) {
		return
	}
	d.condition(s.Test.Span, s.Test.Calls)
	label := clip(s.Test.Label)
	n := d.node(kindBranch, label, label, s.Head, map[string]any{"kind": "if"})
	say(n, &s.Test)
	d.code(s.Test.Span, n)
	d.g.Branches[n.ID] = []Arm{{Handle: "when:" + label, Label: label}, {Handle: "else"}}
	d.when(s.Test.When, n, "when:"+label, "else")
	d.arms(end{node: n, handle: "when:" + label}, end{node: n, handle: "else"}, [2]int{0, 1}, s.Body, s.Else)
}

// answerOf is what an if has to ask for to be the question a answers: the name
// itself for approve(), its field approved for review().
func answerOf(a *Stmt) string {
	if a.Top.Kind == CallReview {
		return a.Sets + ".approved"
	}
	return a.Sets
}

// foldApproval draws an approval and the if that asks for its answer as one
// box with the approval's own two ways out.
func (d drawer) foldApproval(a, s *Stmt) bool {
	if a.Kind != StmtPlain || a.Top == nil || (a.Top.Kind != CallApprove && a.Top.Kind != CallReview) || a.Sets == "" || len(strongCalls(a.Calls, a.Top)) > 0 ||
		s.Kind != StmtIf || s.Test.When == nil || s.Test.Var != answerOf(a) {
		return false
	}
	d.flush()
	d.approvalArms(d.step(a.Top, a.Span), s)
	return true
}

// askingIf draws an if whose condition is the approval itself as the box
// foldApproval draws.
func (d drawer) askingIf(s *Stmt) bool {
	if s.Test.Asks == nil || s.Test.When == nil || len(strongCalls(s.Test.Calls, s.Test.Asks)) > 0 {
		return false
	}
	d.approvalArms(d.step(s.Test.Asks, s.Test.Span), s)
	return true
}

// approvalArms draws the two ways of an if that asks for the answer of the
// approval n.
func (d drawer) approvalArms(n *Node, s *Stmt) {
	handle, other, orders := "approved", "rejected", [2]int{0, 1}
	if s.Test.Not {
		handle, other, orders = "rejected", "approved", [2]int{1, 0}
	}
	label := clip(s.Test.Label)
	n.Data["when"] = label
	d.when(s.Test.When, n, handle, other)
	d.arms(end{node: n, handle: handle, label: label}, end{node: n, handle: other}, orders, s.Body, s.Else)
}

func (d drawer) switchStmt(s *Stmt) {
	d.flush()
	d.condition(s.Test.Span, s.Test.Calls)
	for _, c := range s.Cases {
		d.condition(c.Span, c.Calls)
	}
	label := clip(s.Test.Label)
	n := d.node(kindBranch, label, label, s.Head, map[string]any{"kind": "switch"})
	say(n, &s.Test)
	d.code(s.Test.Span, n)
	d.when(s.Test.When, n, "", "")
	var arms []Arm
	var outs []end
	open := true
	for i, c := range s.Cases {
		if len(c.Calls) > 0 {
			d.code(c.Span, n)
		}
		handle := "else"
		if c.Default {
			open = false
		} else {
			handle = "when:" + clip(c.Label)
			arms = append(arms, Arm{Handle: handle, Label: clip(c.Label)})
		}
		d.cur = []end{{node: n, handle: handle}}
		d.withOrder(i, func() { d.stmts(c.Body) })
		outs = append(outs, d.cur...)
	}
	d.g.Branches[n.ID] = append(arms, Arm{Handle: "else"})
	if open {
		outs = append(outs, end{node: n, handle: "else"})
	}
	d.cur = outs
}

// loop draws a loop as builder.loop does: a branch whose "when" arm is the
// body, or plain processing if nothing in it is worth a box.
func (d drawer) loop(s *Stmt) {
	if s.Test.Once {
		d.flush()
		d.condition(s.Test.Span, s.Test.Calls)
	}
	pre := d.snap()
	d.flush()
	sc := &scope{loop: true}
	d.scopes = append(d.scopes, sc)
	first, sig := len(d.g.Nodes), d.sig
	if !s.Test.Once {
		d.condition(s.Test.Span, s.Test.Calls)
	}
	waits := d.sig > sig
	name := clip(s.Test.Label)
	n := d.node(kindBranch, name, name, s.Head, map[string]any{"kind": "loop", "loop": s.Loop})
	say(n, &s.Test)
	d.code(s.Head, n)
	d.g.Branches[n.ID] = []Arm{{Handle: "when:" + name, Label: name}}
	if !s.Test.Always {
		d.g.Branches[n.ID] = append(d.g.Branches[n.ID], Arm{Handle: "else"})
	}
	d.when(s.Test.When, n, "when:"+name, "else")
	head := d.g.Nodes[first]
	sig = d.sig
	d.cur = []end{{node: n, handle: "when:" + name}}
	d.withOrder(0, func() { d.stmts(s.Body) })
	drawn := waits || d.sig > sig
	for _, e := range append(append([]end(nil), d.cur...), sc.conts...) {
		if e.node != head {
			d.addEdge(e, head, true)
		}
	}
	d.scopes = d.scopes[:len(d.scopes)-1]
	if !drawn && !d.draws(func() { d.stmts(s.Else) }) {
		d.restore(pre)
		d.plain(s.Span, s.all(nil))
		return
	}
	d.cur = nil
	if !s.Test.Always {
		d.cur = []end{{node: n, handle: "else"}}
		if len(s.Else) > 0 {
			d.withOrder(1, func() { d.stmts(s.Else) })
		}
	}
	d.cur = append(d.cur, sc.breaks...)
}

// all lists the calls of a statement and of those in it.
func (s *Stmt) all(out []Call) []Call {
	out = append(append(out, s.Calls...), s.Test.Calls...)
	for _, c := range s.Cases {
		out = append(out, c.Calls...)
		for i := range c.Body {
			out = c.Body[i].all(out)
		}
	}
	lists := [][]Stmt{s.Body, s.Else, s.Finally}
	for _, h := range s.Handlers {
		lists = append(lists, h.Body)
	}
	for _, l := range lists {
		for i := range l {
			out = l[i].all(out)
		}
	}
	return out
}

func (s *Stmt) jumps() bool {
	if s.Kind == StmtBreak || s.Kind == StmtContinue {
		return true
	}
	lists := [][]Stmt{s.Body, s.Else, s.Finally}
	for _, c := range s.Cases {
		lists = append(lists, c.Body)
	}
	for _, h := range s.Handlers {
		lists = append(lists, h.Body)
	}
	for _, l := range lists {
		for i := range l {
			if l[i].jumps() {
				return true
			}
		}
	}
	return false
}

// tryStmt draws a try as builder.tryStmt does. Several handlers are several
// ways out, and Else runs after the body, where nothing is caught.
func (d drawer) tryStmt(s *Stmt) {
	d.flush()
	real := false
	for _, h := range s.Handlers {
		real = real || d.draws(func() { d.stmts(h.Body) })
		for i := range h.Body {
			real = real || h.Body[i].jumps()
		}
	}
	tc := &tryCtx{hasFinally: len(s.Finally) > 0}
	switch {
	case real:
		tc.mode = catchReal
	case len(s.Handlers) > 0:
		tc.mode = catchTransparent
	}
	d.tries = append(d.tries, tc)
	if !real {
		tc.inBody = true
		d.stmts(s.Body)
		tc.inBody = false
		if len(d.cur) > 0 {
			d.stmts(s.Else)
		}
		d.cur = append(d.cur, tc.throws...)
	} else {
		n := d.node(kindBranch, labelCatch, labelCatch, s.Head, map[string]any{"kind": "try", "catch": true})
		labels := make([]string, len(s.Handlers))
		var arms []Arm
		for i, h := range s.Handlers {
			labels[i] = labelCatch
			if len(s.Handlers) > 1 && h.Label != "" {
				labels[i] += ": " + clip(h.Label)
			}
			arms = append(arms, Arm{Handle: "when:" + labels[i], Label: labels[i]})
		}
		d.g.Branches[n.ID] = append(arms, Arm{Handle: "else"})
		d.cur = []end{{node: n, handle: "else"}}
		start := len(d.g.Nodes)
		tc.inBody = true
		d.withOrder(0, func() { d.stmts(s.Body) })
		tc.inBody = false
		var failing []*Node
		for _, x := range d.g.Nodes[start:] {
			switch x.Type {
			case kindAgent, kindApproval, kindEffect, kindCode, kindWait, kindJoin:
				failing = append(failing, x)
			}
		}
		if len(d.cur) > 0 && len(s.Else) > 0 {
			d.withOrder(0, func() { d.stmts(s.Else) })
		}
		outs := d.cur
		for i, h := range s.Handlers {
			d.cur = []end{{node: n, handle: "when:" + labels[i]}}
			for _, x := range failing {
				d.cur = append(d.cur, end{node: x, handle: "error", label: labels[i]})
			}
			d.cur = append(d.cur, tc.throws...)
			d.withOrder(1+i, func() { d.stmts(h.Body) })
			outs = append(outs, d.cur...)
		}
		d.cur = outs
	}
	if len(s.Finally) == 0 {
		d.tries = d.tries[:len(d.tries)-1]
		return
	}
	normal := len(d.cur) > 0
	for _, p := range tc.pending {
		d.cur = append(d.cur, p.ends...)
	}
	if len(d.cur) > 0 {
		d.stmts(s.Finally)
	}
	d.tries = d.tries[:len(d.tries)-1]
	fin := d.cur
	for _, p := range tc.pending {
		d.cur = fin
		d.leave(p.stmt)
	}
	d.cur = nil
	if normal {
		d.cur = fin
	}
}

// ---- ends ----

func (d drawer) exit(s *Stmt) {
	d.flush()
	cont := s.continues()
	names := strongCalls(s.Calls, cont)
	switch {
	case len(names) > 0 && s.Top != nil && cont == nil && strong(s.Top.Kind) && len(names) == 1:
		d.step(s.Top, s.Span)
	case len(names) > 0:
		d.nested(s.Span, names)
	case s.Top != nil && cont == nil && s.Top.Kind == CallPack:
		d.step(s.Top, s.Span)
	}
	d.leave(s)
}

// continues is the call that starts the next run, if the statement is one.
func (s *Stmt) continues() *Call {
	if s.Kind == StmtReturn && s.Top != nil && s.Top.Kind == CallContinue {
		return s.Top
	}
	return nil
}

func (d drawer) leave(s *Stmt) {
	for i := len(d.tries) - 1; i >= 0; i-- {
		tc := d.tries[i]
		if s.Kind == StmtThrow && tc.inBody && tc.mode != catchNone {
			tc.throws = append(tc.throws, d.cur...)
			d.cur = nil
			return
		}
		if tc.hasFinally {
			tc.pending = append(tc.pending, pendingExit{ends: d.cur, stmt: s})
			d.cur = nil
			return
		}
	}
	d.end(s)
}

func (d drawer) end(s *Stmt) {
	label, data := labelEnd, map[string]any{}
	cont := s.continues()
	switch {
	case cont != nil:
		label = labelContinue
		data["continue"] = true
		if cont.Next != "" {
			data["result"] = clip(cont.Next)
		}
	case s.Kind == StmtThrow:
		label = labelThrow
		if s.Text != "" {
			data["throws"] = clip(s.Text)
		}
	case s.Text != "":
		data["result"] = clip(s.Text)
	}
	n := d.node(kindEnd, d.ordinal(kindEnd), label, s.Span, data)
	if s.Kind != StmtPlain {
		d.code(s.Span, n)
	}
	if cont != nil {
		d.anchor(cont, n)
	}
}
