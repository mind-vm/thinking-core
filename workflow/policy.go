package workflow

import (
	"context"
	"encoding/json"
	"net/url"
	"slices"
	"strings"
	"sync"

	"github.com/mind-vm/thinking-core/sandbox"
)

// tenantPolicy is tenants.policy: what an operator allows all of a tenant's
// agents without asking.
type tenantPolicy struct {
	// AllowHosts are hosts an External call may reach unasked. Exact host
	// names: a wildcard that is easy to write is easy to write too broadly.
	AllowHosts []string `json:"allow_hosts"`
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
//     allow_irreversible, else asked.
//
// An unknown class is asked: a class added to the core later fails closed.
func (e *Engine) policyFor(ag Agent, def Definition) sandbox.Policy {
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
				return sandbox.Allow()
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
