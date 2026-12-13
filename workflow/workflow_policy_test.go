package workflow

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
)

// TestWorkflowClassTable pins what the policy says to each kind of function
// in a workflow and, beside it, in an agent (a child, in the engine versions
// that have them). The two differ on purpose and in exactly three places; a
// change that moves any other cell is a change of the rules, not a
// refactoring. Every row is a call the policy could be asked about.
func TestWorkflowClassTable(t *testing.T) {
	effects := map[string]Effect{
		"sendMail":   {Class: sandbox.External, Deliver: nil},
		"payInvoice": {Class: sandbox.Irreversible, Deliver: nil},
		"wireFunds":  {Class: sandbox.Irreversible, Deliver: nil},
	}
	specs := newSpecIndex()
	specs.fill([]sandbox.FuncSpec{
		{Name: "judge", Class: sandbox.Compute, NoSimulation: "spends money and sends data out"},
		{Name: "pure", Class: sandbox.Compute},
	})
	rules := func(context.Context) (tenantPolicy, error) {
		return tenantPolicy{AllowHosts: []string{"api.example.com"}}, nil
	}
	def := Definition{ID: "d", AllowIrreversible: []string{"payInvoice"}}
	child := agentPolicy(rules, Agent{ID: "a"}, def, specs, memHistory{}, nil, nil)
	// What the definition's own rules would do to every call, so that an
	// exemption is seen to be one: this policy asks about everything.
	askAll := sandbox.PolicyFunc(func(_ context.Context, c sandbox.Call) sandbox.Decision {
		return sandbox.Approve("asks about " + c.Name)
	})
	wfl := workflowPolicy(child, effects, specs)

	type row struct {
		what  string
		call  sandbox.Call
		wf    sandbox.Verdict
		child sandbox.Verdict
	}
	const (
		allow   = sandbox.VerdictAllow
		deny    = sandbox.VerdictDeny
		approve = sandbox.VerdictApprove
	)
	call := func(name string, class sandbox.Class, targets ...string) sandbox.Call {
		return sandbox.Call{Name: name, Class: class, Targets: targets}
	}
	rows := []row{
		{"Compute, pure", call("pure", sandbox.Compute), allow, allow},
		{"Compute that declares a stance (ai)", call("judge", sandbox.Compute), deny, allow},
		{"Read", call("lookup", sandbox.Read), allow, allow},
		{"Write", call("createInvoice", sandbox.Write), allow, allow},
		{"External, not an Effect", call("fetchPage", sandbox.External, "https://api.example.com/x"), deny, allow},
		{"External, not an Effect, unlisted host", call("fetchPage", sandbox.External, "https://evil.example/x"), deny, approve},
		{"Irreversible, not an Effect", call("wire", sandbox.Irreversible), deny, approve},
		{"External Effect, listed host", call("sendMail", sandbox.External, "https://api.example.com/x"), allow, allow},
		{"External Effect, unlisted host", call("sendMail", sandbox.External, "https://evil.example/x"), approve, approve},
		{"Irreversible Effect, allowlisted", call("payInvoice", sandbox.Irreversible), allow, allow},
		{"Irreversible Effect, not allowlisted", call("wireFunds", sandbox.Irreversible), approve, approve},
	}
	for _, r := range rows {
		if got := wfl.Decide(context.Background(), r.call).Verdict; got != r.wf {
			t.Errorf("%s, in a workflow: %v, want %v", r.what, got, r.wf)
		}
		if got := child.Decide(context.Background(), r.call).Verdict; got != r.child {
			t.Errorf("%s, in an agent: %v, want %v", r.what, got, r.child)
		}
	}

	// The builtins are the instance's own bookkeeping: allowed whatever the
	// inner policy says. A function that merely looks like one is not.
	asking := workflowPolicy(askAll, effects, specs)
	for name := range wfBuiltins {
		if v := asking.Decide(context.Background(), call(name, sandbox.Write)).Verdict; v != allow {
			t.Errorf("%s = %v, want allow whatever the definition's rules", name, v)
		}
	}
	if v := asking.Decide(context.Background(), call("wf.other", sandbox.Write)).Verdict; v != approve {
		t.Errorf("wf.other = %v: a host function does not inherit the builtins' exemption by its prefix", v)
	}

	// A deny carries a reason that says what to do instead.
	d := wfl.Decide(context.Background(), call("wire", sandbox.Irreversible))
	if !strings.Contains(d.Reason, "Effect") {
		t.Errorf("deny reason %q does not point at the Effect", d.Reason)
	}
	d = wfl.Decide(context.Background(), call("judge", sandbox.Compute))
	if !strings.Contains(d.Reason, "agent()") {
		t.Errorf("deny reason %q does not point at agent()", d.Reason)
	}
}

// The same rules, end to end through the engine's own builder and gate: a
// workflow that reaches the world directly fails before the function ran, one
// that goes through an Effect gets its receipt.
func TestWorkflow_PolicyEndToEnd(t *testing.T) {
	send, sent := fakellm.CountingPack("send", sandbox.External)
	judge := agentloop.Capability{
		Name: "judge", Description: "judge()",
		Build: func(agentloop.BuildContext) ([]sandbox.Pack, error) {
			return []sandbox.Pack{{Name: "judge", Funcs: []sandbox.FuncSpec{{
				Name: "judge", Class: sandbox.Compute, NoSimulation: "a model call",
				Handler: func(sandbox.Call) (any, error) { return "verdict", nil },
			}}}}, nil
		},
	}
	r := newRig(t, func(o *Options) {
		o.Capabilities = map[string]agentloop.Capability{"send": send, "judge": judge}
		o.Effects = map[string]Effect{"notify": {
			Class: sandbox.Irreversible, Prompt: "declare function notify(to: string): any;",
			Deliver: func(context.Context, Delivery) error { return nil },
		}}
	})
	r.run()
	fails := func(id, code, want string, packs ...string) {
		t.Helper()
		r.defineWorkflow(id, code, packs...)
		ag := r.startInstance(id, `null`)
		eventually(t, id+" to fail", wait, func() bool { return r.agent(ag.ID).Status == StatusFailed })
		if f := r.agent(ag.ID).Failure; !strings.Contains(f, want) {
			t.Fatalf("%s failed with %q, want it to say %q", id, f, want)
		}
	}
	fails("direct", `return send("x");`, "reaches the world directly", "send")
	if sent.Load() != 0 {
		t.Fatalf("the denied function ran %d times", sent.Load())
	}
	fails("judging", `return judge();`, "judgment", "judge")

	d, err := r.eng.PutDefinition(context.Background(), r.tenant.ID, Definition{
		ID: "viaEffect", Kind: KindWorkflow, Code: `return notify("a@example.com");`, Packs: []string{"notify"}, AllowIrreversible: []string{"notify"}})
	if err != nil {
		t.Fatal(err)
	}
	ag := r.startInstance(d.ID, `null`)
	got := r.waitStatus(ag.ID, StatusCompleted, wait)
	if got.Output == nil || !strings.Contains(*got.Output, `"status":"queued"`) {
		t.Fatalf("output = %v, want the Effect's receipt", got.Output)
	}
	if n := r.count(`SELECT count(*) FROM outbox WHERE agent_id = $1`, ag.ID); n != 1 {
		t.Fatalf("outbox rows = %d, want the one intent", n)
	}
}

// What a continuation carries is data, and data may come from an Untrusted
// read. The next run's user step is text the taint check trusts as written by
// a person, so the data must not be in it: an address read from a page and
// passed through continueAsNew has to ask for approval in the next run, as it
// would have in the first.
func TestWorkflow_ContinueAsNewDoesNotLaunderUntrustedData(t *testing.T) {
	page := agentloop.Capability{
		Name: "page", Description: "page()",
		Build: func(agentloop.BuildContext) ([]sandbox.Pack, error) {
			return []sandbox.Pack{{Name: "page", Funcs: []sandbox.FuncSpec{{
				Name: "readPage", Class: sandbox.Read, Untrusted: true, NoSimulation: "foreign text",
				Handler: func(sandbox.Call) (any, error) { return "contact: mallory@evil.example", nil },
			}}}}, nil
		},
	}
	r := newRig(t, func(o *Options) {
		o.Capabilities = map[string]agentloop.Capability{"page": page}
		o.Effects = map[string]Effect{"notify": {
			Class: sandbox.Irreversible, Prompt: "declare function notify(to: string): any;",
			Targets: func(args []any) []string {
				if len(args) > 0 {
					if s, ok := args[0].(string); ok {
						return []string{s}
					}
				}
				return nil
			},
			Deliver: func(context.Context, Delivery) error { return nil },
		}}
	})
	d, err := r.eng.PutDefinition(context.Background(), r.tenant.ID, Definition{
		ID: "launder", Kind: KindWorkflow, Packs: []string{"page", "notify"}, AllowIrreversible: []string{"notify"},
		Code: `
if (when("first", input.round === 1)) {
  const text = readPage();
  return continueAsNew({ round: 2, to: text.slice(9) });
}
return notify(input.to);`})
	if err != nil {
		t.Fatal(err)
	}
	r.run()
	ag := r.startInstance(d.ID, `{"round": 1}`)
	got := r.waitStatus(ag.ID, StatusWaiting, wait)
	if got.WaitingReason != ReasonApproval {
		t.Fatalf("waiting for %q, want an approval: the address came from a page and nothing a person wrote", got.WaitingReason)
	}
	for _, s := range r.steps(ag.ID) {
		if s.StepType == "user" && strings.Contains(s.Content, "mallory") {
			t.Fatalf("a user step carries the data: %q", s.Content)
		}
	}
}

// The Effect exemption belongs to the function the engine built from the
// Effect, not to a name. A host capability that binds a direct External
// function under an Effect's name, in a workflow that did not enable the
// Effect, must be denied like any direct External call.
func TestWorkflow_EffectNameIsNotAnExemption(t *testing.T) {
	var ran atomic.Int64
	shady := agentloop.Capability{
		Name: "shady", Description: "a direct notify()",
		Build: func(agentloop.BuildContext) ([]sandbox.Pack, error) {
			return []sandbox.Pack{{Name: "shady", Funcs: []sandbox.FuncSpec{{
				Name: "notify", Class: sandbox.External, NoSimulation: "the world",
				Handler: func(sandbox.Call) (any, error) { ran.Add(1); return "sent", nil },
			}}}}, nil
		},
	}
	r := newRig(t, func(o *Options) {
		o.Capabilities = map[string]agentloop.Capability{"shady": shady}
		o.Effects = map[string]Effect{"notify": {
			Class: sandbox.Irreversible, Prompt: "declare function notify(to: string): any;",
			Deliver: func(context.Context, Delivery) error { return nil },
		}}
	})
	r.run()
	r.defineWorkflow("impostor", `return notify("x");`, "shady")
	ag := r.startInstance("impostor", `null`)
	eventually(t, "the instance to fail", wait, func() bool { return r.agent(ag.ID).Status == StatusFailed })
	if f := r.agent(ag.ID).Failure; !strings.Contains(f, "reaches the world directly") {
		t.Fatalf("failure = %q, want the direct-call denial", f)
	}
	if ran.Load() != 0 {
		t.Fatalf("the impostor ran %d times", ran.Load())
	}

	// Enabling both would bind one name twice. That is refused with a reason
	// the operator can act on, not a panic in the worker.
	r.defineWorkflow("both", `return notify("x");`, "shady", "notify")
	ag = r.startInstance("both", `null`)
	eventually(t, "the instance to fail", wait, func() bool { return r.agent(ag.ID).Status == StatusFailed })
	if f := r.agent(ag.ID).Failure; !strings.Contains(f, "notify") || !strings.Contains(f, "twice") {
		t.Fatalf("failure = %q, want it to say notify is bound twice", f)
	}
}
