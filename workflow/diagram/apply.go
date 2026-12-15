package diagram

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// The edit operations a diagram offers (data.edits), by the name a caller
// passes in Edit.Op.
const (
	OpSetThreshold = editSetThreshold
	OpSetDeadline  = editSetDeadline
	OpAddApproval  = editAddApproval
)

// Refusal codes of Apply beyond the near misses a node already carries in
// data.edits (the Blocked* codes). A code is for a program to switch on; the
// message is for the person who must act on it.
const (
	CodeNoEdits          = "no_edits"
	CodeTooManyEdits     = "too_many_edits"
	CodeUnknownOp        = "unknown_op"
	CodeUnknownNode      = "unknown_node"
	CodeNotEditable      = "not_editable"
	CodeUnchanged        = "unchanged"
	CodeBadValue         = "bad_value"
	CodeBadDuration      = "bad_duration"
	CodeBadLabel         = "bad_label"
	CodeAmbiguousLabel   = "ambiguous_label"
	CodeBadPosition      = "bad_position"
	CodeUnknownRole      = "unknown_role"
	CodeBadDataFrom      = "bad_data_from"
	CodeDataScope        = "data_scope"
	CodeOnRejectRequired = "on_reject_required"
	CodeBadOnReject      = "bad_on_reject"
)

// MaxEdits is how many edits one call may carry: each is proven by a full
// regeneration, and a longer list is a different job than a customer's click.
const MaxEdits = 10

const (
	maxLabelBytes    = 200
	maxOnRejectBytes = 4 << 10
	maxRoleBytes     = 200
)

// Edit is one typed change, addressed by the id of a node of the diagram it
// was read from (ids after the previous edit of the same call).
type Edit struct {
	Op    string          `json:"op"`
	Node  string          `json:"node"`
	Value json.RawMessage `json:"value,omitempty"` // a number, or a duration string
	// Label is what a threshold change gives the branch, instead of rewriting
	// the number in the old label.
	Label    string          `json:"label,omitempty"`
	Position string          `json:"position,omitempty"` // before | after
	Role     string          `json:"role,omitempty"`
	TTL      string          `json:"ttl,omitempty"`
	DataFrom string          `json:"data_from,omitempty"` // an approval node
	OnReject json.RawMessage `json:"on_reject,omitempty"`
}

// EditLimits is what the code cannot know: the roles a tenant has and the
// longest deadline the engine accepts (workflow's own constants, passed in so
// diagram does not import workflow). A zero duration means no bound here; the
// engine refuses an over-long one when the script runs.
type EditLimits struct {
	Roles   []string
	MaxTTL  time.Duration // an approval's ttl
	MaxWait time.Duration // a signal timeout, a sleep, a parallel timeout
}

// Step is one applied edit, in the words a review shows.
type Step struct {
	Op    string `json:"op"`
	Node  string `json:"node"`
	Label string `json:"label"`
	Was   string `json:"was,omitempty"`
	Now   string `json:"now,omitempty"`
}

// Applied is the new code and what it did to the diagram.
type Applied struct {
	Code string `json:"code"`
	// Renamed maps the id a node had before the call to the one it has now,
	// for the nodes whose id moved (a label with the number in it is part of
	// a branch's id; a node of the same name pushes the old one to "#2").
	Renamed  map[string]string `json:"renamed"`
	Steps    []Step            `json:"steps"`
	Warnings []string          `json:"warnings"`
}

// EditError is a refusal of one edit, for the caller to show. Index is the
// place in the call's list.
type EditError struct {
	Index   int
	Node    string
	Code    string
	Message string
}

func (e *EditError) Error() string {
	return fmt.Sprintf("edit %d (%s): %s", e.Index, e.Code, e.Message)
}

func refusal(i int, node, code, format string, args ...any) *EditError {
	return &EditError{Index: i, Node: node, Code: code, Message: fmt.Sprintf(format, args...)}
}

// Apply carries out edits on code, in order and all or nothing. Each edit is
// resolved against the diagram the previous one produced, changes only the
// bytes of the value it names, and is proven by generating the diagram again:
// every node still there, nothing else added, the edited value reading back as
// asked. A splice that cannot be proven is not returned, whatever the reason.
//
// Each edit addresses the diagram as the edits before it left it, so a node id
// in edit n is an id of that graph, and Step.Node is the id the caller wrote
// for that edit. Renamed maps ids of the base diagram to ids of the final one.
//
// A refusal is an *EditError; ErrInternal means the rewrite itself failed its
// own proof, which is this package's fault and never the caller's.
func Apply(code string, o Options, edits []Edit, lim EditLimits) (res Applied, err error) {
	defer func() {
		if r := recover(); r != nil {
			res, err = Applied{}, fmt.Errorf("%w: the edit could not be applied safely (%v)", ErrInternal, r)
		}
	}()
	switch {
	case len(edits) == 0:
		return Applied{}, refusal(0, "", CodeNoEdits, "the call holds no edits; pass at least one")
	case len(edits) > MaxEdits:
		return Applied{}, refusal(MaxEdits, "", CodeTooManyEdits, "%d edits in one call; the most is %d. Split them into several calls.", len(edits), MaxEdits)
	}
	g, err := Generate(code, o)
	if err != nil {
		return Applied{}, err
	}
	// origin follows each node of the first diagram through the renames of
	// every edit, so the answer names the ids the caller has in hand.
	origin := make(map[string]string, len(g.Nodes))
	for _, n := range g.Nodes {
		origin[n.ID] = n.ID
	}
	out := Applied{Renamed: map[string]string{}, Steps: []Step{}, Warnings: []string{}}
	seen := map[string]bool{}
	cur := code
	for i, e := range edits {
		p, perr := plan(cur, g, e, i, lim)
		if perr != nil {
			return Applied{}, perr
		}
		next, ng, moved, cerr := commit(cur, g, o, p)
		if cerr != nil {
			return Applied{}, cerr
		}
		next2 := make(map[string]string, len(ng.Nodes))
		for oldID, newID := range moved {
			if first, ok := origin[oldID]; ok {
				next2[newID] = first
			}
		}
		origin = next2
		out.Steps = append(out.Steps, p.step)
		for _, w := range p.warn(next) {
			if !seen[w] {
				seen[w] = true
				out.Warnings = append(out.Warnings, w)
			}
		}
		cur, g = next, ng
	}
	for id, first := range origin {
		if id != first {
			out.Renamed[first] = id
		}
	}
	out.Code = cur
	return out, nil
}

// commit applies one planned edit and proves it by drawing the diagram again.
// Nothing leaves this function that has not passed the proof.
func commit(code string, g *Graph, o Options, p *planned) (string, *Graph, map[string]string, error) {
	next := splice(code, p.splices)
	ng, err := Generate(next, o)
	if err != nil {
		return "", nil, nil, fmt.Errorf("%w: the edit could not be applied safely (the result does not parse: %v)", ErrInternal, err)
	}
	moved, why := prove(g, ng, p)
	if why != "" {
		return "", nil, nil, fmt.Errorf("%w: the edit could not be applied safely (%s)", ErrInternal, why)
	}
	return next, ng, moved, nil
}

// ---- splicing ----

type splicePart struct {
	start, end int
	text       string
}

func splice(code string, parts []splicePart) string {
	ps := append([]splicePart(nil), parts...)
	sort.Slice(ps, func(i, j int) bool { return ps[i].start > ps[j].start })
	for _, p := range ps {
		code = code[:p.start] + p.text + code[p.end:]
	}
	return code
}

// shift maps a byte of the old code to the same place in the new one.
func shift(parts []splicePart, off int) int {
	for _, p := range parts {
		if p.end <= off {
			off += len(p.text) - (p.end - p.start)
		}
	}
	return off
}

// planned is one edit, worked out but not yet applied.
type planned struct {
	splices []splicePart
	step    Step
	// warn names what the edit leaves behind that it did not change; it is
	// given the new code.
	warn func(newCode string) []string
	// What the regeneration must show.
	node      string // the node edited, in the old diagram
	threshold *float64
	deadline  string
	label     string // the edited node's label afterwards, "" when it must stay
	added     map[string]int
	role      string
	ttl       string
	// anchor and position say where an added approval went, for the edge
	// proof.
	anchor, position string
}

func noWarn(string) []string { return nil }

func plan(code string, g *Graph, e Edit, i int, lim EditLimits) (*planned, error) {
	switch e.Op {
	case OpSetThreshold, OpSetDeadline, OpAddApproval:
	default:
		return nil, refusal(i, e.Node, CodeUnknownOp, "unknown op %q; the ops are %s, %s and %s", e.Op, OpSetThreshold, OpSetDeadline, OpAddApproval)
	}
	n := nodeByID(g, e.Node)
	if n == nil {
		return nil, refusal(i, e.Node, CodeUnknownNode, "there is no node %q in the diagram. Use an id from the diagram as it is now; a label rewrite renames the branch, so after one use the Renamed id.", e.Node)
	}
	offers, _ := n.Data[editsKey].(map[string]any)
	offer, _ := offers[e.Op].(map[string]any)
	if offer == nil {
		have := make([]string, 0, len(offers))
		for op := range offers {
			have = append(have, op)
		}
		sort.Strings(have)
		if len(have) == 0 {
			return nil, refusal(i, e.Node, CodeNotEditable, "node %q offers no edit. Pick a node whose data.edits lists %s.", e.Node, e.Op)
		}
		return nil, refusal(i, e.Node, CodeNotEditable, "node %q does not offer %s; it offers %s.", e.Node, e.Op, strings.Join(have, ", "))
	}
	site := g.sites[e.Node]
	if code, _ := offer["blocked"].(string); code != "" {
		msg := ""
		if site != nil {
			msg = site.blockedEN[e.Op]
		}
		if msg == "" {
			msg, _ = offer["reason"].(string)
		}
		return nil, &EditError{Index: i, Node: e.Node, Code: code, Message: msg}
	}
	if site == nil {
		return nil, fmt.Errorf("%w: node %s offers %s but has no place in the code", ErrInternal, e.Node, e.Op)
	}
	switch e.Op {
	case OpSetThreshold:
		return planThreshold(code, n, site, e, i)
	case OpSetDeadline:
		return planDeadline(code, n, site, e, i, lim)
	}
	return planApproval(code, g, n, site, e, i, lim)
}

// offerOf is what a node offers for op, nil when nothing.
func offerOf(n *Node, op string) map[string]any {
	offers, _ := n.Data[editsKey].(map[string]any)
	o, _ := offers[op].(map[string]any)
	return o
}

func nodeByID(g *Graph, id string) *Node {
	for _, n := range g.Nodes {
		if n.ID == id {
			return n
		}
	}
	return nil
}

// ---- proof ----

// idSuffix is what a node's id may gain or lose without the node changing:
// the "#2" of a repeat, and the ordinal of an unnamed kind (end:1, end:2).
var idSuffix = regexp.MustCompile(`(#\d+|:\d+)$`)

func baseID(id string) string { return idSuffix.ReplaceAllString(id, "") }

// prove checks the new diagram against the old one and the plan, and returns
// where each old node went. A non-empty reason means the rewrite did not do
// what it set out to.
func prove(old, nw *Graph, p *planned) (map[string]string, string) {
	type key struct {
		kind string
		off  int
	}
	queue := map[key][]*Node{}
	for _, n := range nw.Nodes {
		k := key{n.Type, nw.starts[n.ID]}
		queue[k] = append(queue[k], n)
	}
	moved := map[string]string{}
	matched := map[*Node]bool{}
	for _, on := range old.Nodes {
		k := key{on.Type, shift(p.splices, old.starts[on.ID])}
		q := queue[k]
		if len(q) == 0 {
			return nil, fmt.Sprintf("node %s is gone", on.ID)
		}
		nn := q[0]
		queue[k] = q[1:]
		matched[nn] = true
		moved[on.ID] = nn.ID
		if nn.Data["stage"] != on.Data["stage"] {
			return nil, fmt.Sprintf("node %s changed its stage", on.ID)
		}
		edited := on.ID == p.node
		wantLabel := on.Data["label"]
		if edited && p.label != "" {
			wantLabel = p.label
		}
		if nn.Data["label"] != wantLabel {
			return nil, fmt.Sprintf("node %s changed its label to %v", on.ID, nn.Data["label"])
		}
		if nn.ID != on.ID && baseID(nn.ID) != baseID(on.ID) && !(edited && p.label != "") {
			return nil, fmt.Sprintf("node %s was renamed to %s", on.ID, nn.ID)
		}
		if !edited && !sameValues(on, nn) {
			return nil, fmt.Sprintf("node %s changed a value it offers to edit", on.ID)
		}
		if edited {
			if why := readBack(nn, p); why != "" {
				return nil, why
			}
		}
	}
	added := map[string]int{}
	for _, n := range nw.Nodes {
		if !matched[n] {
			added[n.Type]++
			if n.Type == kindApproval && n.Data["role"] != p.role {
				return nil, fmt.Sprintf("the added approval %s is not the one asked for", n.ID)
			}
			if d := offerOf(n, editSetDeadline); n.Type == kindApproval && d["value"] != p.ttl {
				return nil, fmt.Sprintf("the added approval %s does not read back its ttl", n.ID)
			}
		}
	}
	if !sameCounts(added, p.added) {
		return nil, fmt.Sprintf("the edit added %v, expected %v", added, p.added)
	}
	if p.added == nil && len(old.Edges) != len(nw.Edges) {
		return nil, "the edit changed the number of edges"
	}
	if p.added != nil {
		if why := proveWiring(old, nw, moved, matched, p); why != "" {
			return nil, why
		}
	}
	return moved, ""
}

func sameCounts(a, b map[string]int) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func sameValues(a, b *Node) bool {
	x, y := editValues(a), editValues(b)
	if len(x) != len(y) {
		return false
	}
	for i := range x {
		if x[i] != y[i] {
			return false
		}
	}
	return true
}

// readBack finds the edited value in the new diagram, where the customer will
// see it.
func readBack(n *Node, p *planned) string {
	if p.threshold != nil {
		t := offerOf(n, editSetThreshold)
		v, ok := t["value"].(float64)
		if !ok || t["blocked"] != nil || v != *p.threshold {
			return fmt.Sprintf("node %s does not read back the new threshold", n.ID)
		}
	}
	if p.deadline != "" {
		d := offerOf(n, editSetDeadline)
		if d["blocked"] != nil || d["value"] != p.deadline {
			return fmt.Sprintf("node %s does not read back the new deadline", n.ID)
		}
	}
	return ""
}

// ---- values ----

// formatNumber is the shortest decimal that reads back as v.
func formatNumber(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

func numberValue(i int, node string, raw json.RawMessage) (float64, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return 0, refusal(i, node, CodeBadValue, "set_threshold needs a value: the new number, for example 15000")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var x any
	if err := dec.Decode(&x); err != nil || dec.More() {
		return 0, refusal(i, node, CodeBadValue, "the value is not valid JSON; pass a number, for example 15000")
	}
	num, ok := x.(json.Number)
	if !ok {
		return 0, refusal(i, node, CodeBadValue, "the value must be a JSON number, for example 15000, not %s", strings.TrimSpace(string(raw)))
	}
	v, err := strconv.ParseFloat(string(num), 64)
	if err != nil || math.IsInf(v, 0) || math.IsNaN(v) || v < 0 || math.Signbit(v) || v > maxThreshold {
		return 0, refusal(i, node, CodeBadValue, "the value %s is not a number from 0 to 1e15; pass a plain non-negative number", num)
	}
	return v, nil
}

var durationRE = regexp.MustCompile(`^(\d+(?:\.\d+)?)(ms|s|m|h|d)$`)

var durationUnit = map[string]float64{"ms": 1, "s": 1e3, "m": 6e4, "h": 3.6e6, "d": 8.64e7}

// checkDuration holds a duration to the grammar of ms() and to a bound.
func checkDuration(i int, node, s string, max time.Duration) error {
	m := durationRE.FindStringSubmatch(s)
	if m == nil {
		return refusal(i, node, CodeBadDuration, "%q is not a duration; write a number and a unit, such as \"45d\", \"12h\", \"15m\", \"10s\" or \"500ms\"", s)
	}
	n, err := strconv.ParseFloat(m[1], 64)
	ms := math.Floor(n*durationUnit[m[2]] + 0.5)
	if err != nil || math.IsInf(ms, 0) || ms < 1 {
		return refusal(i, node, CodeBadDuration, "%q is shorter than one millisecond or not a usable number; pass a duration of at least 1ms", s)
	}
	if max > 0 && ms > float64(max.Milliseconds()) {
		return refusal(i, node, CodeBadDuration, "%q is longer than the longest allowed (%s); pass a shorter duration", s, formatLimit(max))
	}
	return nil
}

func formatLimit(d time.Duration) string {
	switch {
	case d%(24*time.Hour) == 0:
		return fmt.Sprintf("%dd", d/(24*time.Hour))
	case d%time.Hour == 0:
		return fmt.Sprintf("%dh", d/time.Hour)
	case d%time.Minute == 0:
		return fmt.Sprintf("%dm", d/time.Minute)
	case d%time.Second == 0:
		return fmt.Sprintf("%ds", d/time.Second)
	}
	return fmt.Sprintf("%dms", d.Milliseconds())
}

// ---- set_threshold ----

func planThreshold(code string, n *Node, site *editSite, e Edit, i int) (*planned, error) {
	th := site.thr
	if th == nil {
		return nil, fmt.Errorf("%w: threshold of %s has no place in the code", ErrInternal, n.ID)
	}
	v, err := numberValue(i, e.Node, e.Value)
	if err != nil {
		return nil, err
	}
	if v == th.value {
		return nil, refusal(i, e.Node, CodeUnchanged, "the threshold is already %s; pass a different value", formatNumber(v))
	}
	if code[th.lit.start:th.lit.end] != th.text {
		return nil, fmt.Errorf("%w: the threshold of %s is not where it was found", ErrInternal, n.ID)
	}
	parts := []splicePart{{th.lit.start, th.lit.end, formatNumber(v)}}
	newLabel := th.labelValue
	switch {
	case e.Label != "":
		if err := checkLabel(i, e.Node, e.Label); err != nil {
			return nil, err
		}
		if e.Label != th.labelValue {
			parts = append(parts, splicePart{th.label.start, th.label.end, quoteJS(code[th.label.start], e.Label)})
			newLabel = e.Label
		}
	default:
		tok, repl, found, ambiguous := decideLabel(th.labelValue, th.plain, th.value, v)
		if ambiguous {
			return nil, refusal(i, e.Node, CodeAmbiguousLabel,
				"the branch label %q holds a number and it is not certain which one is the threshold. Pass \"label\" with the label the branch should have after the change.", th.labelValue)
		}
		if found {
			// A plain label sits between its quotes byte for byte.
			at := th.label.start + 1 + tok
			parts = append(parts, splicePart{at, at + len(repl.old), repl.new})
			newLabel = th.labelValue[:tok] + repl.new + th.labelValue[tok+len(repl.old):]
		}
	}
	old := th.value
	pl := &planned{
		splices: parts, node: n.ID, threshold: &v,
		step: Step{Op: OpSetThreshold, Node: e.Node, Label: labelThreshold, Was: formatGerman(old), Now: formatGerman(v)},
		warn: func(newCode string) []string { return stillNaming(newCode, old) },
	}
	if newLabel != th.labelValue {
		pl.label = newLabel
	}
	return pl, nil
}

func checkLabel(i int, node, label string) error {
	switch {
	case strings.TrimSpace(label) == "":
		return refusal(i, node, CodeBadLabel, "the label is empty; pass the words the branch should show")
	case len(label) > maxLabelBytes || !utf8.ValidString(label):
		return refusal(i, node, CodeBadLabel, "the label is longer than %d bytes or not valid text; pass a shorter one", maxLabelBytes)
	}
	for _, r := range label {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return refusal(i, node, CodeBadLabel, "the label holds a control character such as a line break; write it on one line")
		}
	}
	return nil
}

// quoteJS writes s as a JavaScript string literal in the quote the original
// used, so the rest of the line keeps its style.
func quoteJS(quote byte, s string) string {
	if quote != '\'' && quote != '`' {
		quote = '"'
	}
	var sb strings.Builder
	sb.WriteByte(quote)
	rs := []rune(s)
	for i, r := range rs {
		switch {
		case r == '\\' || r == rune(quote):
			sb.WriteByte('\\')
			sb.WriteRune(r)
		case quote == '`' && r == '$' && i+1 < len(rs) && rs[i+1] == '{':
			sb.WriteString(`\$`)
		case r == '\n':
			sb.WriteString(`\n`)
		case r == '\r':
			sb.WriteString(`\r`)
		case r == '\u2028' || r == '\u2029' || r < 0x20 || r == 0x7f:
			fmt.Fprintf(&sb, `\u%04x`, r)
		default:
			sb.WriteRune(r)
		}
	}
	sb.WriteByte(byte(quote))
	return sb.String()
}

// ---- numbers in text ----

// numberToken is a number as people write one: digits, grouped by one of the
// separators in use, with an optional decimal part.
var numberToken = regexp.MustCompile(`\d{1,3}(?:[.,' \x{202f}\x{00a0}]\d{3})+(?:[.,]\d+)?|\d+(?:[.,]\d+)?`)

var groupSeps = []string{"", ".", " ", ",", "\u202f", "'", "\u00a0"}

// style is how a number was written: the thousands separator and the decimal
// mark that go with it.
type style struct{ group, dec string }

func group(intPart, sep string) string {
	if sep == "" || len(intPart) <= 3 {
		return intPart
	}
	var sb strings.Builder
	pre := len(intPart) % 3
	if pre > 0 {
		sb.WriteString(intPart[:pre])
	}
	for j := pre; j < len(intPart); j += 3 {
		if sb.Len() > 0 {
			sb.WriteString(sep)
		}
		sb.WriteString(intPart[j : j+3])
	}
	return sb.String()
}

func splitNumber(v float64) (intPart, frac string) {
	s := formatNumber(v)
	intPart, frac, _ = strings.Cut(s, ".")
	return intPart, frac
}

// spellings is every way v is written that this package recognises.
func spellings(v float64) map[string]style {
	intPart, frac := splitNumber(v)
	out := map[string]style{}
	for _, sep := range groupSeps {
		if sep != "" && len(intPart) <= 3 {
			continue
		}
		if frac == "" {
			out[group(intPart, sep)] = style{sep, ""}
			continue
		}
		for _, dec := range []string{".", ","} {
			if dec != sep {
				out[group(intPart, sep)+dec+frac] = style{sep, dec}
			}
		}
	}
	return out
}

func (s style) write(v float64) string {
	intPart, frac := splitNumber(v)
	out := group(intPart, s.group)
	if frac == "" {
		return out
	}
	dec := s.dec
	if dec == "" {
		switch s.group {
		case ".", " ", "\u202f", "\u00a0":
			dec = ","
		default:
			dec = "."
		}
	}
	return out + dec + frac
}

type replacement struct{ old, new string }

// decideLabel is the one place that says what a threshold change does to the
// branch label, for the offer (label_required) and for Apply alike, so the
// diagram never offers an edit that then asks for a label it did not say it
// needs. Without a digit the label is kept. With one, the label is rewritten
// only if it holds exactly one number, that number is a spelling of the old
// value, and the label can be rewritten in place (plain). Anything else would
// be a guess about which number the customer calls the threshold.
func decideLabel(label string, plain bool, old, new float64) (at int, r replacement, found, ambiguous bool) {
	if !strings.ContainsFunc(label, unicode.IsDigit) {
		return 0, replacement{}, false, false
	}
	locs := numberToken.FindAllStringIndex(label, -1)
	if len(locs) != 1 || !plain {
		return 0, replacement{}, false, true
	}
	text := label[locs[0][0]:locs[0][1]]
	rest := label[:locs[0][0]] + label[locs[0][1]:]
	st, ok := spellings(old)[text]
	if !ok || strings.ContainsFunc(rest, unicode.IsDigit) {
		return 0, replacement{}, false, true
	}
	return locs[0][0], replacement{text, st.write(new)}, true, false
}

// lineBreak is every way the parser ends a line, so that a line number here
// is the one the diagram and the runtime give.
var lineBreak = regexp.MustCompile(`\r\n|[\r\n\x{2028}\x{2029}]`)

// stillNaming lists, as a warning, the lines of the new code that still hold
// the old value: the diagram changes code, never a comment.
func stillNaming(code string, old float64) []string {
	sp := spellings(old)
	var lines []int
	first := ""
	for ln, line := range lineBreak.Split(code, -1) {
		for _, loc := range numberToken.FindAllStringIndex(line, -1) {
			text := line[loc[0]:loc[1]]
			if _, ok := sp[text]; !ok || touchesWord(line, loc[0], loc[1]) {
				continue
			}
			if first == "" {
				first = text
			}
			lines = append(lines, ln+1)
			break
		}
	}
	switch len(lines) {
	case 0:
		return nil
	case 1:
		return []string{fmt.Sprintf("line %d still names %s; the diagram does not change comments or text", lines[0], first)}
	}
	return []string{fmt.Sprintf("lines %s still name %s; the diagram does not change comments or text", joinLines(lines), first)}
}

// touchesWord is true for "10m" or "x10": a number inside a name or a unit is
// not the amount.
func touchesWord(line string, from, to int) bool {
	if from > 0 {
		r, _ := utf8.DecodeLastRuneInString(line[:from])
		if unicode.IsLetter(r) || r == '_' || r == '$' {
			return true
		}
	}
	if to < len(line) {
		r, _ := utf8.DecodeRuneInString(line[to:])
		if unicode.IsLetter(r) || r == '_' || r == '$' {
			return true
		}
	}
	return false
}

// ---- set_deadline ----

func planDeadline(code string, n *Node, site *editSite, e Edit, i int, lim EditLimits) (*planned, error) {
	dl := site.dl
	if dl == nil {
		return nil, fmt.Errorf("%w: deadline of %s has no place in the code", ErrInternal, n.ID)
	}
	var s string
	if len(bytes.TrimSpace(e.Value)) == 0 || json.Unmarshal(e.Value, &s) != nil {
		return nil, refusal(i, e.Node, CodeBadDuration, "the value must be a duration written as a JSON string, for example \"45d\"")
	}
	max := lim.MaxWait
	if dl.field == "ttl" {
		max = lim.MaxTTL
	}
	if err := checkDuration(i, e.Node, s, max); err != nil {
		return nil, err
	}
	if s == dl.value {
		return nil, refusal(i, e.Node, CodeUnchanged, "the deadline is already %q; pass a different duration", s)
	}
	if code[dl.text.start:dl.text.end] != dl.value {
		return nil, fmt.Errorf("%w: the deadline of %s is not where it was found", ErrInternal, n.ID)
	}
	return &planned{
		splices: []splicePart{{dl.text.start, dl.text.end, s}}, node: n.ID, deadline: s,
		step: Step{Op: OpSetDeadline, Node: e.Node, Label: deadlineLabel(n, dl), Was: dl.value, Now: s},
		warn: noWarn,
	}, nil
}

// ---- add_approval ----

func planApproval(code string, g *Graph, n *Node, site *editSite, e Edit, i int, lim EditLimits) (*planned, error) {
	ins := site.ins
	if ins == nil {
		return nil, fmt.Errorf("%w: %s offers an approval but has no place in the code", ErrInternal, n.ID)
	}
	if e.Position != positionBefore && e.Position != positionAfter {
		return nil, refusal(i, e.Node, CodeBadPosition, "position %q is not one of \"before\" or \"after\"", e.Position)
	}
	if e.Position == positionAfter && ins.afterWhy != "" {
		return nil, refusal(i, e.Node, BlockedPlacement, "%s", ins.afterWhy)
	}
	if e.Role == "" || len(e.Role) > maxRoleBytes || !utf8.ValidString(e.Role) || strings.ContainsFunc(e.Role, unicode.IsControl) {
		return nil, refusal(i, e.Node, CodeUnknownRole, "add_approval needs a role; %s", rolesHint(lim.Roles))
	}
	if !contains(lim.Roles, e.Role) {
		return nil, refusal(i, e.Node, CodeUnknownRole, "there is no role %q; %s", e.Role, rolesHint(lim.Roles))
	}
	if err := checkDuration(i, e.Node, e.TTL, lim.MaxTTL); err != nil {
		var ee *EditError
		if errors.As(err, &ee) && e.TTL == "" {
			return nil, refusal(i, e.Node, CodeBadDuration, "add_approval needs a ttl, how long the approval may wait, for example \"2d\"")
		}
		return nil, err
	}

	return buildApproval(code, g, n, ins, e, i, lim)
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

func rolesHint(roles []string) string {
	if len(roles) == 0 {
		return "this tenant has no roles to approve with; ask an administrator to create one"
	}
	l := append([]string(nil), roles...)
	sort.Strings(l)
	return "the roles are " + strings.Join(l, ", ") + "; pick one of them"
}

// proveWiring holds an inserted approval to the flow it was meant to join: it
// takes over the edges that led to the anchor (before) or away from it
// (after), passes on to what they led to, and no other edge moves. Without it
// an approval drawn on the right nodes but wired after the steps it guards
// would pass for correct.
func proveWiring(old, nw *Graph, moved map[string]string, matched map[*Node]bool, p *planned) string {
	back := make(map[string]string, len(moved))
	for o, n := range moved {
		back[n] = o
	}
	var added, ends string
	for _, n := range nw.Nodes {
		if !matched[n] {
			if n.Type == kindApproval {
				added = n.ID
			} else {
				ends = n.ID
			}
		}
	}
	type edge struct{ src, handle, tgt string }
	oldSet := map[edge]bool{}
	for _, e := range old.Edges {
		oldSet[edge{e.Source, e.SourceHandle, e.Target}] = true
	}
	anchor := nodeByID(old, p.anchor)
	if anchor == nil {
		return "the anchor is not in the old diagram"
	}
	folded := anchor.Data["when"] != nil
	rerouted := map[edge]bool{}
	for e := range oldSet {
		switch {
		case p.position == positionBefore && e.tgt == p.anchor:
			rerouted[e] = true
		case p.position == positionAfter && e.src == p.anchor && e.handle != "error" && (!folded || e.handle == "approved"):
			rerouted[e] = true
		}
	}
	rest := map[edge]bool{}
	around := map[edge]bool{} // edges of the new diagram that touch the added nodes
	for _, e := range nw.Edges {
		if e.Source == added || e.Target == added || e.Source == ends || e.Target == ends {
			around[edge{e.Source, e.SourceHandle, e.Target}] = true
			continue
		}
		rest[edge{back[e.Source], e.SourceHandle, back[e.Target]}] = true
	}
	for e := range oldSet {
		if !rerouted[e] && !rest[e] {
			return fmt.Sprintf("the edge %s#%s->%s is gone", e.src, e.handle, e.tgt)
		}
	}
	for e := range rest {
		if !oldSet[e] || rerouted[e] {
			return fmt.Sprintf("the edge %s#%s->%s was not there before", e.src, e.handle, e.tgt)
		}
	}
	want := map[edge]bool{}
	for e := range rerouted {
		want[edge{moved[e.src], e.handle, added}] = true
		want[edge{added, "approved", moved[e.tgt]}] = true
	}
	if p.position == positionBefore {
		// Also when nothing led to the anchor: the first step still follows.
		want[edge{added, "approved", moved[p.anchor]}] = true
	}
	for e := range want {
		if !around[e] {
			return fmt.Sprintf("the new approval is not wired with %s#%s->%s", e.src, e.handle, e.tgt)
		}
		delete(around, e)
	}
	// What is left may only be the ways out on a refusal or a failure, and
	// what leads to the new end (a finally that every exit passes through).
	for e := range around {
		if e.tgt == ends {
			continue
		}
		if e.src != added || (e.handle != "rejected" && e.handle != "error") {
			return fmt.Sprintf("the new approval has an unexpected edge %s#%s->%s", e.src, e.handle, e.tgt)
		}
	}
	return ""
}
