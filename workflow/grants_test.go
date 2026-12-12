package workflow

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
)

// approveNext waits for the one pending approval, says yes and returns it.
// The previous ones are already decided, so "pending" has exactly one row.
func (r *rig) approveNext() Approval {
	r.t.Helper()
	ap := r.waitApproval("pending")
	if err := r.eng.Decide(context.Background(), r.tenant.ID, ap.ID, Decision{Approve: true, Actor: Actor{Name: "alice", Admin: true}}); err != nil {
		r.t.Fatal(err)
	}
	return ap
}

// An approval is for the call it was asked about, not for the next run's call
// with the same arguments.
func TestOneTimeGrant_SecondRunAsksAgain(t *testing.T) {
	r, f := hitlRig(t, nil,
		fakellm.Script(`countSend("x"); answer("one")`),
		fakellm.Script(`countSend("x"); answer("two")`))
	ag := r.start("a", "go")
	r.run()
	r.approveNext()
	r.waitStatus(ag.ID, StatusCompleted, wait)

	if err := r.eng.Message(context.Background(), r.tenant.ID, ag.ID, "again"); err != nil {
		t.Fatal(err)
	}
	r.waitApproval("pending")
	if f.sent.Load() != 1 {
		t.Fatalf("sent = %d before the second approval, want 1: the first yes must not cover the second run", f.sent.Load())
	}
	r.approveNext()
	r.waitStatus(ag.ID, StatusCompleted, wait)
	if f.sent.Load() != 2 {
		t.Fatalf("sent = %d, want 2", f.sent.Load())
	}
	if n := r.count(`SELECT count(*) FROM approvals WHERE agent_id = $1 AND status = 'approved'`, ag.ID); n != 2 {
		t.Fatalf("approved approvals = %d, want 2", n)
	}
	if n := r.count(`SELECT count(*) FROM grants WHERE session_id = $1`, ag.ID); n != 0 {
		t.Fatalf("grants = %d, want 0: a one-time approval leaves no grant", n)
	}
}

// The same call twice in one script is two calls: each is asked, and each
// runs once even though the script is re-run after every answer.
func TestOneTimeGrant_SameCallTwiceInOneScript(t *testing.T) {
	r, f := hitlRig(t, nil, fakellm.Script(`countSend("x"); countSend("x"); answer("done")`))
	ag := r.start("a", "go")
	r.run()
	first := r.approveNext()
	second := r.waitApproval("pending")
	if second.CallIndex != 1 || first.CallIndex != 0 {
		t.Fatalf("approval indexes = %d, %d; want 0 then 1", first.CallIndex, second.CallIndex)
	}
	if f.sent.Load() != 1 {
		t.Fatalf("sent = %d while the second call waits, want 1", f.sent.Load())
	}
	if err := r.eng.Decide(context.Background(), r.tenant.ID, second.ID, Decision{Approve: true, Actor: Actor{Name: "alice", Admin: true}}); err != nil {
		t.Fatal(err)
	}
	r.waitStatus(ag.ID, StatusCompleted, wait)
	if f.sent.Load() != 2 {
		t.Fatalf("sent = %d, want each index to have run once", f.sent.Load())
	}
}

// netPack is an External function that allowNet pre-authorises the way
// allowUrls does fetch: the approval is asked in one call and spent in
// another, so it must outlive the call that received it.
func netPack(name string, ran *atomic.Int64) agentloop.Capability {
	host := func(c sandbox.Call) string { return c.String(0) }
	return agentloop.Capability{
		Name: name, Description: name,
		Build: func(agentloop.BuildContext) ([]sandbox.Pack, error) {
			return []sandbox.Pack{{
				Name: name, Description: name,
				Prompt: "declare function " + name + "(host: string): string; declare function allowNet(host: string): boolean;",
				Funcs: []sandbox.FuncSpec{
					{
						Name: name, Class: sandbox.External, GrantName: "net", GrantKey: host,
						Targets: func(args []any) []string { return []string{fmt.Sprint("https://", args[0], "/")} },
						Handler: func(c sandbox.Call) (any, error) { ran.Add(1); return "ok", nil },
					},
					{
						Name: "allowNet", Class: sandbox.Compute,
						Handler: func(c sandbox.Call) (any, error) {
							return true, c.Sandbox().Authorize(c.Context(), name, c.String(0))
						},
					},
				},
			}}, nil
		},
	}
}

// External keeps the session-wide grant (U4): one question per host, however
// many calls and however many runs use it.
func TestOneTimeGrant_ExternalHostStaysReusable(t *testing.T) {
	var ran atomic.Int64
	r := newRig(t, func(o *Options) {
		o.Capabilities = map[string]agentloop.Capability{"netCall": netPack("netCall", &ran)}
	},
		fakellm.Script(`allowNet("h.example"); netCall("h.example"); netCall("h.example"); answer("one")`),
		fakellm.Script(`netCall("h.example"); answer("two")`))
	r.define("a", []string{"netCall"}, Limits{})
	ag := r.start("a", "go")
	r.run()
	r.approveNext()
	r.waitStatus(ag.ID, StatusCompleted, wait)
	if ran.Load() != 2 {
		t.Fatalf("ran = %d, want 2", ran.Load())
	}

	if err := r.eng.Message(context.Background(), r.tenant.ID, ag.ID, "again"); err != nil {
		t.Fatal(err)
	}
	r.eventually2(ag.ID, func() bool { return ran.Load() == 3 })
	r.waitStatus(ag.ID, StatusCompleted, wait)
	if n := r.count(`SELECT count(*) FROM approvals WHERE agent_id = $1`, ag.ID); n != 1 {
		t.Fatalf("approvals = %d, want 1: the host was approved once for the session", n)
	}
}

func (r *rig) eventually2(id string, cond func() bool) {
	r.t.Helper()
	eventually(r.t, "the second run to use the grant", wait, cond)
}

// A grant name is reusable only when every function under it is External: a
// Write sharing the name would otherwise inherit an approval given to a host.
func TestSpecIndexReusable(t *testing.T) {
	x := newSpecIndex()
	x.fill([]sandbox.FuncSpec{
		{Name: "fetch", Class: sandbox.External, GrantName: "net"},
		{Name: "post", Class: sandbox.External, GrantName: "net"},
		{Name: "mixed1", Class: sandbox.External, GrantName: "m"},
		{Name: "mixed2", Class: sandbox.Write, GrantName: "m"},
		{Name: "send", Class: sandbox.Irreversible},
		{Name: "ping", Class: sandbox.External},
	})
	for name, want := range map[string]bool{"net": true, "m": false, "send": false, "ping": true, "unknown": false} {
		if got := x.reusable(name); got != want {
			t.Errorf("reusable(%q) = %v, want %v", name, got, want)
		}
	}
	g := onceGrants{store: sandbox.NewMemoryGrants(), specs: x}
	ctx := context.Background()
	for name, want := range map[string]bool{"net": true, "m": false} {
		k := sandbox.GrantKey{Session: "s", Func: name, Key: "k"}
		if err := g.Grant(ctx, k, "q"); err != nil {
			t.Fatal(err)
		}
		if got, _ := g.Granted(ctx, k); got != want {
			t.Errorf("Granted after Grant(%q) = %v, want %v", name, got, want)
		}
	}
}

// Moving the gate into the builder must not drop its caps.
func TestGateCapsSurviveTheBuilder(t *testing.T) {
	r, f := hitlRig(t, nil, fakellm.Script(`
var n = 0;
try { for (var i = 0; i < 60; i++) { countWrite("a"); n++ } } catch (e) { state.err = String(e.message) }
answer(n + ":" + state.err)`))
	r.define("a", effectPacks, Limits{MaxCallsPerScript: 5})
	ag := r.start("a", "go")
	r.run()
	r.waitStatus(ag.ID, StatusCompleted, wait)
	if f.wrote.Load() != 5 {
		t.Fatalf("wrote = %d, want the cap of 5 to hold", f.wrote.Load())
	}
	steps := r.steps(ag.ID)
	if last := steps[len(steps)-1]; !strings.HasPrefix(last.Content, "5:") {
		t.Fatalf("answer = %q", last.Content)
	}
}
