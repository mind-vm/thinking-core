package diagram

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// The Blueprint is a second projection of the same AST (ADR-0038): the exec
// half is the FlowJSON of Generate, node for node and edge for edge, with the
// handle names as pin ids; the data half holds only what analyzeDataflow
// proves. It lives beside Graph and not in it because a data node in the graph
// would reach everything that proves things about the graph: Apply's "only
// the announced nodes are new", Compare, Locate, coverage and the path replay
// of the live state, where a data node is a "node without an observable call".
//
// Ids: a Blueprint-only node starts with "#" and a data edge with "d:". Every
// FlowJSON id is "<stage>/<kind>:..." and escapeID encodes "#" in each part,
// so no flow id starts with "#" however a stage or label is spelled. A data
// node under a pin is "#" + the consumer's id + "#" + the pin: without the
// leading "#" the id of the node under argument 2 of a second notify would be
// the id of that notify ("x/effect:notify#2").

// BlueprintVersion is the version of the pin ids, the data node ids and
// data.bind; DiagramVersion stays the version of the exec half. A consumer
// that stored a pin id reads only the same BlueprintVersion.
const BlueprintVersion = 1

// PinType is a pin type id with what its input takes. It is not part of the
// document (Flowit's schema says so too): the host passes it to the blueprint
// plugin.
type PinType struct {
	ID      string   `json:"id"`
	Label   string   `json:"label,omitempty"`
	Accepts []string `json:"accepts,omitempty"`
}

// PinTypes are the types the Blueprint uses. Every data type accepts every
// other: the script is JavaScript, a number is a valid condition and a string
// a valid duration to the runtime, and a pin that refused the wire the code
// has would make the diagram contradict the code. The types colour the pins.
func PinTypes() []PinType {
	data := []string{"any", "boolean", "number", "string", "duration", "object", "array"}
	labels := map[string]string{"any": "Beliebig", "boolean": "Wahr/Falsch", "number": "Zahl", "string": "Text",
		"duration": "Dauer", "object": "Objekt", "array": "Liste"}
	out := []PinType{{ID: "exec", Label: "Ablauf"}}
	for _, id := range data {
		var acc []string
		for _, o := range data {
			if o != id {
				acc = append(acc, o)
			}
		}
		out = append(out, PinType{ID: id, Label: labels[id], Accepts: acc})
	}
	return out
}

// BPPin is one pin. The id is the handle id of the edges at it.
type BPPin struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"` // source | target
	DataType    string `json:"dataType"`
	Label       string `json:"label,omitempty"`
	Description string `json:"description,omitempty"`
	// MaxConnections is set where an exec output feeds several targets: with
	// Flowit's default of 1 one more connection in the editor would replace
	// all of them (measured in 0.6.2).
	MaxConnections int `json:"maxConnections,omitempty"`
}

// BPField is an inline editor at an unconnected input. Readonly and Hint say
// why an edit the diagram knows of is not offered; Initial is the value the
// code has, so a consumer can tell a changed field from an untouched one.
type BPField struct {
	Pin      string `json:"pin"`
	Kind     string `json:"kind"`
	Readonly bool   `json:"readonly,omitempty"`
	Hint     string `json:"hint,omitempty"`
	Initial  any    `json:"initial,omitempty"`
	Src      *Src   `json:"src,omitempty"`
}

// BPBind names the typed change (ADR-0037) a field submits: the op and the
// FlowJSON node whose data.edits offers it.
type BPBind struct {
	Op   string `json:"op"`
	Node string `json:"node"`
}

// BPAction is an edit of the node as a whole (not of a value), offered or
// refused.
type BPAction struct {
	Op        string   `json:"op"`
	Positions []string `json:"positions,omitempty"`
	Blocked   string   `json:"blocked,omitempty"`
	Hint      string   `json:"hint,omitempty"`
}

// BPData is the data of a blueprint node.
type BPData struct {
	Title       string            `json:"title"`
	Subtitle    string            `json:"subtitle,omitempty"`
	Color       string            `json:"color,omitempty"`
	Compact     bool              `json:"compact,omitempty"`
	Pins        []BPPin           `json:"pins"`
	Fields      []BPField         `json:"fields,omitempty"`
	Values      map[string]any    `json:"values,omitempty"`
	Bind        map[string]BPBind `json:"bind,omitempty"`
	Actions     []BPAction        `json:"actions,omitempty"`
	Kind        string            `json:"kind"`
	Stage       string            `json:"stage,omitempty"`
	Src         *Src              `json:"src,omitempty"`
	Ref         string            `json:"ref,omitempty"`
	Description string            `json:"description,omitempty"`
}

// BPNode is a node of the Blueprint: type "blueprint", or "comment" for the
// frame of a stage (FrameType).
type BPNode struct {
	ID       string   `json:"id"`
	Type     string   `json:"type"`
	Position Position `json:"position"`
	Data     BPData   `json:"data"`
	Layout   *Layout  `json:"layout,omitempty"`
	// ParentID is the frame the node belongs to. Flowit's layout arranges a
	// node inside the comment frame it names (FL-95); a node outside every
	// stage, and a value several stages read, has none.
	ParentID string `json:"parentId,omitempty"`
}

// FrameType is the Flowit node type of a stage's frame.
const FrameType = "comment"

// frameData is all a frame carries: Flowit's comment plugin reads title and
// color, and pins or a kind there would be a blueprint node's data on a node
// that is none.
type frameData struct {
	Title string `json:"title"`
	Color string `json:"color,omitempty"`
}

// MarshalJSON writes a frame's data as frameData, with zIndex -1 as Flowit's
// schema asks of a frame (the comment plugin draws it behind anyway; the
// document says so for every other reader, the SVG export included), and
// every other node as the struct says. A frame has no width or height: the
// layout sizes it to its members, and a made-up size would be a lie until it
// runs. The encoder does not escape HTML so that the caller's encoder
// decides it, as it did before this method existed: a blueprint node's bytes
// stay what they were under either setting.
func (n BPNode) MarshalJSON() ([]byte, error) {
	type plain BPNode
	var v any = plain(n)
	if n.Type == FrameType {
		v = struct {
			ID       string    `json:"id"`
			Type     string    `json:"type"`
			Position Position  `json:"position"`
			Data     frameData `json:"data"`
			ZIndex   int       `json:"zIndex"`
		}{n.ID, n.Type, n.Position, frameData{Title: n.Data.Title, Color: n.Data.Color}, -1}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// Blueprint is the document: FlowJSON version 1, loadable by Flowit's
// blueprint plugin.
type Blueprint struct {
	Version int      `json:"version"`
	Nodes   []BPNode `json:"nodes"`
	Edges   []Edge   `json:"edges"`
	// Warnings are for the customer, in German, with the line; none blocks.
	Warnings []string `json:"-"`
}

// BlueprintMeta is Meta plus the version of the Blueprint's own conventions.
type BlueprintMeta struct {
	Meta
	BlueprintVersion int `json:"blueprint_version"`
}

// BlueprintEnvelope is what the engine serves: meta beside the document, as
// Envelope does for the diagram.
type BlueprintEnvelope struct {
	Meta      BlueprintMeta `json:"meta"`
	Blueprint Blueprint     `json:"blueprint"`
}

// Envelope wraps the document for serving. The warnings of the diagram and of
// the Blueprint are one list.
func (b *Blueprint) Envelope(m Meta) BlueprintEnvelope {
	m.DiagramVersion = DiagramVersion
	m.Warnings = append([]string(nil), b.Warnings...)
	return BlueprintEnvelope{Meta: BlueprintMeta{Meta: m, BlueprintVersion: BlueprintVersion}, Blueprint: *b}
}

// WithoutEdits takes out everything that offers or refuses an edit: fields,
// binds, actions and the "Nicht änderbar" hints on pins and nodes. It is what
// the diagram does when it leaves data.edits out for a reader who may not
// edit; a refusal text left behind would explain an offer nobody makes.
func (b *Blueprint) WithoutEdits() {
	for i := range b.Nodes {
		d := &b.Nodes[i].Data
		d.Fields, d.Bind, d.Actions = nil, nil, nil
		if strings.HasPrefix(d.Description, bpNotEditable) {
			d.Description = ""
		}
		for j := range d.Pins {
			p := &d.Pins[j]
			if k := strings.Index(p.Description, bpNotEditable); k >= 0 {
				p.Description = strings.TrimSuffix(p.Description[:k], " | ")
			}
		}
	}
}

// BlueprintOf is the Blueprint of a workflow script. It runs Generate (so the
// code check too) and a second parse for the data flow; Graph and Generate are
// not changed by it.
func BlueprintOf(code string, o Options) (bp *Blueprint, err error) {
	defer func() {
		if r := recover(); r != nil {
			bp, err = nil, fmt.Errorf("%w: %v", ErrInternal, r)
		}
	}()
	g, err := Generate(code, o)
	if err != nil {
		return nil, err
	}
	df, err := analyzeDataflow(code, g)
	if err != nil {
		return nil, err
	}
	b := &bpBuild{g: g, df: df, o: o, byID: map[string]*BPNode{}, edgeSeen: map[string]bool{}, wired: map[string]bool{},
		lits: map[*BPNode]map[string]string{}, hasField: map[*BPNode]map[string]bool{},
		schemas: map[string]*outSchema{}, warned: map[string]bool{}, branchKind: map[string]string{}, folded: map[string]bool{}}
	return b.build(), nil
}

// outSchema is the output of the agent a node calls: the fields in the order
// the schema lists them.
type outSchema struct {
	fields []schemaField
	has    map[string]bool
}

type schemaField struct{ name, typ, desc string }

type lineWarn struct {
	line int
	text string
}

type bpBuild struct {
	g  *Graph
	df *dataFlow
	o  Options

	byID  map[string]*BPNode
	flow  []*BPNode
	extra []*BPNode // Blueprint-only nodes, in the order they were made

	edges    []Edge
	edgeSeen map[string]bool
	// wired are the input pins a wire ends at: Flowit hides a field there, so
	// a refusal cannot be shown as one.
	wired map[string]bool

	// lits are the literals written in place at a pin, by display text; a
	// pin that has no field shows its value in its label.
	lits     map[*BPNode]map[string]string
	hasField map[*BPNode]map[string]bool

	schemas    map[string]*outSchema
	warns      []lineWarn
	warned     map[string]bool
	branchKind map[string]string
	folded     map[string]bool
}

func (n *BPNode) pin(id string) *BPPin {
	for i := range n.Data.Pins {
		if n.Data.Pins[i].ID == id {
			return &n.Data.Pins[i]
		}
	}
	return nil
}

// addPin adds p unless the node has a pin of that id, and returns the pin.
func (n *BPNode) addPin(p BPPin) *BPPin {
	if q := n.pin(p.ID); q != nil {
		return q
	}
	n.Data.Pins = append(n.Data.Pins, p)
	return &n.Data.Pins[len(n.Data.Pins)-1]
}

func (n *BPNode) setValue(pin string, v any) {
	if n.Data.Values == nil {
		n.Data.Values = map[string]any{}
	}
	n.Data.Values[pin] = v
}

func (b *bpBuild) build() *Blueprint {
	for _, w := range b.g.whens {
		b.folded[w.Node] = true
	}
	b.flowNodes()
	b.producerPins()
	b.inputNode()
	for _, s := range b.df.sinks {
		host := b.byID[s.node]
		if host == nil || host.pin(s.pin) != nil {
			continue
		}
		bk := b.branchKind[s.node]
		host.addPin(BPPin{ID: s.pin, Kind: "target", DataType: inPinType(bk, s.pin),
			Label: inPinLabel(host.Data.Kind, bk, s.pin), Description: where(s.expr.src, s.expr.text)})
		b.attach(s.expr, host, s.pin, s.node)
	}
	b.applyEdits()
	b.finish()

	bp := &Blueprint{Version: 1, Nodes: []BPNode{}, Edges: b.edges}
	if bp.Edges == nil {
		bp.Edges = []Edge{}
	}
	// Frames first: Flowit draws a node over the ones before it, and a frame
	// is the background of its stage.
	bp.Nodes = append(bp.Nodes, b.frames()...)
	for _, n := range b.flow {
		bp.Nodes = append(bp.Nodes, *n)
	}
	for _, n := range b.extra {
		bp.Nodes = append(bp.Nodes, *n)
	}
	bp.Warnings = append([]string(nil), b.g.Warnings...)
	sort.SliceStable(b.warns, func(i, j int) bool { return b.warns[i].line < b.warns[j].line })
	for _, w := range b.warns {
		bp.Warnings = append(bp.Warnings, w.text)
	}
	return bp
}

// ---- frames ----

// frameColors are Flowit comment colours (its schema's enum; the stage node's
// "secondary" is not one). By position, so two neighbouring stages never share
// one; a frame's colour is not part of what a proposal compares.
var frameColors = []string{"blue", "green", "orange", "purple", "teal", "red"}

// FrameID is the id of the frame of a stage: "<stage>/frame". A flow id is
// "<stage>/<kind>:<name>" with "/" and ":" escaped in the stage, so its one
// unescaped "/" is followed by a ":" after the kind; "frame" has none, and a
// data node starts with "#". So no flow or data id is a frame id.
func FrameID(stage string) string { return escapeID(stage) + "/frame" }

// frames makes one comment node per stage, in the order of the code, and sets
// ParentID: a flow node belongs to the frame of its stage (the stage node too),
// a data node to the frame of the one stage everything it feeds lies in. The
// input belongs to the whole run and stays outside, as does a value read in
// two stages: inside one frame it would pull the other stage's wire across.
func (b *bpBuild) frames() []BPNode {
	var out []BPNode
	seen := map[string]bool{}
	for _, n := range b.flow {
		st := n.Data.Stage
		if st == "" {
			continue
		}
		n.ParentID = FrameID(st)
		if seen[st] {
			continue
		}
		seen[st] = true
		out = append(out, BPNode{ID: FrameID(st), Type: FrameType,
			Data: BPData{Title: st, Color: frameColors[len(out)%len(frameColors)]}})
	}
	// What a data node feeds, by the data wires out of it: a flow node is in
	// its stage, a data node in the stages of what it feeds in turn.
	feeds := map[string][]string{}
	for _, e := range b.edges {
		if strings.HasPrefix(e.ID, "d:") {
			feeds[e.Source] = append(feeds[e.Source], e.Target)
		}
	}
	memo := map[string]map[string]bool{}
	var stagesOf func(id string) map[string]bool
	stagesOf = func(id string) map[string]bool {
		if s, ok := memo[id]; ok {
			return s
		}
		memo[id] = nil // data wires have no cycle; this only stops a broken one
		s := map[string]bool{}
		if n := b.byID[id]; n != nil && !strings.HasPrefix(id, "#") {
			s[n.Data.Stage] = true
		} else {
			for _, t := range feeds[id] {
				for st := range stagesOf(t) {
					s[st] = true
				}
			}
		}
		memo[id] = s
		return s
	}
	for _, n := range b.extra {
		if n.Data.Kind == dataInput {
			continue
		}
		s := stagesOf(n.ID)
		if len(s) != 1 {
			continue
		}
		for st := range s {
			if st != "" {
				n.ParentID = FrameID(st)
			}
		}
	}
	return out
}

// ---- exec half ----

func (b *bpBuild) flowNodes() {
	// The ways out of a node are the handles its edges leave from, so a pin
	// exists exactly where the diagram has a line, and the arms a branch
	// announces (they all have one: invariants).
	handles := map[string][]string{}
	count := map[string]int{}
	for _, e := range b.g.Edges {
		k := e.Source + "\x00" + e.SourceHandle
		if count[k] == 0 {
			handles[e.Source] = append(handles[e.Source], e.SourceHandle)
		}
		count[k]++
	}
	labels := map[string]string{}
	for _, e := range b.g.Edges {
		if e.Label != "" {
			labels[e.Source+"\x00"+e.SourceHandle] = e.Label
		}
	}
	for _, n := range b.g.Nodes {
		label, _ := n.Data["label"].(string)
		bn := &BPNode{ID: n.ID, Type: "blueprint", Layout: n.Layout}
		d := &bn.Data
		d.Kind, d.Title, d.Color = n.Type, label, kindColor[n.Type]
		d.Stage, _ = n.Data["stage"].(string)
		if s, ok := n.Data["src"].(Src); ok {
			d.Src = &s
		}
		d.Subtitle = kindSubtitle[n.Type]
		bk, _ := n.Data["kind"].(string)
		if n.Type == kindBranch {
			b.branchKind[n.ID] = bk
			if s := branchSubtitle[bk]; s != "" {
				d.Subtitle = s
			}
		}
		if n.Type == kindAgent {
			if desc, _ := n.Data["description"].(string); desc != "" {
				d.Description = desc
			}
		}
		if n.Type == kindStage {
			d.Compact, d.Subtitle = true, bpFrame
		}
		bn.addPin(BPPin{ID: "in", Kind: "target", DataType: "exec"})

		var outs []string
		seen := map[string]bool{}
		add := func(h string) {
			if !seen[h] {
				seen[h] = true
				outs = append(outs, h)
			}
		}
		switch n.Type {
		case kindEnd:
		case kindApproval:
			add("approved")
			add("rejected")
		case kindBranch:
			for _, a := range b.g.Branches[n.ID] {
				add(a.Handle)
			}
		default:
			add("out")
		}
		for _, h := range handles[n.ID] {
			add(h)
		}
		// "error" last, as the diagram draws it: the happy path reads first.
		sort.SliceStable(outs, func(i, j int) bool { return outs[i] != "error" && outs[j] == "error" })
		arm := map[string]string{}
		for _, a := range b.g.Branches[n.ID] {
			arm[a.Handle] = a.Label
		}
		for _, h := range outs {
			p := BPPin{ID: h, Kind: "source", DataType: "exec", Label: execLabel(n.Type, bk, h, arm[h]),
				Description: labels[n.ID+"\x00"+h]}
			// A fork's branches share one handle; so would any other exec
			// output that two lines leave. The default of 1 would let one more
			// connection in the editor replace all of them.
			if c := count[n.ID+"\x00"+h]; c > 1 || (n.Type == kindFork && c == 1) {
				p.MaxConnections = c
			}
			bn.addPin(p)
		}
		b.byID[n.ID] = bn
		b.flow = append(b.flow, bn)
	}
	for _, e := range b.g.Edges {
		b.edges = append(b.edges, *e)
	}
}

// ---- data half ----

// producerPins gives each node a name can hold the output pins that say what
// it holds, in a fixed order: the pinned agent's schema fields as the schema
// lists them, "v:" (the whole value) where something can read it.
func (b *bpBuild) producerPins() {
	names := make([]string, 0, len(b.df.producers))
	for name := range b.df.producers {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		p := b.df.producers[name]
		n := b.byID[p.node]
		if n == nil {
			continue
		}
		switch n.Data.Kind {
		case kindAgent:
			b.agentPins(n)
		case kindApproval:
			if g := nodeByID(b.g, n.ID); g != nil && g.Data[reviewKey] != nil {
				if p.whole {
					b.out(n, "v:", "object", bpReviewed, "")
				}
			} else if !p.folded && !b.folded[n.ID] {
				b.out(n, "v:", "boolean", bpApproved, "")
			}
		case kindJoin:
			typ := "array"
			if m := b.mode(n.ID); m == "race" {
				typ = "any"
			}
			if p.whole {
				b.out(n, "v:", typ, bpResults, "")
			}
		case kindWait:
			if p.whole {
				b.out(n, "v:", "object", bpPayload, "null bei Fristablauf")
			}
		default:
			if p.whole {
				b.out(n, "v:", "any", bpResult, "")
			}
		}
	}
}

func (b *bpBuild) mode(id string) string {
	// A join has no mode of its own in the graph's lookups; its fork has.
	for _, n := range b.g.Nodes {
		if n.ID == id {
			m, _ := n.Data["mode"].(string)
			return m
		}
	}
	return ""
}

func (b *bpBuild) agentSchema(n *BPNode) *outSchema {
	if s, ok := b.schemas[n.ID]; ok {
		return s
	}
	var s *outSchema
	for _, g := range b.g.Nodes {
		if g.ID != n.ID {
			continue
		}
		name, _ := g.Data["agent"].(string)
		if fs, ok := outputFields(b.o.Agents[name].Output); ok {
			s = &outSchema{fields: fs, has: map[string]bool{}}
			for _, f := range fs {
				s.has[f.name] = true
			}
		}
	}
	b.schemas[n.ID] = s
	return s
}

func (b *bpBuild) agentPins(n *BPNode) {
	if s := b.agentSchema(n); s != nil {
		for _, f := range s.fields {
			desc := f.desc
			if desc == "" {
				desc = "Feld „" + f.name + "“ des Ausgabe-Schemas"
			}
			b.out(n, "v:"+f.name, f.typ, f.name, desc)
		}
		return
	}
	b.out(n, "v:", "object", bpResult, "")
}

func (b *bpBuild) out(n *BPNode, id, typ, label, desc string) *BPPin {
	return n.addPin(BPPin{ID: id, Kind: "source", DataType: typ, Label: label, Description: desc})
}

func (b *bpBuild) agentName(n *BPNode) string {
	for _, g := range b.g.Nodes {
		if g.ID == n.ID {
			s, _ := g.Data["agent"].(string)
			return s
		}
	}
	return ""
}

// inputNode is the producer of `input`: no exec, one output per field the
// script reads.
func (b *bpBuild) inputNode() {
	if len(b.df.inputs) == 0 {
		return
	}
	n := b.newData(inputNode, dataInput, bpInput, nil, "")
	n.Data.Subtitle = "Start des Ablaufs"
	for _, f := range b.df.inputs {
		label := f
		if f == "" {
			label = bpInputWhole
		}
		b.out(n, "v:"+f, "any", label, "")
	}
}

func (b *bpBuild) newData(id, kind, title string, src *Src, ref string) *BPNode {
	n := &BPNode{ID: id, Type: "blueprint", Data: BPData{Title: title, Kind: kind, Color: dataColor[kind], Compact: kind != dataInput, Src: src, Ref: ref}}
	b.byID[id] = n
	b.extra = append(b.extra, n)
	return n
}

// attach connects what feeds one input pin: a wire from where the value
// comes from, a data node for an operator, or the value written in place.
func (b *bpBuild) attach(e *expr, host *BPNode, pin, owner string) {
	if host.pin(pin) == nil {
		return
	}
	switch {
	case e.kind == exprLiteral || (e.kind == exprDuration && len(e.inputs) == 0):
		host.setValue(pin, literalValue(e))
		if b.lits[host] == nil {
			b.lits[host] = map[string]string{}
		}
		b.lits[host][pin] = e.value
	case e.kind == exprConst:
		c := b.df.consts[e.name]
		if c == nil {
			return
		}
		b.wire(b.constNode(c, owner), "v:", host, pin)
	case e.kind == exprVariable:
		v := b.df.variables[e.name]
		if v == nil {
			return
		}
		id := "#var:" + escapeID(e.name)
		n := b.byID[id]
		if n == nil {
			n = b.newData(id, dataVar, e.name, nil, owner)
			n.Data.Subtitle = bpVariable
			n.Data.Description = variableHint(v.lines)
			b.out(n, "v:", "any", "", "")
		}
		b.wire(n, "v:", host, pin)
	case e.kind == exprRef:
		b.reference(e, host, pin)
	default:
		b.operator(e, host, pin, owner)
	}
}

func (b *bpBuild) reference(e *expr, host *BPNode, pin string) {
	p := e.producer
	if p == nil || p.folded {
		// The question the approval asked is its two ways out; there is no
		// value to take a wire from.
		return
	}
	src := b.byID[p.node]
	if src == nil {
		return
	}
	id := "v:" + e.field
	if src.pin(id) == nil {
		typ, label := "any", e.field
		if e.field == "" {
			typ, label = "object", bpResult
		}
		b.out(src, id, typ, label, "")
	}
	if src.Data.Kind == kindAgent {
		b.checkSchema(src, e)
	}
	b.wire(src, id, host, pin)
	if e.rest != "" {
		if hp := host.pin(pin); hp != nil {
			hp.Description += " (liest weiter " + e.rest + ")"
		}
	}
}

// checkSchema warns, once per field, about a read the schema does not cover:
// the pin stays, because the code does read it.
func (b *bpBuild) checkSchema(agent *BPNode, e *expr) {
	if e.field == "" {
		return
	}
	key := agent.ID + "\x00" + e.field
	if b.warned[key] {
		return
	}
	text := e.name + "." + e.field
	if s := b.agentSchema(agent); s != nil {
		if !s.has[e.field] {
			b.warned[key] = true
			b.warns = append(b.warns, lineWarn{e.src.Line, warnNotInSchema(e.src.Line, text, b.agentName(agent))})
		}
		return
	}
	b.warned[key] = true
	b.warns = append(b.warns, lineWarn{e.src.Line, warnNoSchema(e.src.Line, text, b.agentName(agent))})
}

func (b *bpBuild) constNode(c *constant, owner string) *BPNode {
	id := "#const:" + escapeID(c.name)
	if n := b.byID[id]; n != nil {
		return n
	}
	src := c.src
	n := b.newData(id, dataConst, c.name, &src, owner)
	n.Data.Subtitle = displayLiteral(c.value)
	n.Data.Description = constHint(c.value)
	if c.duration {
		n.Data.Description = constHint("ms(\"" + c.value + "\")")
	}
	typ := literalType(c.value)
	if c.duration {
		typ = "duration"
	}
	b.out(n, "v:", typ, "", "")
	return n
}

func (b *bpBuild) operator(e *expr, host *BPNode, pin, owner string) {
	title := e.text
	switch e.kind {
	case exprCompare:
		title = e.op
	case exprNot:
		title = bpNot
	case exprAnd:
		title = bpAnd
	case exprOr:
		title = bpOr
	case exprDefault:
		title = bpDefaultNode
	case exprDuration:
		title = bpDurationNode
	}
	src := e.src
	dn := b.newData("#"+e.id, e.kind, title, &src, owner)
	typ := "any"
	switch e.kind {
	case exprCompare, exprNot, exprAnd, exprOr:
		typ = "boolean"
	case exprDuration:
		typ = "duration"
	}
	b.out(dn, "v:", typ, "", where(e.src, e.text))
	in := "any"
	if e.kind == exprNot || e.kind == exprAnd || e.kind == exprOr {
		in = "boolean"
	}
	for i, c := range e.inputs {
		label := clipRunes(c.text, 24)
		if e.kind == exprDefault {
			label = [...]string{bpValue, bpDefault}[min(i, 1)]
		}
		dn.addPin(BPPin{ID: "a:" + strconv.Itoa(i), Kind: "target", DataType: in, Label: label, Description: where(c.src, c.text)})
	}
	b.wire(dn, "v:", host, pin)
	for i, c := range e.inputs {
		b.attach(c, dn, "a:"+strconv.Itoa(i), owner)
	}
}

func clipRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

func (b *bpBuild) wire(src *BPNode, sp string, dst *BPNode, dp string) {
	id := "d:" + src.ID + "#" + sp + "->" + dst.ID + "#" + dp
	if b.edgeSeen[id] {
		return
	}
	b.edgeSeen[id] = true
	b.wired[dst.ID+"\x00"+dp] = true
	b.edges = append(b.edges, Edge{ID: id, Source: src.ID, SourceHandle: sp, Target: dst.ID, TargetHandle: dp})
}

// literalValue is the value a literal expression has, as JSON would hold it.
func literalValue(e *expr) any {
	if e.kind == exprDuration {
		return e.value
	}
	if strings.HasPrefix(e.text, "\"") || strings.HasPrefix(e.text, "'") || strings.HasPrefix(e.text, "`") {
		return e.value
	}
	return scalarValue(e.value)
}

func scalarValue(raw string) any {
	switch raw {
	case "true":
		return true
	case "false":
		return false
	case "null":
		return nil
	}
	if f, err := strconv.ParseFloat(raw, 64); err == nil {
		return f
	}
	return raw
}

func literalType(raw string) string {
	switch scalarValue(raw).(type) {
	case float64:
		return "number"
	case bool:
		return "boolean"
	case string:
		if strings.HasPrefix(raw, "\"") || strings.HasPrefix(raw, "'") || strings.HasPrefix(raw, "`") {
			return "string"
		}
	}
	return "any"
}

func displayLiteral(raw string) string {
	if len(raw) >= 2 && (raw[0] == '"' || raw[0] == '\'') && raw[len(raw)-1] == raw[0] {
		return raw[1 : len(raw)-1]
	}
	return raw
}

// ---- inline fields from data.edits ----

// applyEdits turns what the diagram offers (data.edits) into fields, so the
// view never guesses which field is which change (ADR-0038 D6).
func (b *bpBuild) applyEdits() {
	for _, n := range b.g.Nodes {
		m, _ := n.Data[editsKey].(map[string]any)
		if m == nil {
			continue
		}
		if t, ok := m[editSetThreshold].(map[string]any); ok {
			b.threshold(n, t)
		}
		if d, ok := m[editSetDeadline].(map[string]any); ok {
			b.deadline(n, d)
		}
		if a, ok := m[editAddApproval].(map[string]any); ok {
			bn := b.byID[n.ID]
			act := BPAction{Op: editAddApproval}
			if code, _ := a["blocked"].(string); code != "" {
				act.Blocked = code
				act.Hint, _ = a["reason"].(string)
			} else if ps, ok := a["positions"].([]string); ok {
				act.Positions = ps
			}
			bn.Data.Actions = append(bn.Data.Actions, act)
		}
	}
}

// field puts an inline editor on pin of host. A refusal stays visible as a
// read-only field with its reason: a value the customer sees but cannot
// change, with the why, is better than a pin that looks like it has none.
func (b *bpBuild) field(host *BPNode, pin, kind string, initial any, op, node string, edit map[string]any, src *Src) {
	// A constant two comparisons share is refused once per comparison; it is
	// one value, so it is one field (the first refusal says why).
	if b.hasField[host][pin] {
		return
	}
	if b.wired[host.ID+"\x00"+pin] {
		// A field on a wired pin is hidden. The refusal goes to the tooltip.
		b.refusal(host, pin, edit)
		return
	}
	f := BPField{Pin: pin, Kind: kind, Initial: initial, Src: src}
	if code, _ := edit["blocked"].(string); code != "" {
		f.Readonly = true
		f.Hint, _ = edit["reason"].(string)
	}
	host.Data.Fields = append(host.Data.Fields, f)
	if host.Data.Bind == nil {
		host.Data.Bind = map[string]BPBind{}
	}
	host.Data.Bind[pin] = BPBind{Op: op, Node: node}
	if initial != nil {
		host.setValue(pin, initial)
	}
	if b.hasField[host] == nil {
		b.hasField[host] = map[string]bool{}
	}
	b.hasField[host][pin] = true
}

// refusal says why an edit is not offered where no field can: in the tooltip
// of the pin, and on the node when a node (not a pin) is what is refused.
func (b *bpBuild) refusal(host *BPNode, pin string, edit map[string]any) {
	reason, _ := edit["reason"].(string)
	if code, _ := edit["blocked"].(string); code == "" || reason == "" {
		return
	}
	if p := host.pin(pin); p != nil && !strings.Contains(p.Description, reason) {
		if p.Description != "" {
			p.Description += " | "
		}
		p.Description += bpNotEditable + reason
	}
}

// constField is the field of a constant: its own input pin "v" holds it, the
// wire out of the constant to the consumer is untouched.
func (b *bpBuild) constField(name string, initial any, op, node string, edit map[string]any) {
	host := b.byID["#const:"+escapeID(name)]
	c := b.df.consts[name]
	if host == nil || c == nil {
		return
	}
	typ, kind := literalType(c.value), "number"
	if c.duration {
		typ, kind = "duration", "text"
	} else if typ != "number" {
		kind = "text"
	}
	if initial == nil {
		// A refusal without the number still shows the one the code has.
		initial = scalarValue(c.value)
		if c.duration {
			initial = c.value
		}
	}
	host.addPin(BPPin{ID: "v", Kind: "target", DataType: typ, Label: bpValue})
	s := c.src
	b.field(host, "v", kind, initial, op, node, edit, &s)
}

func (b *bpBuild) threshold(n *Node, t map[string]any) {
	var initial any
	if v, ok := t["value"].(float64); ok {
		initial = v
	}
	if cname, _ := t["const"].(string); cname != "" {
		b.constField(cname, initial, editSetThreshold, n.ID, t)
		return
	}
	s := b.df.sinkAt(n.ID, "a:cond")
	if s == nil {
		return
	}
	host := b.byID["#"+s.expr.id]
	if s.expr.kind != exprCompare || host == nil {
		// Not one comparison (&&, !): the refusal has no literal to sit on,
		// and the condition pin is wired. It is said at the pin and on the
		// node that holds the condition.
		b.refusal(b.byID[n.ID], "a:cond", t)
		if host != nil {
			if reason, _ := t["reason"].(string); reason != "" && t["blocked"] != nil {
				host.Data.Description = bpNotEditable + reason
			}
		}
		return
	}
	// The operand that is the number: the literal equal to the value, else
	// the first literal one.
	at := -1
	for i, in := range s.expr.inputs {
		if in.kind != exprLiteral {
			continue
		}
		if at < 0 {
			at = i
		}
		if f, ok := scalarValue(in.value).(float64); ok && initial != nil && f == initial {
			at = i
			break
		}
	}
	if at < 0 {
		return
	}
	in := s.expr.inputs[at]
	src := in.src
	if initial == nil {
		// Both sides literal (`3 > 2`): the edit has no value, the literal does.
		initial = scalarValue(in.value)
	}
	b.field(host, "a:"+strconv.Itoa(at), "number", initial, editSetThreshold, n.ID, t, &src)
}

func (b *bpBuild) deadline(n *Node, d map[string]any) {
	field, _ := d["field"].(string)
	s := b.df.sinkAt(n.ID, "a:"+field)
	if s == nil {
		// No deadline written: no pin, so no field for what is not there.
		return
	}
	var initial any
	if v, ok := d["value"].(string); ok {
		initial = v
	}
	root := s.expr
	switch {
	case root.kind == exprConst:
		b.constField(root.name, initial, editSetDeadline, n.ID, d)
	case root.kind == exprDefault && len(root.inputs) == 2 && root.inputs[1].kind == exprDuration && len(root.inputs[1].inputs) == 0:
		host := b.byID["#"+root.id]
		if host == nil {
			return
		}
		if p := host.pin("a:1"); p != nil {
			p.Label = bpDeadlineByDef
		}
		src := root.inputs[1].src
		b.field(host, "a:1", "text", initial, editSetDeadline, n.ID, d, &src)
	case root.kind == exprDuration && len(root.inputs) == 0:
		host := b.byID[n.ID]
		src := root.src
		b.field(host, "a:"+field, "text", initial, editSetDeadline, n.ID, d, &src)
	default:
		if code, _ := d["blocked"].(string); code != "" {
			src := root.src
			b.field(b.byID[n.ID], "a:"+field, "text", nil, editSetDeadline, n.ID, d, &src)
		}
	}
}

// finish shows a literal written in place where no field shows it: in the
// label of its pin, because a value only the code has is invisible otherwise.
func (b *bpBuild) finish() {
	nodes := append(append([]*BPNode(nil), b.flow...), b.extra...)
	for _, n := range nodes {
		// Flowit shows exec pins in the first row and inputs left of outputs;
		// the order here is the order it reads them in. Stable, so the order
		// within a group is the one the code gave.
		rank := func(p BPPin) int {
			r := 0
			if p.DataType != "exec" {
				r = 2
			}
			if p.Kind == "source" {
				r++
			}
			return r
		}
		sort.SliceStable(n.Data.Pins, func(i, j int) bool { return rank(n.Data.Pins[i]) < rank(n.Data.Pins[j]) })
		for pin, v := range b.lits[n] {
			if b.hasField[n][pin] {
				continue
			}
			p := n.pin(pin)
			if p == nil {
				continue
			}
			if p.Label == "" {
				p.Label = v
			} else {
				p.Label += ": " + v
			}
		}
	}
}

// ---- the output schema ----

// outputFields reads the property names of an output_schema in the order it
// lists them; a schema without properties names no pins.
func outputFields(raw json.RawMessage) ([]schemaField, bool) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, false
	}
	var out []schemaField
	for dec.More() {
		kt, err := dec.Token()
		key, _ := kt.(string)
		if err != nil {
			return nil, false
		}
		if key != "properties" {
			var skip json.RawMessage
			if dec.Decode(&skip) != nil {
				return nil, false
			}
			continue
		}
		if t, err := dec.Token(); err != nil || t != json.Delim('{') {
			return nil, false
		}
		for dec.More() {
			nt, err := dec.Token()
			name, _ := nt.(string)
			if err != nil {
				return nil, false
			}
			var p struct {
				Type        any    `json:"type"`
				Description string `json:"description"`
			}
			if dec.Decode(&p) != nil {
				return nil, false
			}
			out = append(out, schemaField{name: name, typ: schemaType(p.Type), desc: p.Description})
		}
		if _, err := dec.Token(); err != nil {
			return nil, false
		}
	}
	return out, len(out) > 0
}

func schemaType(t any) string {
	s, _ := t.(string)
	switch s {
	case "string", "boolean", "object", "array":
		return s
	case "number", "integer":
		return "number"
	}
	return "any"
}
