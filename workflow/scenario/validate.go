package scenario

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
)

// modelProbeMsg is why `model: real` is refused: a scenario that quietly ran
// scripted when the author asked for a real model would pass for the wrong
// reason.
const modelProbeMsg = "model probes arrive in phase 2.2; use model: scripted with an llm: list"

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
	switch {
	case s.Agent == "" && len(s.Definition) == 0:
		add("agent", "name a definition (id or id@version) or give an inline definition")
	case s.Agent != "" && len(s.Definition) != 0:
		add("definition", "agent and definition are exclusive")
	}
	if s.Input == "" {
		add("input", "is required")
	}

	switch s.ModelKind() {
	case ModelScripted:
		if len(s.LLM) == 0 {
			add("llm", "model scripted needs at least one reply")
		}
	case ModelReal:
		add("model", "%s", modelProbeMsg)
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
			case DecisionApprove, DecisionDeny, DecisionExpire:
			default:
				add(ip, "decision %q is not approve, deny or expire", one.Decision)
			}
		}
	}

	if s.Expect != nil {
		validateExpect(s.Expect, add)
	}
	return errors.Join(errs...)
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
		case "approval", "ask", "sleep":
		default:
			add("expect.waiting_for.kind", "%q is not approval, ask or sleep", w.Kind)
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
