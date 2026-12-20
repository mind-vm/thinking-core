package diagram

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/workflow/scriptcheck"
)

// pinsCompatible is Flowit's rule (blueprint.md: Regeln) over PinTypes.
func pinsCompatible(src, dst string) bool {
	if src == "exec" || dst == "exec" {
		return src == dst
	}
	if src == dst || src == "any" || dst == "any" {
		return true
	}
	for _, t := range PinTypes() {
		if t.ID == dst {
			for _, a := range t.Accepts {
				if a == src {
					return true
				}
			}
		}
	}
	return false
}

// blueprintInvariants is what holds for the Blueprint of every script the
// check accepts: the exec half is the diagram, id for id, and every wire is a
// wire Flowit would accept.
func blueprintInvariants(g *Graph, bp *Blueprint) []string {
	var bad []string
	add := func(f string, a ...any) { bad = append(bad, fmt.Sprintf(f, a...)) }

	byID := map[string]*BPNode{}
	var flowIDs []string
	for i := range bp.Nodes {
		n := &bp.Nodes[i]
		if byID[n.ID] != nil {
			add("duplicate node %s", n.ID)
		}
		byID[n.ID] = n
		if !strings.HasPrefix(n.ID, "#") && n.Type != FrameType {
			flowIDs = append(flowIDs, n.ID)
		}
		seen := map[string]bool{}
		for _, p := range n.Data.Pins {
			if seen[p.ID] {
				add("%s: duplicate pin %s", n.ID, p.ID)
			}
			seen[p.ID] = true
			if p.Kind != "source" && p.Kind != "target" {
				add("%s.%s: kind %q", n.ID, p.ID, p.Kind)
			}
		}
	}
	// (a) the exec half is the diagram.
	if got, want := strings.Join(flowIDs, "\n"), strings.Join(nodeIDs(g), "\n"); got != want {
		add("exec nodes differ from the diagram:\n%s\nwant\n%s", got, want)
	}
	for _, gn := range g.Nodes {
		n := byID[gn.ID]
		if n == nil {
			continue
		}
		if n.Data.Kind != gn.Type {
			add("%s: kind %s, diagram says %s", gn.ID, n.Data.Kind, gn.Type)
		}
		if (n.Layout == nil) != (gn.Layout == nil) || (n.Layout != nil && *n.Layout != *gn.Layout) {
			add("%s: layout differs", gn.ID)
		}
	}
	var execEdges []Edge
	ids := map[string]bool{}
	wired := map[string]int{}    // target pin -> data edges
	outEdges := map[string]int{} // exec source pin -> edges
	data := map[string][]string{}
	for _, e := range bp.Edges {
		if ids[e.ID] {
			add("duplicate edge %s", e.ID)
		}
		ids[e.ID] = true
		isData := strings.HasPrefix(e.ID, "d:")
		if !isData {
			execEdges = append(execEdges, e)
		}
		s, t := byID[e.Source], byID[e.Target]
		if s == nil || t == nil {
			add("edge %s leaves the document", e.ID)
			continue
		}
		sp, tp := s.pin(e.SourceHandle), t.pin(e.TargetHandle)
		if sp == nil || tp == nil {
			add("edge %s: no pin at an end", e.ID)
			continue
		}
		if sp.Kind != "source" || tp.Kind != "target" {
			add("edge %s: wrong pin kinds", e.ID)
		}
		if !pinsCompatible(sp.DataType, tp.DataType) {
			add("edge %s: %s into %s", e.ID, sp.DataType, tp.DataType)
		}
		if (sp.DataType == "exec") == isData {
			add("edge %s: exec/data mismatch with its id", e.ID)
		}
		if isData {
			wired[e.Target+"\x00"+e.TargetHandle]++
			data[e.Source] = append(data[e.Source], e.Target)
			for _, f := range t.Data.Fields {
				if f.Pin == e.TargetHandle {
					add("%s: field on wired pin %s", e.Target, f.Pin)
				}
			}
		} else {
			outEdges[e.Source+"\x00"+e.SourceHandle]++
		}
	}
	// The exec edges are the diagram's, field for field.
	if len(execEdges) != len(g.Edges) {
		add("%d exec edges, diagram has %d", len(execEdges), len(g.Edges))
	} else {
		for i, e := range g.Edges {
			if x := execEdges[i]; x != *e {
				add("exec edge %d: %+v vs %+v", i, x, *e)
			}
		}
	}
	for k, c := range wired {
		if c > 1 {
			add("input %q has %d wires", k, c)
		}
	}
	for k, c := range outEdges {
		node, pin, _ := strings.Cut(k, "\x00")
		p := byID[node].pin(pin)
		limit := 1
		if p.MaxConnections > 0 {
			limit = p.MaxConnections
		}
		if c > limit {
			add("%s.%s: %d edges, maxConnections %d", node, pin, c, limit)
		}
		if byID[node].Data.Kind == kindFork && p.MaxConnections != c {
			add("fork %s: maxConnections %d, %d branches", node, p.MaxConnections, c)
		}
	}
	// No cycle of data wires.
	state := map[string]int{}
	var visit func(id string) bool
	visit = func(id string) bool {
		switch state[id] {
		case 1:
			return false
		case 2:
			return true
		}
		state[id] = 1
		for _, t := range data[id] {
			if !visit(t) {
				return false
			}
		}
		state[id] = 2
		return true
	}
	for id := range data {
		if !visit(id) {
			add("a cycle of data wires through %s", id)
			break
		}
	}
	// Fields and values sit on input pins that exist; a bind names a node the
	// diagram has.
	gids := map[string]bool{}
	for _, id := range nodeIDs(g) {
		gids[id] = true
	}
	for i := range bp.Nodes {
		n := &bp.Nodes[i]
		for _, f := range n.Data.Fields {
			if p := n.pin(f.Pin); p == nil || p.Kind != "target" || p.DataType == "exec" {
				add("%s: field on %q is not an input pin", n.ID, f.Pin)
			}
		}
		for pin := range n.Data.Values {
			if p := n.pin(pin); p == nil || p.Kind != "target" {
				add("%s: value for %q, no input pin", n.ID, pin)
			}
		}
		for pin, bd := range n.Data.Bind {
			if !gids[bd.Node] || n.pin(pin) == nil {
				add("%s: bind %s -> %+v is dangling", n.ID, pin, bd)
			}
		}
		if strings.HasPrefix(n.ID, "#") && n.Data.Kind == "" {
			add("%s: no kind", n.ID)
		}
	}
	return append(bad, frameInvariants(g, bp)...)
}

// frameInvariants: one frame per stage, in the order of the code and before
// every other node; each flow node in a stage is in its frame, a data node in
// the frame of the one stage it feeds, the input and a node outside every
// stage in none; no parentId names anything but a frame. Flow nodes are
// checked against the Graph, not frames(). The rule for data nodes follows
// the same data wires as frames() does, so it guards against regressions
// rather than a shared mistake; the independent checks are the hand-written
// tests (TestBlueprintFramesLead, ...SharedValue, ...RepeatedStage) and the
// weaker property at the end: a data node in a frame feeds only that frame.
func frameInvariants(g *Graph, bp *Blueprint) []string {
	var bad []string
	add := func(f string, a ...any) { bad = append(bad, fmt.Sprintf(f, a...)) }
	var stages []string
	for _, gn := range g.Nodes {
		if st, _ := gn.Data["stage"].(string); st != "" && !slices.Contains(stages, st) {
			stages = append(stages, st)
		}
	}
	var frames []string
	byID := map[string]*BPNode{}
	for i := range bp.Nodes {
		n := &bp.Nodes[i]
		byID[n.ID] = n
		if n.Type == FrameType {
			if i != len(frames) {
				add("frame %s at %d, after a node that is none", n.ID, i)
			}
			frames = append(frames, n.ID)
			if n.ParentID != "" || len(n.Data.Pins) > 0 || n.Position != (Position{}) {
				add("frame %s: parent, pins or position", n.ID)
			}
			if !slices.Contains(frameColors, n.Data.Color) {
				add("frame %s: colour %q", n.ID, n.Data.Color)
			}
		}
	}
	var want []string
	for _, st := range stages {
		want = append(want, FrameID(st))
	}
	if !slices.Equal(frames, want) {
		add("frames %v, stages say %v", frames, want)
	}
	for i := range bp.Nodes {
		n := &bp.Nodes[i]
		if n.ParentID != "" {
			if p := byID[n.ParentID]; p == nil || p.Type != FrameType {
				add("%s: parentId %s is no frame", n.ID, n.ParentID)
			}
		}
	}
	for _, gn := range g.Nodes {
		st, _ := gn.Data["stage"].(string)
		if n := byID[gn.ID]; n != nil {
			if w := map[bool]string{true: FrameID(st), false: ""}[st != ""]; n.ParentID != w {
				add("%s: parentId %q, want %q", n.ID, n.ParentID, w)
			}
		}
	}
	feeds := map[string][]string{}
	for _, e := range bp.Edges {
		if strings.HasPrefix(e.ID, "d:") {
			feeds[e.Source] = append(feeds[e.Source], e.Target)
		}
	}
	var reach func(id string, into map[string]bool)
	reach = func(id string, into map[string]bool) {
		if !strings.HasPrefix(id, "#") {
			into[byID[id].Data.Stage] = true
			return
		}
		for _, t := range feeds[id] {
			reach(t, into)
		}
	}
	for i := range bp.Nodes {
		n := &bp.Nodes[i]
		if !strings.HasPrefix(n.ID, "#") {
			continue
		}
		s := map[string]bool{}
		reach(n.ID, s)
		w := ""
		if n.Data.Kind != dataInput && len(s) == 1 {
			for st := range s {
				if st != "" {
					w = FrameID(st)
				}
			}
		}
		if n.ParentID != w {
			add("%s: parentId %q, feeds stages %v, want %q", n.ID, n.ParentID, s, w)
		}
	}
	// Independent of the prefix rule above: a data wire out of a framed data
	// node ends in a node of the same frame.
	for _, e := range bp.Edges {
		src, dst := byID[e.Source], byID[e.Target]
		if src == nil || dst == nil || !strings.HasPrefix(src.ID, "#") || src.ParentID == "" {
			continue
		}
		if dst.ParentID != src.ParentID {
			add("%s in %s feeds %s in %q", src.ID, src.ParentID, dst.ID, dst.ParentID)
		}
	}
	return bad
}

// Every script the check accepts yields a Blueprint that holds the invariants
// and that Flowit's schema accepts.
func TestBlueprintCorpusInvariants(t *testing.T) {
	for name, code := range corpus(t) {
		t.Run(name, func(t *testing.T) {
			g := gen(t, code)
			bp, err := BlueprintOf(code, opts)
			if err != nil {
				t.Fatalf("a script the check accepts has no Blueprint: %v\n%s", err, code)
			}
			if bad := blueprintInvariants(g, bp); len(bad) > 0 {
				t.Fatalf("%s\n%s", strings.Join(bad, "\n"), code)
			}
			if err := validateBlueprint(t, bp); err != nil {
				t.Fatalf("not valid FlowJSON: %v", err)
			}
			again, _ := BlueprintOf(code, opts)
			a, _ := json.Marshal(bp.Envelope(Meta{}))
			b, _ := json.Marshal(again.Envelope(Meta{}))
			if string(a) != string(b) {
				t.Error("two runs differ")
			}
		})
	}
}

// FuzzBlueprint holds the projection to the same contract on arbitrary
// scripts: a script the check accepts has a Blueprint, whose exec half is the
// diagram and whose wires are ones Flowit takes.
func FuzzBlueprint(f *testing.F) {
	for _, code := range nonASCIISeeds {
		f.Add(code)
	}
	for _, code := range seedScripts(f) {
		f.Add(code)
	}
	for _, code := range signalScripts {
		f.Add(code)
	}
	for _, code := range deadlineScripts {
		f.Add(code)
	}
	agents := map[string]bool{"klassifizieren": true, "anschreiben": true}
	f.Fuzz(func(t *testing.T, code string) {
		if scriptcheck.CheckWorkflow(code, agents) != nil {
			return
		}
		g, err := Generate(code, opts)
		if err != nil {
			t.Fatalf("accepted by the check, refused by Generate: %v", err)
		}
		bp, err := BlueprintOf(code, opts)
		if err != nil {
			t.Fatalf("accepted by the check, no Blueprint: %v", err)
		}
		if bad := blueprintInvariants(g, bp); len(bad) > 0 {
			t.Fatalf("invariants broken: %v", bad)
		}
		if validateBlueprint(t, bp) != nil {
			t.Fatal("not valid FlowJSON")
		}
	})
}
