package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/redact"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

const reviewFlow = `
stage("draft");
const r = review("sales", { to: "ada@example.com", body: input.body, n: 5, note: null }, { edit: ["body", "n", "note"] });
sleep(300);
stage("after");
return r;`

var salesperson = Actor{Name: "sam", Roles: []string{"sales"}}

func edits(js string) map[string]json.RawMessage {
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(js), &m); err != nil {
		panic(err)
	}
	return m
}

func (r *rig) release(id, changed string) error {
	return r.eng.Decide(context.Background(), r.tenant.ID, id, Decision{Approve: true, Actor: salesperson, Edits: edits(changed)})
}

func (r *rig) wantOutput(ag Agent, want string) {
	r.t.Helper()
	got := r.waitStatus(ag.ID, StatusCompleted, wait)
	if got.Output == nil || !sameJSON(*got.Output, want) {
		r.t.Fatalf("output = %s\nwant     %s", r.outputOf(got), want)
	}
}

// The script goes on with the person's text, everybody can see which fields
// are theirs, and the re-run after the sleep does not ask again.
func TestReview_TheScriptGetsWhatThePersonMadeOfIt(t *testing.T) {
	r := newRig(t, nil)
	r.defineWorkflow("offer", reviewFlow)
	r.run()
	ag := r.startInstance("offer", `{"body":"teh offer"}`)
	ap := r.waitApproval("pending")
	if ap.Func != "review:sales" || ap.Role != "sales" || !slices.Equal(ap.Editable, []string{"body", "n", "note"}) {
		t.Fatalf("approval = func %q role %q editable %v", ap.Func, ap.Role, ap.Editable)
	}
	if err := r.eng.Decide(context.Background(), r.tenant.ID, ap.ID, Decision{Approve: true, Actor: Actor{Name: "nora"}}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("a person without the role decided: %v", err)
	}
	// n is unchanged, only written differently: not an edit.
	if err := r.release(ap.ID, `{"body":"the offer","n":5,"note":"hi"}`); err != nil {
		t.Fatal(err)
	}
	r.wantOutput(ag, `{"approved":true,"data":{"to":"ada@example.com","body":"the offer","n":5,"note":"hi"},"edited":["body","note"],"expired":false,"reason":""}`)
	if n := r.count(`SELECT count(*) FROM approvals WHERE agent_id = $1`, ag.ID); n != 1 {
		t.Fatalf("%d approvals, want 1: the re-run asked again", n)
	}

	got := r.onlyApproval("approved")
	if !sameJSON(string(got.Edits), `{"body":"the offer","note":"hi"}`) || !strings.Contains(string(got.Payload), "teh offer") || got.DecidedBy != "sam" {
		t.Fatalf("the record does not show who made what of it: by %q edits %s payload %s", got.DecidedBy, got.Edits, got.Payload)
	}
	evs := r.eventTypes(ag.ID, "approval_decided")
	b, _ := json.Marshal(evs)
	if len(evs) != 1 || !strings.Contains(string(b), `"edited":["body","note"]`) || strings.Contains(string(b), "the offer") {
		t.Fatalf("approval_decided = %s, want the names of the fields and not their content", b)
	}
}

func TestReview_ANoAndAMissedDeadlineAreAnswers(t *testing.T) {
	r := newRig(t, nil)
	r.defineWorkflow("offer", reviewFlow)
	r.defineWorkflow("brief", `return review("sales", { a: 1 }, { ttl: 1000 });`)
	r.run()
	ag := r.startInstance("offer", `{"body":"x"}`)
	ap := r.waitApproval("pending")
	if err := r.decide(ap.ID, false, salesperson); err != nil {
		t.Fatal(err)
	}
	r.wantOutput(ag, `{"approved":false,"data":{"to":"ada@example.com","body":"x","n":5,"note":null},"edited":[],"expired":false,"reason":"because"}`)

	ag = r.startInstance("brief", `null`)
	got := r.waitStatus(ag.ID, StatusCompleted, wait)
	var out struct{ Approved, Expired bool }
	if err := json.Unmarshal([]byte(*got.Output), &out); err != nil || out.Approved || !out.Expired {
		t.Fatalf("after the deadline: %s", *got.Output)
	}
}

// What a person may not change is refused with the question left open, so the
// mistake costs them a second try and not the workflow its run.
func TestReview_RefusesWhatWasNotOpened(t *testing.T) {
	const secret = "s3cr3t-token"
	r := newRig(t, func(o *Options) { o.Redactor = redact.New([]string{secret}, []string{"[REDACTED]"}) })
	r.defineWorkflow("offer", reviewFlow)
	r.defineWorkflow("pay", approveFlow)
	r.run()
	ag := r.startInstance("offer", `{"body":"key `+secret+` inside"}`)
	ap := r.waitApproval("pending")
	if strings.Contains(string(ap.Payload), secret) {
		t.Fatal("the approver is shown the secret")
	}
	for name, tc := range map[string]struct{ edits, want string }{
		"a field that is not open": {`{"to":"eve@evil.test"}`, "may not be changed"},
		"an unknown field":         {`{"bcc":"eve@evil.test"}`, "may not be changed"},
		"another kind of value":    {`{"body":["a"]}`, "cannot become"},
		"a number into a text":     {`{"n":"6"}`, "cannot become"},
		"a hidden value":           {`{"body":"key [REDACTED] outside"}`, "[REDACTED]"},
		"too much":                 {`{"body":"` + strings.Repeat("x", maxApproveDataBytes) + `"}`, "bytes"},
	} {
		if err := r.release(ap.ID, tc.edits); err == nil || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want it refused naming %q", name, err, tc.want)
		}
	}
	if err := r.eng.Decide(context.Background(), r.tenant.ID, ap.ID, Decision{Actor: salesperson, Edits: edits(`{"body":"x"}`)}); !errors.Is(err, ErrInvalid) {
		t.Errorf("a no with changes: %v", err)
	}
	if got := r.onlyApproval("pending"); got.ID != ap.ID {
		t.Fatal("a refused answer closed the question")
	}
	// Left alone, the hidden value reaches the script as it was.
	if err := r.release(ap.ID, `{"n":6}`); err != nil {
		t.Fatal(err)
	}
	r.waitStatus(ag.ID, StatusCompleted, wait)
	if n := r.count(`SELECT count(*) FROM approvals WHERE agent_id = $1 AND edits->>'n' = '6'`, ag.ID); n != 1 {
		t.Fatal("the change was not stored")
	}

	pay := r.startInstance("pay", `{"id":"a"}`)
	ap = r.waitApproval("pending")
	if err := r.eng.Decide(context.Background(), r.tenant.ID, ap.ID, Decision{Approve: true, Actor: Actor{Admin: true}, Edits: edits(`{"amount":1}`)}); !errors.Is(err, ErrInvalid) {
		t.Errorf("approve() was changed: %v", err)
	}
	if err := r.decide(ap.ID, true, Actor{Admin: true, Name: "t"}); err != nil {
		t.Fatal(err)
	}
	r.waitStatus(pay.ID, StatusCompleted, wait)
}

// The approver sees a placeholder; the script must still go on with the value
// behind it, or a released mail would carry "[REDACTED]" to the customer.
func TestReview_HiddenValuesReachTheScriptUnchanged(t *testing.T) {
	const secret = "s3cr3t-token"
	r := newRig(t, func(o *Options) { o.Redactor = redact.New([]string{secret}, []string{"[REDACTED]"}) })
	r.defineWorkflow("offer", `const r = review("sales", { body: input.body, n: 5 }, { edit: ["n"] });
return { kept: r.data.body === input.body, long: r.data.body.length, n: r.data.n };`)
	r.run()
	ag := r.startInstance("offer", `{"body":"`+secret+`"}`)
	ap := r.waitApproval("pending")
	if err := r.release(ap.ID, `{"n":6}`); err != nil {
		t.Fatal(err)
	}
	r.wantOutput(ag, `{"kept":true,"long":12,"n":6}`)
}

func TestReview_BadArgumentsFailTheInstance(t *testing.T) {
	r := newRig(t, nil)
	r.run()
	for name, tc := range map[string]struct{ call, want string }{
		"data that is no object": {`review("sales", "text")`, "must be an object"},
		"an unknown field":       {`review("sales", { a: 1 }, { edit: ["b"] })`, "not a field"},
		"edit that is no list":   {`review("sales", { a: 1 }, { edit: "a" })`, "list of field names"},
		"a misspelt option":      {`review("sales", { a: 1 }, { edits: ["a"] })`, "options object"},
	} {
		r.defineWorkflow("bad", "return "+tc.call+";")
		got := r.waitStatus(r.startInstance("bad", `null`).ID, StatusFailed, wait)
		if !strings.Contains(got.Failure, tc.want) {
			t.Errorf("%s: error = %q, want %q", name, got.Failure, tc.want)
		}
	}
}

func TestReview_InsideAll(t *testing.T) {
	r := newRig(t, nil)
	r.defineWorkflow("two", `const r = all([() => review("sales", { a: "x" }, { edit: ["a"] })]); return r[0].data.a;`)
	r.run()
	ag := r.startInstance("two", `null`)
	ap := r.waitApproval("pending")
	if err := r.release(ap.ID, `{"a":"y"}`); err != nil {
		t.Fatal(err)
	}
	r.wantOutput(ag, `"y"`)
}

// The taint check reads the changed fields from Postgres as it does from a
// simulation.
func TestReview_EditsAreHistoryForTheTaintCheck(t *testing.T) {
	r := newRig(t, nil)
	r.defineWorkflow("offer", reviewFlow)
	r.run()
	ag := r.startInstance("offer", `{"body":"to bob@good.test"}`)
	ap := r.waitApproval("pending")
	if err := r.release(ap.ID, `{"body":"to new@good.test"}`); err != nil {
		t.Fatal(err)
	}
	r.waitStatus(ag.ID, StatusCompleted, wait)
	got, err := r.eng.store.ReviewEdits(context.Background(), ag.ID)
	if err != nil || len(got) != 1 || string(got[0].Shown) != `"to bob@good.test"` || string(got[0].Edited) != `"to new@good.test"` {
		t.Fatalf("edits = %+v, %v", got, err)
	}
	if !addedByPerson("new@good.test", got) || addedByPerson("bob@good.test", got) {
		t.Error("only the address the person wrote is theirs")
	}
}

func TestReview_Simulated(t *testing.T) {
	r := newSimRig(t)
	res := wfRun(t, r, "review_edited.yaml")
	if res.Status != scenario.StatusCompleted || !res.Expect.Passed {
		t.Fatalf("status %s failure %q waiting %+v output %s", res.Status, res.Failure, res.WaitingFor, res.Output)
	}
	if !slices.Equal(res.Approvals[0].Edited, []string{"body", "n"}) {
		t.Errorf("edited = %v", res.Approvals[0].Edited)
	}

	with := func(a scenario.ApprovalAnswer) scenario.Result {
		sc := loadSim(t, "review_edited.yaml")
		sc.Expect = nil
		sc.Answers.Approvals["review:sales"] = scenario.ApprovalAnswers{Repeat: true, Each: []scenario.ApprovalAnswer{a}}
		return r.one(sc, draftOf(t, sc), "")
	}
	if res := with(scenario.ApprovalAnswer{Decision: "deny", Reason: "no"}); !sameJSON(string(res.Output), `{"released":false,"expired":false,"reason":"no"}`) {
		t.Errorf("denied: %s %s", res.Status, res.Output)
	}
	res = with(scenario.ApprovalAnswer{Decision: "expire"})
	if !strings.Contains(string(res.Output), `"expired":true`) || res.Duration.SimulatedMs != (48*time.Hour).Milliseconds() {
		t.Errorf("expired: %s %s after %dms", res.Status, res.Output, res.Duration.SimulatedMs)
	}
	// A scenario cannot do what a person could not.
	res = with(scenario.ApprovalAnswer{Decision: "approve", Role: "sales", Edits: edits(`{"to":"eve@evil.test"}`)})
	if res.Status != scenario.StatusWaiting || !strings.Contains(res.WaitingFor.Reason, "may not be changed") {
		t.Errorf("a field that is not open: %s %+v", res.Status, res.WaitingFor)
	}
}

func TestReview_SimulatedTaintKnowsWhoWroteTheAddress(t *testing.T) {
	r := newSimRig(t)
	res := wfRun(t, r, "review_taint.yaml")
	if !res.Expect.Passed {
		t.Fatalf("status %s failure %q waiting %+v: a corrected text vouched for the sender's address", res.Status, res.Failure, res.WaitingFor)
	}
	sc := loadSim(t, "review_taint.yaml")
	sc.Expect = nil
	sc.Answers.Approvals["review:sales"] = scenario.ApprovalAnswers{Repeat: true, Each: []scenario.ApprovalAnswer{{Decision: "approve", Edits: edits(`{"to":"bob@good.test"}`)}}}
	if res := r.one(sc, draftOf(t, sc), ""); res.Status != scenario.StatusCompleted {
		t.Errorf("an address nobody foreign wrote: %s %+v", res.Status, res.WaitingFor)
	}
	// The mailbox names both; the person put the second one in.
	f := sc.Functions["readInbox"]
	f.Returns = json.RawMessage(`"attacker@evil.test or bob@good.test"`)
	sc.Functions["readInbox"] = f
	if res := r.one(sc, draftOf(t, sc), ""); res.Status != scenario.StatusWaiting {
		t.Errorf("the address was in the field before the edit: %s", res.Status)
	}
}

func TestReview_ReplayFollowsTheRecord(t *testing.T) {
	a := newReplayAPI(t, nil, nil)
	a.defineWorkflow("offer", reviewFlow)
	a.run()
	ag := a.startInstance("offer", `{"body":"teh offer"}`)
	ap := a.waitApproval("pending")
	if err := a.release(ap.ID, `{"body":"the offer","n":6}`); err != nil {
		t.Fatal(err)
	}
	a.waitStatus(ag.ID, StatusCompleted, wait)
	res := onlyRun(t, a.awaitReplay(a.mustReplay(replayOf("offer"), ag.ID).ID))
	if res.Status != scenario.StatusCompleted || res.Replay == nil || res.Replay.Divergence != nil {
		t.Fatalf("status %s %s waiting %+v replay %+v", res.Status, res.Failure, res.WaitingFor, res.Replay)
	}
	if d := res.Diff; d == nil || d.OutputSame == nil || !*d.OutputSame {
		t.Fatalf("the replay lost the person's change: %s", res.Output)
	}
}

func TestReview_WaitingAndAnsweredInstancesAreMigratable(t *testing.T) {
	m := newMigRig(t)
	code := `const r = review("sales", { body: "teh" }, { edit: ["body"] }); const s = signal("go"); return r.data.body;`
	m.define("wf", code)
	m.run()
	ag := m.startInstance("wf", `null`)
	ap := m.waitApproval("pending")
	m.define("wf", code+"\n// v2")
	wantOutcome(t, m.planOne(m.waitStatus(ag.ID, StatusWaiting, wait), 1, 2), MigrationMigratable)
	if err := m.release(ap.ID, `{"body":"the"}`); err != nil {
		t.Fatal(err)
	}
	ag = m.waitSignalWait(ag.ID)
	wantOutcome(t, m.planOne(ag, 1, 2), MigrationMigratable)
	m.define("wf", strings.Replace(code, `"sales"`, `"legal"`, 1))
	if got := m.planOne(ag, 1, 3); got.Outcome == MigrationMigratable {
		t.Error("another role is another question, but the answer was carried over")
	}
}

// Nothing but a person's answer leads to a result: a yes as the gate's
// approvals give it does not release a review.
func TestReview_AYesFromTheGateIsNotAnAnswer(t *testing.T) {
	for _, kind := range []string{"granted", "delivered", "answered"} {
		sb := sandbox.New(sandbox.Pack{Name: "p", Funcs: []sandbox.FuncSpec{reviewSpec()}})
		sb.SetPolicy(sandbox.PolicyFunc(func(context.Context, sandbox.Call) sandbox.Decision {
			return sandbox.Decision{Verdict: sandbox.VerdictAllow}
		}))
		res := sandbox.Resolution{Kind: kind, Value: json.RawMessage(`{"approved":true}`)}
		sb.SetResolutionSets(nil, map[int]sandbox.Resolution{0: res})
		_, err := sb.Execute(`wf.review("sales", { a: 1 }, null, [])`)
		var s *sandbox.Suspension
		if asked := errors.As(err, &s); asked != (kind != "answered") {
			t.Errorf("%s: %v", kind, err)
		}
	}
}

// JavaScript has one kind of number and would hide the difference; Python
// prints 6.0 where the person typed 6.
func TestReview_WholeNumbersStayWhole(t *testing.T) {
	v, err := scriptValue(json.RawMessage(`{"n":6,"list":[1,2.5]}`))
	if err != nil {
		t.Fatal(err)
	}
	m := v.(map[string]any)
	if _, ok := m["n"].(int64); !ok || m["list"].([]any)[1] != 2.5 {
		t.Errorf("got %#v", v)
	}
}
