package sandbox

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mind-vm/goja"
)

type approvalsFunc func(c Call, question, reason string) (bool, error)

func (f approvalsFunc) RequestApproval(_ context.Context, c Call, q, r string) (bool, error) {
	return f(c, q, r)
}

// gateSandbox builds a sandbox whose functions are bound by Func, the way
// every pack's are, with a recording handler per name.
func gateSandbox(t *testing.T, policy Policy, specs ...FuncSpec) *Sandbox {
	t.Helper()
	s := New()
	s.policy = policy
	for _, sp := range specs {
		s.Func(sp)
	}
	return s
}

func echo(name string, class Class, ran *int) FuncSpec {
	return FuncSpec{Name: name, Class: class, Handler: func(c Call) (any, error) {
		*ran++
		return "ran " + name, nil
	}}
}

func run(t *testing.T, s *Sandbox, code string) string {
	t.Helper()
	logs, _, err := s.ExecuteTurn(code, nil)
	if err != nil {
		t.Fatalf("ExecuteTurn: %v\ncode: %s", err, code)
	}
	return logs
}

func TestGateDenyThrowsReasonAndSkipsHandler(t *testing.T) {
	var ran int
	s := gateSandbox(t, PolicyFunc(func(context.Context, Call) Decision { return Deny("no, because") }),
		echo("danger", Irreversible, &ran))
	got := run(t, s, `try { danger() } catch (e) { log(e.message) }`)
	if got != "danger: no, because" {
		t.Errorf("message = %q", got)
	}
	if ran != 0 {
		t.Error("the handler ran after a deny")
	}
}

func TestGateApproveWithoutApprovalsThrowsTheReason(t *testing.T) {
	var ran int
	s := gateSandbox(t, PolicyFunc(func(_ context.Context, c Call) Decision {
		if c.Name == "a" {
			return Approve("a needs a yes")
		}
		return Approve("")
	}), echo("a", Write, &ran), echo("b", Write, &ran))
	got := run(t, s, `try { a() } catch (e) { log(e.message) } try { b() } catch (e) { log(e.message) }`)
	want := "a: a needs a yes\nb: needs a person's approval and none is available in this run. Do the task without it, and say plainly what you could not do."
	if got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
	if ran != 0 {
		t.Error("a handler ran without approval")
	}
}

func approveAll() Policy {
	return PolicyFunc(func(context.Context, Call) Decision { return Approve("needs approval") })
}

func TestGateAsksOnceThenTheGrantHolds(t *testing.T) {
	var ran, asked int
	var questions []string
	s := gateSandbox(t, approveAll(), FuncSpec{Name: "w", Class: Write, Handler: func(c Call) (any, error) { ran++; return true, nil }})
	s.SetGate(GateConfig{Approvals: approvalsFunc(func(_ Call, q, _ string) (bool, error) {
		asked++
		questions = append(questions, q)
		return true, nil
	})})

	run(t, s, `w("a"); w("a"); w("b"); w("a")`)
	if asked != 2 {
		t.Errorf("asked %d times, want 2 (once per distinct argument list): %v", asked, questions)
	}
	if ran != 4 {
		t.Errorf("handler ran %d times, want 4", ran)
	}
	if want := `Allow the agent to call w()?`; questions[0] != want {
		t.Errorf("default question = %q, want %q", questions[0], want)
	}
}

func TestGateGrantsAreSharedByGrantNameAndKey(t *testing.T) {
	var asked int
	h := func(c Call) (any, error) { return true, nil }
	key := func(c Call) string { return c.String(0) }
	s := gateSandbox(t, approveAll(),
		FuncSpec{Name: "writeIt", Class: Write, GrantName: "ws.write", GrantKey: key, Handler: h},
		FuncSpec{Name: "editIt", Class: Write, GrantName: "ws.write", GrantKey: key, Handler: h},
		FuncSpec{Name: "whole", Class: Irreversible, GrantKey: func(Call) string { return "" }, Handler: h},
	)
	s.SetGate(GateConfig{Approvals: approvalsFunc(func(Call, string, string) (bool, error) { asked++; return true, nil })})

	run(t, s, `writeIt("x.txt", "1"); editIt("x.txt", "2"); editIt("y.txt")`)
	if asked != 2 {
		t.Errorf("asked %d times, want 2: one per path, shared across functions", asked)
	}
	asked = 0
	run(t, s, `whole(1); whole(2); whole({a: 3})`)
	if asked != 1 {
		t.Errorf("a function whose GrantKey is empty asked %d times, want 1", asked)
	}
}

func TestGateGrantsAreScopedToTheSession(t *testing.T) {
	grants := NewMemoryGrants()
	var asked int
	cfg := GateConfig{Grants: grants, Approvals: approvalsFunc(func(Call, string, string) (bool, error) { asked++; return true, nil })}
	spec := FuncSpec{Name: "w", Class: Write, Handler: func(Call) (any, error) { return true, nil }}

	for _, id := range []string{"s1", "s1", "s2"} {
		s := gateSandbox(t, approveAll(), spec)
		s.SetGate(cfg)
		s.SetSession(Session{ID: id})
		run(t, s, `w()`)
	}
	if asked != 2 {
		t.Errorf("asked %d times, want 2: the second s1 sandbox shares the store, s2 does not", asked)
	}
}

func TestGateDeclineIsRememberedInTheSandboxNotInTheStore(t *testing.T) {
	grants := &countingGrants{inner: NewMemoryGrants()}
	var asked, ran int
	s := gateSandbox(t, approveAll(), FuncSpec{Name: "w", Class: Write, Handler: func(Call) (any, error) { ran++; return true, nil }})
	s.SetGate(GateConfig{Grants: grants, Approvals: approvalsFunc(func(Call, string, string) (bool, error) { asked++; return false, nil })})

	got := run(t, s, `try { w(1) } catch (e) { log(e.message) } try { w(1) } catch (e) { log(e.message) }`)
	lines := strings.Split(got, "\n")
	if !strings.HasPrefix(lines[0], "w: the user declined this") {
		t.Errorf("first refusal = %q", lines[0])
	}
	if want := "w: the user declined this earlier in this run; do not retry, do it another way or say what you could not do"; lines[1] != want {
		t.Errorf("second refusal = %q, want %q", lines[1], want)
	}
	if asked != 1 || ran != 0 {
		t.Errorf("asked %d, ran %d: a declined call must not ask again nor run", asked, ran)
	}
	if grants.grants != 0 {
		t.Error("a decline reached the GrantStore")
	}
}

type countingGrants struct {
	inner  GrantStore
	mu     sync.Mutex
	grants int
}

func (g *countingGrants) Granted(ctx context.Context, k GrantKey) (bool, error) {
	return g.inner.Granted(ctx, k)
}
func (g *countingGrants) Grant(ctx context.Context, k GrantKey, label string) error {
	g.mu.Lock()
	g.grants++
	g.mu.Unlock()
	return g.inner.Grant(ctx, k, label)
}

func TestGateAskFailureCarriesTheReason(t *testing.T) {
	s := gateSandbox(t, approveAll(), FuncSpec{Name: "w", Class: Write, Handler: func(Call) (any, error) { return true, nil }})
	s.SetGate(GateConfig{Approvals: approvalsFunc(func(Call, string, string) (bool, error) { return false, errors.New("no terminal") })})
	got := run(t, s, `try { w() } catch (e) { log(e.message) }`)
	if got != "w: needs approval (could not ask: no terminal)" {
		t.Errorf("got %q", got)
	}
}

// A person who takes a minute to say yes must not spend the script's
// execution budget doing it.
func TestGateSlowApprovalDoesNotTripTheExecTimeout(t *testing.T) {
	s := gateSandbox(t, approveAll(), FuncSpec{Name: "w", Class: Write, Handler: func(Call) (any, error) { return true, nil }})
	s.SetExecTimeout(150 * time.Millisecond)
	s.SetGate(GateConfig{Approvals: AskForApproval(requesterFunc(func(InputRequestData) (any, error) {
		time.Sleep(400 * time.Millisecond)
		return true, nil
	}))})
	if got := run(t, s, `log(w())`); got != "true" {
		t.Errorf("got %q", got)
	}
}

type requesterFunc func(InputRequestData) (any, error)

func (f requesterFunc) Request(r InputRequestData) (any, error) { return f(r) }

func TestGateValidateRunsBeforeThePolicy(t *testing.T) {
	var decided, asked int
	s := gateSandbox(t, PolicyFunc(func(context.Context, Call) Decision { decided++; return Approve("x") }),
		FuncSpec{Name: "w", Class: Write,
			Validate: func(c Call) error {
				if c.String(0) == "" {
					return errors.New("w: path is required")
				}
				return nil
			},
			Handler: func(Call) (any, error) { return true, nil }})
	s.SetGate(GateConfig{Approvals: approvalsFunc(func(Call, string, string) (bool, error) { asked++; return true, nil })})
	got := run(t, s, `try { w() } catch (e) { log(e.message) }`)
	if got != "w: path is required" || decided != 0 || asked != 0 {
		t.Errorf("message %q, decided %d, asked %d", got, decided, asked)
	}
}

func TestGateCallCapIsOffByDefault(t *testing.T) {
	var ran int
	s := gateSandbox(t, nil, echo("f", Read, &ran))
	run(t, s, `for (let i = 0; i < 300; i++) f()`)
	if ran != 300 {
		t.Errorf("ran %d, want 300", ran)
	}
}

func TestGateCallCapAppliesAndResetsEachScript(t *testing.T) {
	var ran int
	var indices []int
	s := gateSandbox(t, nil, FuncSpec{Name: "f", Class: Read, Handler: func(c Call) (any, error) {
		ran++
		indices = append(indices, c.Index)
		return nil, nil
	}})
	s.SetGate(GateConfig{MaxCalls: 3})

	got := run(t, s, `for (let i = 0; i < 5; i++) { try { f() } catch (e) { log(e.message); break } }`)
	want := "f: this script already made 3 host calls. Save progress in state, finish this script, and continue in the next one."
	if got != want {
		t.Errorf("got %q", got)
	}
	if fmt.Sprint(indices) != "[0 1 2]" {
		t.Errorf("indices = %v", indices)
	}
	run(t, s, `f(); f(); f()`)
	if fmt.Sprint(indices) != "[0 1 2 0 1 2]" {
		t.Errorf("the counter did not reset for the next script: %v", indices)
	}
}

func TestGateResultCap(t *testing.T) {
	big := strings.Repeat("x", 3000)
	handler := func(Call) (any, error) { return big, nil }
	t.Run("none by default", func(t *testing.T) {
		s := gateSandbox(t, nil, FuncSpec{Name: "f", Class: Read, Handler: handler})
		if got := run(t, s, `log(f().length)`); got != "3000" {
			t.Errorf("got %q", got)
		}
	})
	t.Run("the gate's cap", func(t *testing.T) {
		s := gateSandbox(t, nil, FuncSpec{Name: "f", Class: Read, Handler: handler})
		s.SetGate(GateConfig{MaxResultBytes: 2048})
		got := run(t, s, `try { f() } catch (e) { log(e.message) }`)
		want := "f: the result is 3 KB, over the 2 KB one call may return. Ask for less (a narrower query, a range, a limit) and work in parts."
		if got != want {
			t.Errorf("got %q", got)
		}
	})
	t.Run("a function's own cap wins over the gate's", func(t *testing.T) {
		s := gateSandbox(t, nil,
			FuncSpec{Name: "f", Class: Read, MaxResultBytes: 4096, Handler: handler},
			FuncSpec{Name: "g", Class: Read, Handler: handler})
		s.SetGate(GateConfig{MaxResultBytes: 2048})
		got := run(t, s, `log(f().length); try { g() } catch (e) { log("g refused") }`)
		if got != "3000\ng refused" {
			t.Errorf("got %q", got)
		}
	})
	t.Run("a structured result is measured as JSON", func(t *testing.T) {
		s := gateSandbox(t, nil, FuncSpec{Name: "f", Class: Read, Handler: func(Call) (any, error) {
			return []map[string]any{{"k": big}}, nil
		}})
		s.SetGate(GateConfig{MaxResultBytes: 1024})
		if got := run(t, s, `try { f() } catch (e) { log("refused") }`); got != "refused" {
			t.Errorf("got %q", got)
		}
	})
	t.Run("a goja value is not measured", func(t *testing.T) {
		s := gateSandbox(t, nil, FuncSpec{Name: "f", Class: Read, Handler: func(c Call) (any, error) {
			return c.Runtime().ToValue(big), nil
		}})
		s.SetGate(GateConfig{MaxResultBytes: 1024})
		if got := run(t, s, `log(f().length)`); got != "3000" {
			t.Errorf("got %q", got)
		}
	})
}

func TestGateHandlerPanicBecomesAJSError(t *testing.T) {
	s := gateSandbox(t, nil, FuncSpec{Name: "f", Class: Read, Handler: func(Call) (any, error) {
		var m map[string]int
		m["x"] = 1
		return nil, nil
	}})
	got := run(t, s, `try { f() } catch (e) { log(e.message) } log("still running")`)
	if !strings.HasPrefix(got, "f: internal error (") || !strings.Contains(got, "This is a host bug, not your script; try another approach.") || !strings.HasSuffix(got, "still running") {
		t.Errorf("got %q", got)
	}
}

func TestGateHandlerErrorsAndThrowsAreCatchableVerbatim(t *testing.T) {
	s := gateSandbox(t, nil,
		FuncSpec{Name: "bad", Class: Read, Handler: func(Call) (any, error) { return nil, errors.New("bad: it broke") }},
		FuncSpec{Name: "thrower", Class: Read, Handler: func(c Call) (any, error) {
			panic(c.Runtime().NewGoError(errors.New("thrower: by the book")))
		}})
	got := run(t, s, `try { bad() } catch (e) { log(e.message) } try { thrower() } catch (e) { log(e.message) }`)
	if got != "bad: it broke\nthrower: by the book" {
		t.Errorf("got %q", got)
	}
}

// A handler that calls back into JS and is interrupted must not turn the
// timeout into a catchable error: the script has to stop.
func TestGateInterruptInsideAHandlerStillStopsTheScript(t *testing.T) {
	s := gateSandbox(t, nil, FuncSpec{Name: "cb", Class: Compute, Handler: func(c Call) (any, error) {
		fn, ok := goja.AssertFunction(c.Value(0))
		if !ok {
			return nil, errors.New("cb: want a function")
		}
		_, err := fn(goja.Undefined())
		return nil, err
	}})
	s.SetExecTimeout(100 * time.Millisecond)
	done := make(chan error, 1)
	go func() {
		_, _, err := s.ExecuteTurn(`try { cb(function () { while (true) {} }) } catch (e) {} while (true) {}`, nil)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "timeout") {
			t.Errorf("err = %v, want the execution timeout", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the script outlived its timeout")
	}
}

func TestGateEmitsACallEvent(t *testing.T) {
	var events []Event
	s := gateSandbox(t, PolicyFunc(func(_ context.Context, c Call) Decision {
		if c.Name == "nope" {
			return Deny("closed")
		}
		return Allow()
	}),
		FuncSpec{Name: "f", Class: External, Targets: func(args []any) []string { return []string{fmt.Sprint(args[0])} },
			Handler: func(c Call) (any, error) { return "hello", nil }},
		FuncSpec{Name: "nope", Class: Write, Handler: func(Call) (any, error) { return nil, nil }},
		FuncSpec{Name: "key", Class: Read, Sensitive: true, Handler: func(Call) (any, error) { return "hunter2", nil }},
	)
	s.SetSession(Session{ID: "sess"})
	s.SetOnEvent(func(e Event) { events = append(events, e) })
	run(t, s, `f("https://x.test/"); try { nope() } catch (e) {} key("NAME")`)

	var calls []Event
	for _, e := range events {
		if e.Kind == EventCall {
			calls = append(calls, e)
		}
	}
	if len(calls) != 3 {
		t.Fatalf("got %d call events, want 3: %+v", len(calls), calls)
	}
	p := calls[0].Payload
	if p["name"] != "f" || p["class"] != "external" || p["index"] != 0 || p["verdict"] != "allow" || p["error"] != "" {
		t.Errorf("payload = %v", p)
	}
	if tg, _ := p["targets"].([]string); len(tg) != 1 || tg[0] != "https://x.test/" {
		t.Errorf("targets = %v", p["targets"])
	}
	if _, ok := p["ms"]; !ok {
		t.Error("no ms in payload")
	}
	if !strings.Contains(calls[0].Detail, "x.test") || !strings.Contains(calls[0].Result, "hello") {
		t.Errorf("detail %q result %q", calls[0].Detail, calls[0].Result)
	}
	if calls[1].Payload["verdict"] != "deny" || calls[1].Payload["error"] != "nope: closed" {
		t.Errorf("a denied call's payload = %v", calls[1].Payload)
	}
	if calls[2].Detail != "" || calls[2].Result != "" {
		t.Errorf("a sensitive call leaked its arguments or result: %+v", calls[2])
	}
}

func TestGateObserverHitSkipsTheHandler(t *testing.T) {
	var ran int
	obs := &fakeObserver{hit: true, result: "cached"}
	s := gateSandbox(t, nil, echo("f", Read, &ran))
	s.SetGate(GateConfig{Observer: obs})
	if got := run(t, s, `log(f())`); got != "cached" || ran != 0 {
		t.Errorf("got %q, handler ran %d times", got, ran)
	}

	obs.hit = false
	if got := run(t, s, `log(f())`); got != "ran f" || ran != 1 || obs.after != 1 {
		t.Errorf("got %q, ran %d, after %d", got, ran, obs.after)
	}
}

type fakeObserver struct {
	hit    bool
	result any
	after  int
}

func (o *fakeObserver) Before(context.Context, Call) (any, bool, error) { return o.result, o.hit, nil }
func (o *fakeObserver) After(context.Context, Call, any, error) error   { o.after++; return nil }

func TestCallArgumentAccessors(t *testing.T) {
	var got struct {
		s0, s1, s2 string
		n0, n1, n2 int
		m          map[string]any
		length     int
	}
	s := gateSandbox(t, nil, FuncSpec{Name: "f", Class: Read, Handler: func(c Call) (any, error) {
		got.s0, got.s1, got.s2 = c.String(0), c.String(1), c.String(9)
		got.n0, got.n1, got.n2 = c.Int(2, -1), c.Int(3, -1), c.Int(4, -1)
		got.m = c.Map(6)
		got.length = c.Len()
		return nil, nil
	}})
	run(t, s, `f(undefined, null, 7, 2.5, "x", 0, {k: 1})`)
	if got.s0 != "" || got.s1 != "" || got.s2 != "" {
		t.Errorf("String of undefined/null/missing = %q %q %q, want empty strings", got.s0, got.s1, got.s2)
	}
	if got.n0 != 7 || got.n1 != 2 || got.n2 != -1 {
		t.Errorf("Int = %d %d %d", got.n0, got.n1, got.n2)
	}
	if got.m["k"] != int64(1) || got.length != 7 {
		t.Errorf("Map = %v, Len = %d", got.m, got.length)
	}
}

func TestFuncRegistrationRules(t *testing.T) {
	ok := func(Call) (any, error) { return nil, nil }
	mustPanic := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Errorf("%s did not panic", name)
			}
		}()
		fn()
	}
	s := New()
	mustPanic("no class", func() { s.Func(FuncSpec{Name: "a", Handler: ok}) })
	mustPanic("no name", func() { s.Func(FuncSpec{Class: Read, Handler: ok}) })
	s.Func(FuncSpec{Name: "dup", Class: Read, Handler: ok})
	mustPanic("duplicate", func() { s.Func(FuncSpec{Name: "dup", Class: Read, Handler: ok}) })
}

func TestFuncBindsDottedGlobalsAndAliases(t *testing.T) {
	var ran int
	s := New()
	s.Func(FuncSpec{Name: "browser.goto", Class: External, Handler: func(Call) (any, error) { ran++; return "went", nil }})
	s.Func(FuncSpec{Name: "browser.text", Class: Read, Handler: func(Call) (any, error) { ran++; return "words", nil }})
	s.Func(FuncSpec{Name: "ai", Class: Compute, Aliases: []string{"_ai_text", "mod.deep.ai"}, Handler: func(Call) (any, error) { ran++; return "thought", nil }})

	got := run(t, s, `log(browser.goto(), browser.text(), ai(), _ai_text(), mod.deep.ai())`)
	if got != "went words thought thought thought" || ran != 5 {
		t.Errorf("got %q, ran %d", got, ran)
	}
	// Bound after New, and still there for the next script.
	if got := run(t, s, `log(typeof browser.goto, typeof _ai_text)`); got != "function function" {
		t.Errorf("a function bound after New did not survive: %q", got)
	}
}

func TestAuthorizeAsksWithoutRunning(t *testing.T) {
	var ran, asked int
	s := gateSandbox(t, PolicyFunc(func(_ context.Context, c Call) Decision {
		if len(c.Targets) == 1 && strings.Contains(c.Targets[0], "blocked") {
			return Deny("closed host")
		}
		return Approve("needs a yes")
	}), FuncSpec{Name: "fetch", Class: External, Targets: func(a []any) []string { return []string{fmt.Sprint(a[0])} },
		GrantKey: func(c Call) string { return c.Targets[0] },
		Handler:  func(Call) (any, error) { ran++; return nil, nil }})
	s.SetGate(GateConfig{Approvals: approvalsFunc(func(Call, string, string) (bool, error) { asked++; return true, nil })})

	ctx := context.Background()
	if err := s.Authorize(ctx, "fetch", "https://ok.test/"); err != nil {
		t.Errorf("Authorize: %v", err)
	}
	if err := s.Authorize(ctx, "fetch", "https://ok.test/"); err != nil || asked != 1 {
		t.Errorf("second Authorize: err %v, asked %d (the grant should hold)", err, asked)
	}
	if err := s.Authorize(ctx, "fetch", "https://blocked.test/"); err == nil || err.Error() != "fetch: closed host" {
		t.Errorf("Authorize of a denied URL = %v", err)
	}
	if err := s.Authorize(ctx, "nothing"); err == nil {
		t.Error("Authorize of an unknown function should fail")
	}
	if ran != 0 {
		t.Error("Authorize ran the handler")
	}
}

func TestChainCombinesVerdicts(t *testing.T) {
	always := func(d Decision) Policy { return PolicyFunc(func(context.Context, Call) Decision { return d }) }
	ctx, c := context.Background(), Call{}
	cases := []struct {
		name string
		ps   []Policy
		want Verdict
		why  string
	}{
		{"empty allows", nil, VerdictAllow, ""},
		{"all allow", []Policy{always(Allow()), nil}, VerdictAllow, ""},
		{"approve beats allow", []Policy{always(Allow()), always(Approve("ask"))}, VerdictApprove, "ask"},
		{"first approve", []Policy{always(Approve("one")), always(Approve("two"))}, VerdictApprove, "one"},
		{"deny beats approve even later", []Policy{always(Approve("ask")), always(Deny("no"))}, VerdictDeny, "no"},
	}
	for _, tc := range cases {
		d := Chain(tc.ps...).Decide(ctx, c)
		if d.Verdict != tc.want || d.Reason != tc.why {
			t.Errorf("%s: got %+v", tc.name, d)
		}
	}
}

// Untrusted is how a host that reads results back out of storage (a taint
// check) learns which functions return text a third party wrote; Specs() is
// its only door to that, so the flag must survive registration.
func TestSpecsCarryUntrusted(t *testing.T) {
	var ran int
	feed := echo("feed", Read, &ran)
	feed.Untrusted = true
	s := gateSandbox(t, nil, feed, echo("local", Read, &ran))
	got := map[string]bool{}
	for _, sp := range s.Specs() {
		got[sp.Name] = sp.Untrusted
	}
	if !got["feed"] || got["local"] {
		t.Fatalf("Untrusted by name = %v, want feed true and local false", got)
	}
}

// fetch and the http module are how foreign pages enter a script; the model
// must not be able to read one without the host being able to tell.
func TestFetchPackFunctionsAreUntrusted(t *testing.T) {
	for _, sp := range New(FetchPack(context.Background()), HttpModulePack()).Specs() {
		if (sp.Name == "fetch" || sp.Name == "http") && !sp.Untrusted {
			t.Errorf("%s is not Untrusted", sp.Name)
		}
	}
}

// A Go map reaches goja as a wrapper that enumerates in Go's random map
// order, so the same exec() result serialised twice came out in different
// key orders. Every prompt that carries such a result then differs between
// two runs of the same work: a replay parts from its tape there, and the
// provider's prompt cache misses. The gate hands scripts plain objects with
// sorted keys instead, at every depth.
func TestHostResultsKeepAStableKeyOrder(t *testing.T) {
	const want = `{"code":0,"nested":{"a":[{"x":1,"y":2}],"b":{"k":"v","z":true}},"stderr":"","stdout":"ok","timedOut":false}` + "\n" +
		`code,nested,stderr,stdout,timedOut`
	for i := 0; i < 20; i++ {
		s := New()
		s.Func(FuncSpec{Name: "r", Class: Read, Handler: func(c Call) (any, error) {
			return map[string]any{
				"stdout": "ok", "stderr": "", "code": 0, "timedOut": false,
				"nested": map[string]any{"b": map[string]string{"z": "", "k": "v"}, "a": []any{map[string]any{"y": 2, "x": 1}}},
			}, nil
		}})
		out, _, err := exec(s, `const v = r(); v.nested.b.z = true; log(JSON.stringify(v)); log(Object.keys(v).join(","))`)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(out); got != want {
			t.Fatalf("run %d:\n%s\nwant\n%s", i, got, want)
		}
	}
}

// "No" and "no, do it this way" are both a decline: neither runs the call,
// neither is asked again. Any other error is a question that was never put.
func TestGateADeclineCanCarryAReason(t *testing.T) {
	var ran, asked int
	s := gateSandbox(t, approveAll(), echo("w", Write, &ran))
	s.SetGate(GateConfig{Approvals: approvalsFunc(func(Call, string, string) (bool, error) {
		asked++
		return false, &DeclinedError{Reason: "edit config.go instead"}
	})})
	got := run(t, s, `try { w() } catch (e) { log(e.message) } try { w() } catch (e) { log(e.message) }`)
	want := "w: the user declined this. Do not ask again; do it another way, or say plainly what you could not do: edit config.go instead\n" +
		"w: the user declined this earlier in this run; do not retry, do it another way or say what you could not do"
	if got != want {
		t.Errorf("got  %q\nwant %q", got, want)
	}
	if asked != 1 || ran != 0 {
		t.Errorf("asked %d, ran %d", asked, ran)
	}
}
