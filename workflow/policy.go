package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/redact"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/pgstore"
)

// tenantPolicy is tenants.policy: what an operator allows all of a tenant's
// agents without asking.
type tenantPolicy struct {
	// AllowHosts are hosts an External call may reach unasked. Exact host
	// names: a wildcard that is easy to write is easy to write too broadly.
	AllowHosts []string `json:"allow_hosts"`
	// Approvers say who may decide which approvals. The first rule that
	// matches decides, so a narrow rule has to be listed before a broad one.
	Approvers []approverRule `json:"approvers"`
}

// approverRule names the roles that may decide the calls it matches. A rule
// with neither functions nor classes matches every call.
type approverRule struct {
	Functions []string `json:"functions"`
	Classes   []string `json:"classes"`
	Roles     []string `json:"roles"`
}

func (r approverRule) matches(fn, class string) bool {
	return (len(r.Functions) == 0 || slices.Contains(r.Functions, fn)) &&
		(len(r.Classes) == 0 || slices.Contains(r.Classes, class))
}

// approverRoles are the roles of whoever may decide a call. Without a
// matching rule it is the default role, never "anyone": a tenant that wrote
// no rules still gets a person who is meant to decide.
func (p tenantPolicy) approverRoles(fn, class string) []string {
	for _, r := range p.Approvers {
		if r.matches(fn, class) {
			return r.Roles
		}
	}
	return []string{defaultApproverRole}
}

// policyFor is the sandbox.Policy of one agent. Nothing is denied outright:
// whether a person may be asked is the engine's to answer, and it always can
// (a suspension), so everything the policy does not allow becomes a question.
// A denial would instead reach the model as an error nobody ever reviewed.
//
//   - Read, Compute, Write: allowed. A Write can be taken back, and a prompt
//     for each one teaches approvers to click through.
//   - External: allowed when every target's host is in the tenant's
//     allow_hosts, else asked.
//   - Irreversible: allowed when the definition lists the function in
//     allow_irreversible and no target is text a third party wrote (see
//     taintedTarget), else asked.
//
// An unknown class is asked: a class added to the core later fails closed.
func (e *Engine) policyFor(ag Agent, def Definition, specs *specIndex, phase *pgstore.Phase) sandbox.Policy {
	var written func() []agentloop.RunStep
	if phase != nil {
		written = phase.Written
	}
	return agentPolicy(e.tenantRules(ag), ag, def, specs, e.store, written, e.opts.Redactor)
}

// taintHistory is the stored text the taint check reads; pgstore.Store is the
// Postgres one, and a simulation brings its own over memory.
type taintHistory interface {
	CallResults(ctx context.Context, session string, names []string, limit int) ([]pgstore.CallResult, error)
	HumanTexts(ctx context.Context, session string) ([]string, error)
	// ReviewEdits are the fields people changed in the session's reviews.
	ReviewEdits(ctx context.Context, session string) ([]pgstore.ReviewEdit, error)
	// ForeignInputs are the JSON documents a third party started the session
	// with (a webhook body); they are sources like a function's result.
	ForeignInputs(ctx context.Context, session string) ([]string, error)
}

// tenantRules reads tenants.policy once, when an External call first needs it,
// not per phase: most phases make none.
func (e *Engine) tenantRules(ag Agent) func(context.Context) (tenantPolicy, error) {
	return tenantRulesOn(e.pool, ag)
}

// tenantRulesOn is tenantRules reading on the connection the caller holds.
func tenantRulesOn(q pgstore.Querier, ag Agent) func(context.Context) (tenantPolicy, error) {
	var (
		once  sync.Once
		rules tenantPolicy
		err   error
	)
	load := func(ctx context.Context) (tenantPolicy, error) {
		once.Do(func() {
			var raw string
			if err = q.QueryRow(ctx, `SELECT policy::text FROM tenants WHERE id = $1`, ag.TenantID).Scan(&raw); err == nil {
				err = json.Unmarshal([]byte(raw), &rules)
			}
		})
		return rules, err
	}
	return load
}

// agentPolicy is policyFor over parts: rules says what the tenant allows,
// history and written say what the agent has read and what a person wrote.
// written is nil when nothing is buffered.
func agentPolicy(rules func(context.Context) (tenantPolicy, error), ag Agent, def Definition, specs *specIndex, h taintHistory, written func() []agentloop.RunStep, red *redact.Redactor) sandbox.Policy {
	return sandbox.PolicyFunc(func(ctx context.Context, c sandbox.Call) sandbox.Decision {
		switch c.Class {
		case sandbox.Read, sandbox.Compute, sandbox.Write:
			return sandbox.Allow()
		case sandbox.External:
			r, err := rules(ctx)
			if err == nil && len(c.Targets) > 0 && allHostsAllowed(c.Targets, r.AllowHosts) {
				return sandbox.Allow()
			}
			// Unreadable rules fail closed for the same reason an unknown
			// class does.
			return sandbox.Approve(c.Name + " reaches a host this tenant has not allowed, so a person has to approve it first.")
		case sandbox.Irreversible:
			if slices.Contains(def.AllowIrreversible, c.Name) {
				if len(c.Targets) == 0 {
					return sandbox.Allow()
				}
				return taintVerdict(ctx, ag, def, c, specs, h, written, red)
			}
			return sandbox.Approve(c.Name + " cannot be undone, so a person has to approve it first.")
		}
		return sandbox.Approve(c.Name + " is of a kind this engine does not know, so a person has to approve it first.")
	})
}

func allHostsAllowed(targets, hosts []string) bool {
	for _, t := range targets {
		u, err := url.Parse(t)
		if err != nil || u.Hostname() == "" {
			return false
		}
		h := strings.ToLower(u.Hostname())
		if !slices.ContainsFunc(hosts, func(a string) bool { return strings.ToLower(a) == h }) {
			return false
		}
	}
	return true
}

// taintSourceLimit bounds how much stored text one check reads. The newest
// results are the ones an injected instruction is most likely to sit in, and
// an unbounded read would make every send as slow as the agent's history is
// long.
const taintSourceLimit = 200

// taintVerdict is the answer for an allowlisted Irreversible call: allowed
// unless one of its targets appears in a stored result of an Untrusted or
// External function and in nothing a person wrote. Allowlisting a send says
// "this agent may send mail", not "to whoever a web page names".
//
// Sources are read from pack_calls on every call, never cached for the phase:
// a script that reads a page and sends in the same run has its read committed
// (call-cache puts are not buffered) but loaded earlier it would be missed.
// The same stored rows give a re-run of a script the same answer, and an
// approved call is passed by its resolution before the answer matters.
//
// The scope is the agent's whole history, not the current script, because
// state carries injected text into later runs. A query error asks: an
// unreadable history is no evidence of a clean one.
func taintVerdict(ctx context.Context, ag Agent, def Definition, c sandbox.Call, specs *specIndex, h taintHistory, written func() []agentloop.RunStep, red *redact.Redactor) sandbox.Decision {
	if specs == nil {
		return sandbox.Allow()
	}
	names := specs.taintSources()
	child := ag.ParentID != ""
	if child {
		// What the workflow that started this agent got back from other
		// agents, or from a signal an outside system sent, is foreign text
		// here too: its script may have handed it on.
		for _, n := range []string{"wf.wait", "wf.signal"} {
			if !slices.Contains(names, n) {
				names = append(names, n)
			}
		}
	}
	fail := sandbox.Approve(c.Name + " could not be checked against content a third party wrote, so a person has to approve it first.")
	// What an instance was started with by a third party is a source whether
	// or not any function reads foreign text, so it is read before the
	// "nothing untrusted here" shortcut.
	foreign, err := h.ForeignInputs(ctx, ag.ID)
	if err != nil {
		return fail
	}
	if child {
		// A child of a webhook instance may be handed the sender's text by
		// its parent's script, which the child's own row knows nothing of.
		pf, perr := h.ForeignInputs(ctx, ag.ParentID)
		if perr != nil {
			return fail
		}
		foreign = append(foreign, pf...)
	}
	if len(names) == 0 && len(foreign) == 0 {
		return sandbox.Allow()
	}
	results, err := h.CallResults(ctx, ag.ID, names, taintSourceLimit)
	var trusted []string
	if err == nil {
		trusted, err = h.HumanTexts(ctx, ag.ID)
	}
	if err != nil {
		return fail
	}
	skipFirstUser := false
	if child {
		// A child's first message is what its parent's script computed, which
		// may be another agent's answer. It is not text a person wrote, so it
		// is not trusted; what the person gave the workflow is, through the
		// parent's own texts.
		if len(trusted) > 0 {
			trusted = trusted[1:]
		} else {
			skipFirstUser = true // not committed yet: it is in this phase's buffer
		}
		// The parent's own untrusted functions too, not only the child's
		// names: what a workflow read and passed on as the child's task is
		// foreign text the child's own sandbox knows nothing about.
		parentNames := append([]string(nil), names...)
		for _, n := range ag.ParentSources {
			if !slices.Contains(parentNames, n) {
				parentNames = append(parentNames, n)
			}
		}
		parentResults, perr := h.CallResults(ctx, ag.ParentID, parentNames, taintSourceLimit)
		var parentTexts []string
		if perr == nil {
			parentTexts, perr = h.HumanTexts(ctx, ag.ParentID)
		}
		if perr != nil {
			return fail
		}
		results = append(results, parentResults...)
		trusted = append(trusted, parentTexts...)
	}
	if written != nil {
		for _, st := range written() {
			if st.SessionID != ag.ID || (st.StepType != "user" && st.StepType != "resume") {
				continue
			}
			if skipFirstUser && st.StepType == "user" {
				skipFirstUser = false
				continue
			}
			trusted = append(trusted, st.Content)
		}
	}
	trusted = append(trusted, def.SystemPrompt)
	// A stored source is redacted and the script's value is not, so a target
	// is matched as the script holds it and as the redactor would have stored
	// it: otherwise a secret inside an address hides that address.
	targets := withRedacted(c.Targets, red)
	edits, err := h.ReviewEdits(ctx, ag.ID)
	if err == nil && child {
		var pe []pgstore.ReviewEdit
		pe, err = h.ReviewEdits(ctx, ag.ParentID)
		// A confirmation is for the instance whose person gave it, not for
		// the models it hands tasks to.
		pe = slices.DeleteFunc(pe, func(e pgstore.ReviewEdit) bool { return e.Confirmed })
		edits = append(edits, pe...)
	}
	if err != nil {
		return fail
	}
	targets = slices.DeleteFunc(targets, func(t string) bool { return addedByPerson(t, edits) || confirmedByPerson(t, edits, red) })
	for _, f := range foreign {
		if !json.Valid([]byte(f)) {
			// A source that cannot be read cannot clear any target.
			return fail
		}
		if target, ok := tainted(targets, collectStrings(json.RawMessage(f)), trusted); ok {
			return sandbox.Approve(fmt.Sprintf("%s's target %s appears in the input a webhook started this with, which a third party wrote, so a person has to approve it first.", c.Name, target))
		}
	}
	for _, r := range results {
		if target, ok := tainted(targets, collectStrings(r.Result), trusted); ok {
			return sandbox.Approve(fmt.Sprintf("%s's target %s appears in content read by %s, which a third party wrote, so a person has to approve it first.", c.Name, target, r.Name))
		}
	}
	return sandbox.Allow()
}

// addedByPerson reports whether a person wrote the target into a field of a
// review that did not have it. One that was there before stays what it was: a
// person who corrects a typo in a draft has not vouched for the address a
// mail smuggled into it.
func addedByPerson(target string, edits []pgstore.ReviewEdit) bool {
	c := taintCandidate(target)
	in := func(raw json.RawMessage) bool {
		return slices.ContainsFunc(collectStrings(raw), func(s string) bool { return strings.Contains(strings.ToLower(s), c) })
	}
	return slices.ContainsFunc(edits, func(e pgstore.ReviewEdit) bool { return !e.Confirmed && in(e.Edited) && !in(e.Shown) })
}

// confirmedByPerson reports whether a person said yes to a review that asked
// them to confirm exactly this target. The whole value has to match, letter for
// letter: a yes to one address says nothing about a longer text it is part of,
// and when in doubt the send asks. A value they saw with something hidden in it
// is not confirmed, because they do not know what it was.
func confirmedByPerson(target string, edits []pgstore.ReviewEdit, red *redact.Redactor) bool {
	if red.PlaceholderIn(target) != "" {
		return false
	}
	return slices.ContainsFunc(edits, func(e pgstore.ReviewEdit) bool {
		return e.Confirmed && slices.Contains(collectStrings(e.Edited), target)
	})
}

// withRedacted is targets plus what the redactor makes of each, when it
// changes anything.
func withRedacted(targets []string, red *redact.Redactor) []string {
	out := append([]string(nil), targets...)
	for _, t := range targets {
		if r := red.Apply(t); r != t {
			out = append(out, r)
		}
	}
	return out
}
