package scenario

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// modelProbeMsg is why `model: real` without a probe block is refused: a
// scenario that quietly ran scripted when the author asked for a real model
// would pass for the wrong reason, and one real run proves little because the
// model's answers vary.
const modelProbeMsg = "a model probe needs probe: {runs, pass}; the model's answers vary, so the file says how many of N runs must pass"

// Validate checks everything that can be checked without the agent's
// definition or its sandbox. Typos in function names are the driver's job: it
// is the one that knows which functions exist. Every problem is reported, as
// joined *Error values, so an assistant fixes the file in one round.
func (s *Scenario) Validate() error {
	var errs []error
	add := func(path, format string, args ...any) {
		errs = append(errs, &Error{Path: path, Msg: fmt.Sprintf(format, args...)})
	}

	if s.Name == "" {
		add("name", "is required")
	}
	named := 0
	for _, n := range []string{s.Agent, s.Workflow} {
		if n != "" {
			named++
		}
	}
	if len(s.Definition) != 0 {
		named++
	}
	switch {
	case named == 0:
		add("agent", "name an agent (agent: id or id@version), a workflow (workflow: id or id@version), or give an inline definition")
	case named > 1:
		add("definition", "agent, workflow and definition are exclusive: name exactly one")
	}
	wf := s.IsWorkflow()
	switch {
	case s.Replay != nil:
		// The source instance's input is the input; validateReplay refuses one.
	case len(s.Input) == 0:
		add("input", "is required")
	case wf && !json.Valid(s.Input):
		add("input", "is not valid JSON")
	case !wf && s.Origin == OriginWebhook && json.Valid(s.Input):
		// A webhook body is whatever the sender posted.
	case !wf && s.InputText() == "":
		add("input", "an agent's input is a non-empty string")
	}
	switch s.Origin {
	case "":
	case OriginWebhook:
		if len(s.State) > 0 {
			add("state", "a webhook start takes its data as input; state would replace state.input")
		}
	default:
		add("origin", "must be empty or %q", OriginWebhook)
	}
	if wf {
		validateWorkflowParts(s, add)
		validateAgents(s.Agents, add)
	} else {
		if e := s.Expect; e != nil && (e.Stages != nil || e.Output != nil || e.Agents != nil) {
			add("expect", "stages, output and agents are a workflow's; this scenario runs an agent")
		}
		if len(s.Agents) > 0 {
			add("agents", "answer the children of a workflow; this scenario runs an agent")
		}
	}

	if s.Shadow != nil {
		validateShadow(s, wf, add)
	}
	if s.Replay != nil {
		validateReplay(s, wf, add)
	}
	if s.Probe != nil {
		validateProbe(s, add)
	}
	switch s.ModelKind() {
	case ModelScripted:
		// A workflow's script is its author's: the model is never asked, so a
		// list of replies would be dead text that reads as being used.
		if len(s.LLM) == 0 && !wf {
			add("llm", "model scripted needs at least one reply")
		}
	case ModelReal:
		if s.Shadow == nil && s.Replay == nil && s.Probe == nil {
			add("model", "%s", modelProbeMsg)
		}
	default:
		add("model", "%q is not scripted or real", s.Model)
	}
	for i, r := range s.LLM {
		p := "llm[" + strconv.Itoa(i) + "]"
		switch {
		case r.Script == "" && r.Text == "":
			add(p, "needs script or text")
		case r.Script != "" && r.Text != "":
			add(p, "script and text are exclusive")
		}
	}

	for _, name := range sortedFuncNames(s.Functions) {
		if strings.HasPrefix(name, "wf.") {
			// wf.stage and wf.continueAsNew are the engine's own, answered by
			// their simulation. An answer here would let a scenario change what
			// stage() does and so what the workflow is shown to have reached.
			add("functions."+name, "the wf. functions are the workflow vocabulary and are answered by the engine, not by a scenario")
			continue
		}
		validateFunc("functions."+name, s.Functions[name], add)
	}

	for _, fn := range sortedApprovalNames(s.Answers.Approvals) {
		a := s.Answers.Approvals[fn]
		p := "answers.approvals." + fn
		if len(a.Each) == 0 {
			add(p, "needs at least one answer")
		}
		for i, one := range a.Each {
			ip := p
			if !a.Repeat {
				ip += "[" + strconv.Itoa(i) + "]"
			}
			switch one.Decision {
			case DecisionApprove, DecisionDeny, DecisionExpire, DecisionWithdraw:
			default:
				add(ip, "decision %q is not approve, deny, expire or withdraw", one.Decision)
			}
			if len(one.Edits) > 0 && one.Decision != DecisionApprove {
				add(ip+".edits", "only a yes can carry changes")
			}
		}
	}

	validateSignals(s, wf, add)

	for i, id := range s.Criteria {
		if !criterionRe.MatchString(id) {
			add("criteria["+strconv.Itoa(i)+"]", "%q is not a criterion id: write K and one to three digits, as K1", id)
		}
	}

	if s.Expect != nil {
		validateExpect(s.Expect, add)
	}
	return errors.Join(errs...)
}

var criterionRe = regexp.MustCompile(`^K[0-9]{1,3}$`)

var signalNameRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// maxSignalPayload is the engine's cap on one signal's payload; a scenario
// that sends more would pass here and be refused at the door for real.
const maxSignalPayload = 64 << 10

// maxSignalAt is as far out as a signal() timeout may reach (365 days): an
// arrival beyond any timeout the workflow could set only reads as a typo.
const maxSignalAt = 365 * 24 * time.Hour

func validateSignals(s *Scenario, wf bool, add func(string, string, ...any)) {
	if len(s.Signals) > 0 && !wf {
		add("signals", "signals go to a workflow; this scenario runs an agent")
	}
	for i, sg := range s.Signals {
		p := "signals[" + strconv.Itoa(i) + "]"
		if !signalNameRe.MatchString(sg.Name) {
			add(p+".name", "%q must be 1 to 64 letters, digits, '_', '.' or '-'", sg.Name)
		}
		if len(sg.Payload) > 0 {
			var m map[string]any
			if json.Unmarshal(sg.Payload, &m) != nil || m == nil {
				add(p+".payload", "must be a JSON object, as a signal's payload is")
			} else if n := canonicalSize(m); n > maxSignalPayload {
				// Measured without HTML escaping, as the engine's door does:
				// the file's own form writes < and > as six bytes each.
				add(p+".payload", "is %d bytes, over the %d a signal may carry", n, maxSignalPayload)
			}
		}
		if _, err := sg.Arrival(); err != nil {
			add(p+".at", "%v", err)
		}
	}
}

func canonicalSize(v any) int {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if enc.Encode(v) != nil {
		return 0
	}
	return b.Len() - 1
}

// Arrival is how long after the run's start the signal arrives; absent is 0,
// which is before the first signal() can wait.
func (g SignalAnswer) Arrival() (time.Duration, error) {
	if g.At == "" {
		return 0, nil
	}
	m := signalAtRe.FindStringSubmatch(g.At)
	if m == nil {
		return 0, fmt.Errorf("%q is not a duration: write a number and a unit, as 300ms, 30s, 5m, 36h or 7d", g.At)
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	unit := map[string]time.Duration{"ms": time.Millisecond, "s": time.Second, "m": time.Minute, "h": time.Hour, "d": 24 * time.Hour}[m[2]]
	if err != nil || n > int64(maxSignalAt/unit) {
		return 0, fmt.Errorf("%q is more than 365 days after the run starts, further than any signal() timeout reaches", g.At)
	}
	return time.Duration(n) * unit, nil
}

var signalAtRe = regexp.MustCompile(`^(\d+)(ms|s|m|h|d)$`)

func validateWorkflowParts(s *Scenario, add func(string, string, ...any)) {
	if len(s.LLM) > 0 {
		add("llm", "a workflow never calls a model; remove it")
	}
	if len(s.Followups) > 0 {
		add("followups", "a workflow takes no messages; remove it")
	}
	if len(s.State) > 0 {
		add("state", "a workflow's state is its input; give input instead")
	}
}

func validateAgents(m map[string]AgentAnswer, add func(string, string, ...any)) {
	names := make([]string, 0, len(m))
	for n := range m {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		a := m[name]
		p := "agents." + name
		if name == "" {
			add("agents", "an agent needs a name")
			continue
		}
		forms := a.Answer.set()
		if len(a.LLM) > 0 {
			forms++
		}
		if a.Sequence != nil {
			forms++
			if len(a.Sequence) == 0 {
				add(p+".sequence", "is empty, so every spawn would be a gap")
			}
		}
		switch {
		case forms == 0:
			add(p, "needs one of returns, error, llm or sequence")
		case forms > 1:
			add(p, "returns, error, llm and sequence are exclusive: give exactly one")
		}
		for i, one := range a.Sequence {
			if one.set() != 1 {
				add(p+".sequence["+strconv.Itoa(i)+"]", "needs exactly one of returns or error")
			}
		}
		for i, r := range a.LLM {
			switch {
			case r.Script == "" && r.Text == "":
				add(p+".llm["+strconv.Itoa(i)+"]", "needs script or text")
			case r.Script != "" && r.Text != "":
				add(p+".llm["+strconv.Itoa(i)+"]", "script and text are exclusive")
			}
		}
	}
}

func validateFunc(p string, f FuncAnswer, add func(string, string, ...any)) {
	kinds := 0
	if f.Answer.set() > 0 {
		kinds++
	}
	if f.Sequence != nil {
		kinds++
	}
	if f.When != nil {
		kinds++
	}
	switch {
	case kinds == 0:
		add(p, "needs one of returns, error, sequence or when")
		return
	case kinds > 1 || f.Answer.set() > 1:
		add(p, "returns, error, sequence and when are exclusive: give exactly one")
		return
	}
	for i, a := range f.Sequence {
		if a.set() != 1 {
			add(p+".sequence["+strconv.Itoa(i)+"]", "needs exactly one of returns or error")
		}
	}
	if f.Sequence != nil && len(f.Sequence) == 0 {
		add(p+".sequence", "is empty, so every call would be a gap")
	}
	for i, w := range f.When {
		wp := p + ".when[" + strconv.Itoa(i) + "]"
		if w.Answer.set() != 1 {
			add(wp, "needs exactly one of returns or error")
		}
	}
	if f.When != nil && len(f.When) == 0 {
		add(p+".when", "is empty, so every call would be a gap")
	}
}

func validateExpect(e *Expect, add func(string, string, ...any)) {
	switch e.Status {
	case "", StatusCompleted, StatusWaiting, StatusFailed, StatusPaused:
	default:
		add("expect.status", "%q is not completed, waiting, failed or paused", e.Status)
	}
	if w := e.WaitingFor; w != nil {
		switch w.Kind {
		case "approval", "ask", "sleep", "signal":
		default:
			add("expect.waiting_for.kind", "%q is not approval, ask, sleep or signal", w.Kind)
		}
		if e.Status != "" && e.Status != StatusWaiting {
			add("expect.waiting_for", "contradicts status %s", e.Status)
		}
	}
	for i, a := range e.Approvals {
		if a.Call == "" {
			add("expect.approvals["+strconv.Itoa(i)+"]", "needs a call name")
		}
	}
	for i, ef := range e.Effects {
		if ef.Call == "" {
			add("expect.effects["+strconv.Itoa(i)+"]", "needs a call name")
		}
		validateCount("expect.effects["+strconv.Itoa(i)+"]", ef.Count, add)
	}
	for i, c := range e.Calls {
		p := "expect.calls[" + strconv.Itoa(i) + "]"
		if c.Call == "" {
			add(p, "needs a call name")
		}
		validateCount(p, c.Count, add)
	}
	for i, a := range e.Agents {
		p := "expect.agents[" + strconv.Itoa(i) + "]"
		if a.Name == "" {
			add(p, "needs an agent name")
		}
		validateCount(p, a.Count, add)
		switch a.Status {
		case "", StatusCompleted, StatusFailed, StatusWaiting, StatusKilled:
		default:
			add(p+".status", "%q is not completed, failed, waiting or killed", a.Status)
		}
	}
	for i, n := range e.Stages {
		if n == "" {
			add("expect.stages["+strconv.Itoa(i)+"]", "needs a stage name")
		}
	}
	if e.Output != nil && !json.Valid(e.Output) {
		add("expect.output", "is not valid JSON")
	}
	for i, n := range e.Never {
		if n == "" {
			add("expect.never["+strconv.Itoa(i)+"]", "needs a call name")
		}
	}
	if a := e.Answer; a != nil {
		n := 0
		if a.Equals != nil {
			n++
		}
		if a.Contains != nil {
			n++
		}
		if a.Matches != nil {
			n++
			if _, err := regexp.Compile(*a.Matches); err != nil {
				add("expect.answer.matches", "%v", err)
			}
		}
		if a.JSON != nil {
			n++
			if !json.Valid(a.JSON) {
				add("expect.answer.json", "is not valid JSON")
			}
		}
		if n != 1 {
			add("expect.answer", "needs exactly one of equals, contains, matches or json")
		}
	}
}

func validateCount(p string, c *int, add func(string, string, ...any)) {
	if c != nil && *c < 0 {
		add(p+".count", "must not be negative")
	}
}

func sortedFuncNames(m map[string]FuncAnswer) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedApprovalNames(m map[string]ApprovalAnswers) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// validateShadow is what a shadow scenario may not say. Its sources come from
// the request, and a file that also set them would run something other than
// what the real instances did while reading as though it replayed them.
func validateShadow(s *Scenario, wf bool, add func(path, format string, args ...any)) {
	if s.Start != nil {
		add("start", "a shadow run starts at the time its source instance was created; remove start")
	}
	if s.Origin != "" {
		add("origin", "a shadow run takes the origin of its source instance; remove origin")
	}
	if !wf {
		if len(s.LLM) > 0 {
			add("llm", "a shadow run asks the real model; remove llm")
		}
		if s.Model == ModelScripted {
			add("model", "a shadow run of an agent asks the real model; remove model or set it to real")
		}
	}
	for i, h := range s.Shadow.Hosts {
		// A bare host name: the engine compares it with the host of a URL
		// exactly, so a scheme, path or port here would never match and would
		// read as an allowance.
		if h == "" || strings.ContainsAny(h, "/:@ \\\t\n?#") {
			add("shadow.hosts["+strconv.Itoa(i)+"]", "%q is not a bare host name (no scheme, port, path or user)", h)
		}
	}
}

// validateProbe is what a probe may not say. It asks the real model, so a
// scripted list would be dead text, and a shadow, replay or case file reads
// production or records one: a probe measures a model against a made-up world.
func validateProbe(s *Scenario, add func(path, format string, args ...any)) {
	p := s.Probe
	if p.Runs < 1 || p.Runs > MaxProbeRuns {
		add("probe.runs", "must be between 1 and %d, got %d", MaxProbeRuns, p.Runs)
	}
	if p.Pass != nil && (*p.Pass < 0 || *p.Pass > p.Runs) {
		add("probe.pass", "must be between 0 and runs (%d), got %d", p.Runs, *p.Pass)
	}
	if p.MaxCostMicros < 0 {
		add("probe.max_cost_micros", "must not be negative")
	}
	if s.Model != ModelReal {
		add("probe", "a probe asks the real model; set model: real")
	}
	if s.Shadow != nil {
		add("probe", "probe and shadow are exclusive: a shadow run replays production inputs, a probe a made-up one")
	}
	if s.Replay != nil {
		add("probe", "probe and replay are exclusive: a replay never asks a model")
	}
	if s.Case != nil {
		add("probe", "a probe cannot be a case exported from production")
	}
	if len(s.LLM) > 0 {
		add("llm", "a probe asks the real model; remove llm")
	}
}

// validateReplay is what a replay scenario may not say. The record supplies
// the input, the people's answers and the children, and a file that also set
// them would run something other than what the instance did while reading as
// though it replayed it. A replay never asks a model, so llm and a real model
// have nothing to answer.
func validateReplay(s *Scenario, wf bool, add func(path, format string, args ...any)) {
	if !wf {
		add("replay", "a replay runs an ended workflow's record; an agent's calls follow what its model wrote, so check an agent with a shadow run or the model probe")
		return
	}
	if s.Shadow != nil {
		add("replay", "replay and shadow are exclusive: a replay answers from the record, a shadow run reads real systems")
	}
	const from = "a replay takes this from its source instance; remove "
	if len(s.Input) > 0 {
		add("input", "%sinput", from)
	}
	if s.Origin != "" {
		add("origin", "%sorigin", from)
	}
	if len(s.State) > 0 {
		add("state", "%sstate", from)
	}
	if s.Start != nil {
		add("start", "%sstart", from)
	}
	if s.Seed != nil {
		add("seed", "%sseed", from)
	}
	if len(s.Signals) > 0 {
		add("signals", "%ssignals", from)
	}
	if len(s.Agents) > 0 {
		add("agents", "%sagents", from)
	}
	if len(s.Answers.Approvals) > 0 || len(s.Answers.Ask) > 0 {
		add("answers", "%sanswers", from)
	}
	if len(s.LLM) > 0 {
		add("llm", "a replay never asks a model; remove llm")
	}
	if s.Model == ModelReal {
		add("model", "a replay never asks a model; remove model")
	}
}
