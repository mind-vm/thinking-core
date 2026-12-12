package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"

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
	// The tenant's rules are read when an External call first needs them,
	// not per phase: most phases make none.
	var (
		once  sync.Once
		rules tenantPolicy
		err   error
	)
	load := func(ctx context.Context) (tenantPolicy, error) {
		once.Do(func() {
			var raw string
			if err = e.pool.QueryRow(ctx, `SELECT policy::text FROM tenants WHERE id = $1`, ag.TenantID).Scan(&raw); err == nil {
				err = json.Unmarshal([]byte(raw), &rules)
			}
		})
		return rules, err
	}
	return sandbox.PolicyFunc(func(ctx context.Context, c sandbox.Call) sandbox.Decision {
		switch c.Class {
		case sandbox.Read, sandbox.Compute, sandbox.Write:
			return sandbox.Allow()
		case sandbox.External:
			r, err := load(ctx)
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
				return e.taintVerdict(ctx, ag, def, c, specs, phase)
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
func (e *Engine) taintVerdict(ctx context.Context, ag Agent, def Definition, c sandbox.Call, specs *specIndex, phase *pgstore.Phase) sandbox.Decision {
	if specs == nil {
		return sandbox.Allow()
	}
	names := specs.taintSources()
	if len(names) == 0 {
		return sandbox.Allow()
	}
	results, err := e.store.CallResults(ctx, ag.ID, names, taintSourceLimit)
	var trusted []string
	if err == nil {
		trusted, err = e.store.HumanTexts(ctx, ag.ID)
	}
	if err != nil {
		return sandbox.Approve(c.Name + " could not be checked against content a third party wrote, so a person has to approve it first.")
	}
	if phase != nil {
		for _, st := range phase.Written() {
			if st.SessionID == ag.ID && (st.StepType == "user" || st.StepType == "resume") {
				trusted = append(trusted, st.Content)
			}
		}
	}
	trusted = append(trusted, def.SystemPrompt)
	for _, r := range results {
		if target, ok := tainted(c.Targets, collectStrings(r.Result), trusted); ok {
			return sandbox.Approve(fmt.Sprintf("%s's target %s appears in content read by %s, which a third party wrote, so a person has to approve it first.", c.Name, target, r.Name))
		}
	}
	return sandbox.Allow()
}
