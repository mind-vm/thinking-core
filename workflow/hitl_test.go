package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/redact"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
)

// effects are the two counting packs of the end-to-end scenarios: a Write the
// policy lets through and an Irreversible one it holds for a person.
type effects struct {
	caps        map[string]agentloop.Capability
	wrote, sent *atomic.Int64
}

func newEffects() effects {
	w, wrote := fakellm.CountingPack("countWrite", sandbox.Write)
	s, sent := fakellm.CountingPack("countSend", sandbox.Irreversible)
	return effects{caps: map[string]agentloop.Capability{"countWrite": w, "countSend": s}, wrote: wrote, sent: sent}
}

func (f effects) with(o *Options) { o.Capabilities = f.caps }

var effectPacks = []string{"countWrite", "countSend"}

// hitlRig is a rig whose agent sends after writing, held at the send.
func hitlRig(t *testing.T, mod func(*Options), replies ...string) (*rig, effects) {
	t.Helper()
	f := newEffects()
	r := newRig(t, func(o *Options) {
		f.with(o)
		if mod != nil {
			mod(o)
		}
	}, replies...)
	r.define("a", effectPacks, Limits{})
	return r, f
}

const writeThenSend = `countWrite("a");
countSend("x");
answer("sent")`

// waitingAtApproval drives an engine without workers through think and act,
// which leaves the agent waiting for one approval.
func (r *rig) waitingAtApproval() (Agent, Approval) {
	r.t.Helper()
	ag := r.start("a", "go")
	ctx := context.Background()
	if out, err := r.eng.runPhase(ctx, nil, ag.ID, true); err != nil || out != outContinue {
		r.t.Fatalf("think = %v, %v", out, err)
	}
	if out, err := r.eng.runPhase(ctx, nil, ag.ID, false); err != nil || out != outFinished {
		r.t.Fatalf("act = %v, %v", out, err)
	}
	ag = r.agent(ag.ID)
	if ag.Status != StatusWaiting || ag.WaitingReason != ReasonApproval {
		r.t.Fatalf("agent is %s/%s, want waiting for approval", ag.Status, ag.WaitingReason)
	}
	return ag, r.onlyApproval("pending")
}

func (r *rig) onlyApproval(status string) Approval {
	r.t.Helper()
	as, err := r.eng.Approvals(context.Background(), r.tenant.ID, status)
	if err != nil || len(as) != 1 {
		r.t.Fatalf("approvals(%q) = %d, %v; want exactly one", status, len(as), err)
	}
	return as[0]
}

func (r *rig) waitApproval(status string) Approval {
	r.t.Helper()
	var a Approval
	eventually(r.t, "an approval to be "+status, wait, func() bool {
		as, err := r.eng.Approvals(context.Background(), r.tenant.ID, status)
		if err != nil {
			r.t.Fatal(err)
		}
		if len(as) == 1 {
			a = as[0]
		}
		return len(as) == 1
	})
	return a
}

func joined(r *rig, id string) string { return strings.Join(r.stepTypes(id), ",") }

// The scenario this engine exists for: an agent asks for something it may not
// do alone, every process goes away, and a new one finishes the job after a
// person agrees, with each side effect having happened exactly once.
func TestE2E_ApprovalSurvivesARestart(t *testing.T) {
	r, f := hitlRig(t, nil, fakellm.Script(writeThenSend))
	ctx := context.Background()
	ag := r.start("a", "write, then send")
	if err := r.eng.StartWorker(ctx); err != nil {
		t.Fatal(err)
	}
	r.waitStatus(ag.ID, StatusWaiting, wait)
	ap := r.waitApproval("pending")
	if ap.Func != "countSend" || ap.Class != "irreversible" || ap.AgentID != ag.ID || ap.ExpiresAt.Before(time.Now()) {
		t.Fatalf("approval = %+v", ap)
	}
	if !strings.Contains(ap.Script, "countSend") || !strings.Contains(string(ap.Payload), `"x"`) {
		t.Fatalf("an approver must see the script and the arguments: script %q payload %s", ap.Script, ap.Payload)
	}
	eventually(t, "the job to complete", wait, func() bool { return equal(r.jobStates(ag.ID), []string{"completed"}) })
	stopCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := r.eng.Stop(stopCtx); err != nil {
		t.Fatal(err)
	}
	if f.wrote.Load() != 1 || f.sent.Load() != 0 {
		t.Fatalf("before the decision: wrote %d, sent %d; want 1, 0", f.wrote.Load(), f.sent.Load())
	}

	// A new process: its own pool, its own River client, nothing in memory.
	pool2, err := pgxpool.NewWithConfig(ctx, r.pool.Config())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool2.Close)
	e2 := newEngine(t, pool2, r.llm, func(o *Options) { f.with(o) })
	runWorker(t, e2)

	if err := e2.Decide(ctx, r.tenant.ID, ap.ID, Decision{Approve: true, Actor: Actor{Name: "alice", Admin: true}}); err != nil {
		t.Fatal(err)
	}
	r.waitStatus(ag.ID, StatusCompleted, wait)

	if f.wrote.Load() != 1 || f.sent.Load() != 1 {
		t.Fatalf("after the decision: wrote %d, sent %d; want each exactly once (the write replays from the cache)", f.wrote.Load(), f.sent.Load())
	}
	if n := len(r.llm.Requests()); n != 1 {
		t.Fatalf("model requests = %d, want 1: resuming must not think again", n)
	}
	if got, want := joined(r, ag.ID), "user,execute_js,suspend,resume,execute_js_result,response"; got != want {
		t.Fatalf("steps = %s, want %s", got, want)
	}
	if n := r.count(`SELECT count(*) FROM grants WHERE session_id = $1`, ag.ID); n != 0 {
		t.Fatalf("grants = %d, want 0: an approval covers its one call and leaves no grant", n)
	}
	done := r.onlyApproval("approved")
	if done.DecidedBy != "alice" || done.DecidedAt == nil {
		t.Fatalf("decided approval = %+v", done)
	}
}

// A refusal is something the script can catch; the model then thinks again
// with what happened.
func TestE2E_DeniedApprovalReachesTheScript(t *testing.T) {
	r, f := hitlRig(t, nil,
		fakellm.Script(`countWrite("a");
try { countSend("x") } catch (e) { state.why = String(e.message) }`),
		fakellm.Script(`answer("not sent: " + state.why)`))
	ag := r.start("a", "go")
	r.run()
	ap := r.waitApproval("pending")
	r.waitStatus(ag.ID, StatusWaiting, wait)

	if err := r.eng.Decide(context.Background(), r.tenant.ID, ap.ID, Decision{Reason: "not today", Actor: Actor{Name: "bob", Admin: true}}); err != nil {
		t.Fatal(err)
	}
	r.waitStatus(ag.ID, StatusCompleted, wait)
	if f.sent.Load() != 0 || f.wrote.Load() != 1 {
		t.Fatalf("wrote %d, sent %d; want 1, 0", f.wrote.Load(), f.sent.Load())
	}
	if n := len(r.llm.Requests()); n != 2 {
		t.Fatalf("model requests = %d, want 2: the denied script ends without an answer, so the model thinks again", n)
	}
	steps := r.steps(ag.ID)
	last := steps[len(steps)-1]
	if last.StepType != "response" || !strings.Contains(last.Content, "not today") {
		t.Fatalf("last step = %s %q, want a response that carries the reason", last.StepType, last.Content)
	}
	if got := r.onlyApproval("denied"); got.DecisionReason != "not today" {
		t.Fatalf("denied approval = %+v", got)
	}
}

// Nobody answers: the timer ends the wait the way a denial would, and says so.
func TestE2E_UnansweredApprovalExpires(t *testing.T) {
	r, f := hitlRig(t, func(o *Options) { o.ApprovalTTL = time.Second },
		fakellm.Script(`try { countSend("x") } catch (e) { state.why = String(e.message) }`),
		fakellm.Script(`answer("gave up: " + state.why)`))
	ag := r.start("a", "go")
	r.run()

	got := r.waitApproval("expired")
	if got.DecidedBy != "system" || got.DecisionReason != expiredReason {
		t.Fatalf("expired approval = %+v", got)
	}
	r.waitStatus(ag.ID, StatusCompleted, wait)
	if f.sent.Load() != 0 {
		t.Fatalf("sent %d, want 0", f.sent.Load())
	}
	steps := r.steps(ag.ID)
	if c := steps[len(steps)-1].Content; !strings.Contains(c, expiredReason) {
		t.Fatalf("response %q must carry the reason the script caught", c)
	}
}

func TestE2E_AskIsAnsweredByAPerson(t *testing.T) {
	r := newRig(t, nil, fakellm.Script(`const ok = ask({type: "confirm", message: "Shall I go on?"}); answer(ok ? "going on" : "stopping")`))
	r.define("a", nil, Limits{})
	ag := r.start("a", "go")
	r.run()

	w := r.waitStatus(ag.ID, StatusWaiting, wait)
	if w.WaitingReason != ReasonInput {
		t.Fatalf("waiting for %q, want input", w.WaitingReason)
	}
	ctx := context.Background()
	ins, err := r.eng.Inputs(ctx, r.tenant.ID, "pending")
	if err != nil || len(ins) != 1 || !strings.Contains(string(ins[0].Request), "Shall I go on?") {
		t.Fatalf("inputs = %+v, %v", ins, err)
	}
	if err := r.eng.Answer(ctx, r.tenant.ID, ins[0].ID, json.RawMessage(`true`), Actor{Name: "carol"}); err != nil {
		t.Fatal(err)
	}
	r.waitStatus(ag.ID, StatusCompleted, wait)
	steps := r.steps(ag.ID)
	if c := steps[len(steps)-1].Content; !strings.Contains(c, "going on") {
		t.Fatalf("response %q, want the answer to have reached the script", c)
	}
	if got := joined(r, ag.ID); got != "user,execute_js,suspend,resume,execute_js_result,response" {
		t.Fatalf("steps = %s", got)
	}
	if n := len(r.llm.Requests()); n != 1 {
		t.Fatalf("model requests = %d, want 1", n)
	}
}

// Deciding is one transaction: the approval, the agent's wake-up, the answer
// the next phase will read, the feed and the job.
func TestDecide_OneTransaction(t *testing.T) {
	r, _ := hitlRig(t, func(o *Options) { o.Workers = 0 }, fakellm.Script(writeThenSend))
	ag, ap := r.waitingAtApproval()
	ctx := context.Background()
	if _, err := r.pool.Exec(ctx, `DELETE FROM river_job`); err != nil {
		t.Fatal(err)
	}

	if err := r.eng.Decide(ctx, r.tenant.ID, ap.ID, Decision{Approve: true, Actor: Actor{Name: "alice", Admin: true}}); err != nil {
		t.Fatal(err)
	}
	got := r.agent(ag.ID)
	if got.Status != StatusRunning || got.Version != ag.Version+1 || got.Epoch != ag.Epoch {
		t.Fatalf("agent = %s v%d e%d, want running v%d e%d (a status change moves the version, not the epoch)", got.Status, got.Version, got.Epoch, ag.Version+1, ag.Epoch)
	}
	var p pendingResume
	if err := json.Unmarshal(got.PendingResume, &p); err != nil || p.Kind != agentloop.ResumeGranted || p.Call.Index != ap.CallIndex || p.Call.Seq != ap.ScriptSeq {
		t.Fatalf("pending_resume = %s (%v)", got.PendingResume, err)
	}
	if st := r.onlyApproval("approved").Status; st != "approved" {
		t.Fatal(st)
	}
	if !equal(r.jobStates(ag.ID), []string{"available"}) {
		t.Fatalf("jobs = %v, want one queued", r.jobStates(ag.ID))
	}
	if n := r.count(`SELECT count(*) FROM events WHERE agent_id = $1 AND type IN ('approval_decided', 'status')`, ag.ID); n < 3 {
		t.Fatalf("feed lacks the decision (%d events)", n)
	}

	// Decided once: the second answer finds nothing to decide.
	if err := r.eng.Decide(ctx, r.tenant.ID, ap.ID, Decision{Approve: false, Actor: Actor{Admin: true}}); !errors.Is(err, ErrState) {
		t.Fatalf("second Decide = %v, want ErrState", err)
	}
	if out, err := r.eng.runPhase(ctx, nil, ag.ID, false); err != nil || out != outFinished {
		t.Fatalf("resumed phase = %v, %v", out, err)
	}
	if st := r.agent(ag.ID).Status; st != StatusCompleted {
		t.Fatalf("status = %s, want completed", st)
	}
}

// A pause keeps the wait and the approval; deciding is refused until the
// agent is resumed, and nothing of the refused decision is left behind.
func TestPauseKeepsTheWaitAndRefusesDecide(t *testing.T) {
	r, _ := hitlRig(t, func(o *Options) { o.Workers = 0 }, fakellm.Script(writeThenSend))
	ag, ap := r.waitingAtApproval()
	ctx := context.Background()

	if err := r.eng.Pause(ctx, r.tenant.ID, ag.ID); err != nil {
		t.Fatal(err)
	}
	p := r.agent(ag.ID)
	if p.Status != StatusPaused || p.WaitingReason != ReasonManual || p.Epoch != ag.Epoch+1 || p.Version != ag.Version+1 || p.Suspension == nil {
		t.Fatalf("paused agent = %+v", p)
	}
	if err := r.eng.Decide(ctx, r.tenant.ID, ap.ID, Decision{Approve: true, Actor: Actor{Admin: true}}); !errors.Is(err, ErrState) {
		t.Fatalf("Decide while paused = %v, want ErrState", err)
	}
	if got := r.onlyApproval("pending"); got.ID != ap.ID {
		t.Fatal("the refused decision changed the approval")
	}
	if err := r.eng.Pause(ctx, r.tenant.ID, ag.ID); !errors.Is(err, ErrState) {
		t.Fatalf("Pause of a paused agent = %v, want ErrState", err)
	}

	if err := r.eng.Resume(ctx, r.tenant.ID, ag.ID, ""); err != nil {
		t.Fatal(err)
	}
	// The wait is restored by Resume itself, not by a later phase: there is
	// no moment at which the agent is running with nothing to run.
	if got := r.agent(ag.ID); got.Status != StatusWaiting || got.WaitingReason != ReasonApproval || got.Epoch != ag.Epoch+2 {
		t.Fatalf("resumed agent = %s/%s e%d, want waiting for approval", got.Status, got.WaitingReason, got.Epoch)
	}
	if err := r.eng.Decide(ctx, r.tenant.ID, ap.ID, Decision{Approve: true, Actor: Actor{Admin: true}}); err != nil {
		t.Fatalf("Decide after resume: %v", err)
	}
}

// Pause drops a phase that is on its way to commit: the epoch moved.
func TestPauseFencesTheRunningPhase(t *testing.T) {
	r := newRig(t, func(o *Options) { o.Workers = 0 }, answerNow)
	r.define("a", nil, Limits{})
	ag := r.start("a", "hello")
	ctx := context.Background()
	r.eng.hooks.beforeCommit = func(ctx context.Context, id string) {
		r.eng.hooks.beforeCommit = nil
		if err := r.eng.Pause(ctx, r.tenant.ID, id); err != nil {
			t.Error(err)
		}
	}
	out, err := r.eng.runPhase(ctx, nil, ag.ID, false)
	if err != nil || out != outFenced {
		t.Fatalf("phase = %v, %v; want fenced", out, err)
	}
	if got := r.stepTypes(ag.ID); len(got) != 0 {
		t.Fatalf("a paused agent's phase left steps: %v", got)
	}
}

func TestMaxIterationsResumeContinuesWithoutAMessage(t *testing.T) {
	r := newRig(t, nil, fakellm.Script(`log("tick")`), fakellm.Script(`log("tock")`), answerNow)
	r.define("a", nil, Limits{MaxIterations: 2})
	ag := r.start("a", "loop")
	r.run()
	r.waitStatus(ag.ID, StatusPaused, wait)

	if err := r.eng.Resume(context.Background(), r.tenant.ID, ag.ID, ""); err != nil {
		t.Fatal(err)
	}
	r.waitStatus(ag.ID, StatusCompleted, wait)
	var users []string
	for _, s := range r.steps(ag.ID) {
		if s.StepType == "user" {
			users = append(users, s.Content)
		}
	}
	if len(users) != 2 || users[1] != continueMessage {
		t.Fatalf("user steps = %q, want the original and %q", users, continueMessage)
	}
}

func TestMessageRestartsACompletedAgent(t *testing.T) {
	r := newRig(t, nil, answerNow, answerNow)
	r.define("a", nil, Limits{})
	ag := r.start("a", "one")
	r.run()
	r.waitStatus(ag.ID, StatusCompleted, wait)
	ctx := context.Background()

	if err := r.eng.Message(ctx, r.tenant.ID, ag.ID, "two"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the second run to finish", wait, func() bool { return len(r.llm.Requests()) == 2 && r.agent(ag.ID).Status == StatusCompleted })
	if n := r.count(`SELECT count(*) FROM steps WHERE session_id = $1 AND step_type = 'user'`, ag.ID); n != 2 {
		t.Fatalf("user steps = %d, want 2", n)
	}
	if err := r.eng.Message(ctx, r.tenant.ID, ag.ID, ""); err == nil {
		t.Fatal("an empty message was accepted")
	}
	if err := r.eng.Kill(ctx, r.tenant.ID, ag.ID, false); !errors.Is(err, ErrState) {
		t.Fatalf("Kill of a completed agent = %v, want ErrState", err)
	}
}

func TestKillAbandonsWhatWasWaiting(t *testing.T) {
	r, _ := hitlRig(t, func(o *Options) { o.Workers = 0 }, fakellm.Script(writeThenSend))
	ag, ap := r.waitingAtApproval()
	ctx := context.Background()

	if err := r.eng.Kill(ctx, r.tenant.ID, ag.ID, false); err != nil {
		t.Fatal(err)
	}
	k := r.agent(ag.ID)
	if k.Status != StatusKilled || k.Epoch != ag.Epoch+1 || k.Version != ag.Version+1 {
		t.Fatalf("killed agent = %s e%d v%d", k.Status, k.Epoch, k.Version)
	}
	if got := r.onlyApproval("abandoned"); got.ID != ap.ID {
		t.Fatal("the approval was not abandoned")
	}
	if err := r.eng.Decide(ctx, r.tenant.ID, ap.ID, Decision{Approve: true, Actor: Actor{Admin: true}}); !errors.Is(err, ErrState) {
		t.Fatalf("Decide on an abandoned approval = %v, want ErrState", err)
	}
	if err := r.eng.Kill(ctx, r.tenant.ID, ag.ID, true); err != nil {
		t.Fatalf("killing twice must be harmless: %v", err)
	}
	if err := r.eng.Message(ctx, r.tenant.ID, ag.ID, "hello?"); !errors.Is(err, ErrState) {
		t.Fatalf("Message to a killed agent = %v, want ErrState", err)
	}
}

func TestKillTenantStopsEveryUnfinishedAgentOfThatTenantOnly(t *testing.T) {
	r := newRig(t, func(o *Options) { o.Workers = 0 })
	r.define("a", nil, Limits{})
	ctx := context.Background()
	a1, a2 := r.start("a", "1"), r.start("a", "2")
	other, _, err := r.eng.CreateTenant(ctx, "other")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.eng.PutDefinition(ctx, other.ID, Definition{ID: "a", Model: "m"}); err != nil {
		t.Fatal(err)
	}
	b, err := r.eng.Start(ctx, other.ID, StartSpec{Definition: "a", Message: "x"})
	if err != nil {
		t.Fatal(err)
	}

	n, err := r.eng.KillTenant(ctx, r.tenant.ID, false)
	if err != nil || n != 2 {
		t.Fatalf("KillTenant = %d, %v; want 2", n, err)
	}
	for _, id := range []string{a1.ID, a2.ID} {
		if st := r.agent(id).Status; st != StatusKilled {
			t.Fatalf("agent %s is %s", id, st)
		}
	}
	if got, _ := r.eng.Get(ctx, other.ID, b.ID); got.Status != StatusRunning {
		t.Fatalf("another tenant's agent is %s", got.Status)
	}
	if n, err := r.eng.KillTenant(ctx, r.tenant.ID, true); err != nil || n != 0 {
		t.Fatalf("second KillTenant = %d, %v; want 0", n, err)
	}
}

// Every method that takes an id takes the tenant with it. Another tenant's
// ids are not found, and nothing of theirs changes.
func TestTenantIsolation(t *testing.T) {
	r, _ := hitlRig(t, func(o *Options) { o.Workers = 0 }, fakellm.Script(writeThenSend))
	ag, ap := r.waitingAtApproval()
	ctx := context.Background()
	other, _, err := r.eng.CreateTenant(ctx, "other")
	if err != nil {
		t.Fatal(err)
	}
	o := other.ID
	notFound := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, ErrNotFound) {
			t.Errorf("%s = %v, want ErrNotFound", what, err)
		}
	}
	notFound("Message", r.eng.Message(ctx, o, ag.ID, "hi"))
	notFound("Pause", r.eng.Pause(ctx, o, ag.ID))
	notFound("Resume", r.eng.Resume(ctx, o, ag.ID, ""))
	notFound("Kill", r.eng.Kill(ctx, o, ag.ID, true))
	notFound("Decide", r.eng.Decide(ctx, o, ap.ID, Decision{Approve: true, Actor: Actor{Admin: true}}))
	notFound("Answer", r.eng.Answer(ctx, o, ap.ID, json.RawMessage(`1`), Actor{}))
	_, err = r.eng.Steps(ctx, o, ag.ID, 0, 0)
	notFound("Steps", err)
	_, err = r.eng.Events(ctx, o, ag.ID, 0, 0)
	notFound("Events", err)
	_, err = r.eng.Get(ctx, o, ag.ID)
	notFound("Get", err)
	notFound("Decide with a malformed id", r.eng.Decide(ctx, r.tenant.ID, "nope", Decision{Actor: Actor{Admin: true}}))
	notFound("Kill with a malformed id", r.eng.Kill(ctx, r.tenant.ID, "nope", false))
	if as, err := r.eng.Approvals(ctx, o, ""); err != nil || len(as) != 0 {
		t.Errorf("another tenant lists %d approvals, %v", len(as), err)
	}
	if n, err := r.eng.KillTenant(ctx, o, true); err != nil || n != 0 {
		t.Errorf("KillTenant of an empty tenant = %d, %v", n, err)
	}

	if got := r.agent(ag.ID); got.Status != StatusWaiting || got.Version != ag.Version || got.Epoch != ag.Epoch {
		t.Fatalf("the owner's agent changed: %+v", got)
	}
	if got := r.onlyApproval("pending"); got.ID != ap.ID {
		t.Fatal("the owner's approval changed")
	}
	// And the owner reads what the engine wrote.
	if steps, err := r.eng.Steps(ctx, r.tenant.ID, ag.ID, 0, 0); err != nil || len(steps) == 0 {
		t.Fatalf("Steps = %d, %v", len(steps), err)
	}
	evs, err := r.eng.Events(ctx, r.tenant.ID, ag.ID, 0, 0)
	if err != nil || len(evs) == 0 {
		t.Fatalf("Events = %d, %v", len(evs), err)
	}
	if rest, _ := r.eng.Events(ctx, r.tenant.ID, ag.ID, evs[0].ID, 0); len(rest) != len(evs)-1 {
		t.Fatalf("Events after the first = %d, want %d", len(rest), len(evs)-1)
	}
}

// The suspension payload is redacted before it is kept in a table people read.
func TestApprovalIsRedacted(t *testing.T) {
	r, _ := hitlRig(t, func(o *Options) {
		o.Workers = 0
		o.Redactor = newSecretRedactor(t, "hunter2-secret")
	}, fakellm.Script(`countSend("hunter2-secret")`))
	_, ap := r.waitingAtApproval()
	if strings.Contains(string(ap.Payload), "hunter2-secret") || strings.Contains(ap.Script, "hunter2-secret") {
		t.Fatalf("secret stored in the approval: %s / %s", ap.Payload, ap.Script)
	}
}

func TestSweepQueuesAgentsThatHaveNoJob(t *testing.T) {
	r := newRig(t, func(o *Options) { o.Workers = 0 })
	r.define("a", nil, Limits{})
	ctx := context.Background()
	running := r.start("a", "r")
	soon, long := r.start("a", "soon"), r.start("a", "long")
	if _, err := r.pool.Exec(ctx, `UPDATE agents SET status = 'sleeping', wake_at = now() + interval '30 seconds' WHERE id = $1`, soon.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.pool.Exec(ctx, `UPDATE agents SET status = 'sleeping', wake_at = now() - interval '5 minutes' WHERE id = $1`, long.ID); err != nil {
		t.Fatal(err)
	}

	// Everyone still has the job Start gave them: nothing to do.
	if n, err := r.eng.sweep(ctx); err != nil || n != 0 {
		t.Fatalf("sweep with live jobs = %d, %v; want 0", n, err)
	}
	if _, err := r.pool.Exec(ctx, `DELETE FROM river_job`); err != nil {
		t.Fatal(err)
	}
	if n, err := r.eng.sweep(ctx); err != nil || n != 2 {
		t.Fatalf("sweep = %d, %v; want the running and the overdue sleeping agent", n, err)
	}
	if !equal(r.jobStates(running.ID), []string{"available"}) || !equal(r.jobStates(long.ID), []string{"available"}) {
		t.Fatal("the running and the overdue agent each need a job")
	}
	if len(r.jobStates(soon.ID)) != 0 {
		t.Fatal("a sleeper that is not yet due is its own job's business")
	}
	if n, err := r.eng.sweep(ctx); err != nil || n != 0 {
		t.Fatalf("a second sweep queued %d, %v; want 0", n, err)
	}
}

// The sweep is a job of its own, run by a started engine.
func TestSweepRunsPeriodicallyAndOnStart(t *testing.T) {
	r := newRig(t, nil, answerNow)
	r.define("a", nil, Limits{})
	ag := r.start("a", "hello")
	if _, err := r.pool.Exec(context.Background(), `DELETE FROM river_job`); err != nil {
		t.Fatal(err)
	}
	r.run()
	r.waitStatus(ag.ID, StatusCompleted, wait)
}

func TestPolicyDecisions(t *testing.T) {
	r := newRig(t, func(o *Options) { o.Workers = 0 })
	ctx := context.Background()
	if _, err := r.pool.Exec(ctx, `UPDATE tenants SET policy = '{"allow_hosts": ["api.example.com"]}' WHERE id = $1`, r.tenant.ID); err != nil {
		t.Fatal(err)
	}
	pol := r.eng.policyFor(Agent{TenantID: r.tenant.ID}, Definition{AllowIrreversible: []string{"countSend"}}, newSpecIndex(), nil)
	for _, tc := range []struct {
		name string
		call sandbox.Call
		want sandbox.Verdict
	}{
		{"read", sandbox.Call{Name: "readFile", Class: sandbox.Read}, sandbox.VerdictAllow},
		{"compute", sandbox.Call{Name: "ai", Class: sandbox.Compute}, sandbox.VerdictAllow},
		{"write", sandbox.Call{Name: "writeFile", Class: sandbox.Write}, sandbox.VerdictAllow},
		{"allowed host", sandbox.Call{Name: "fetch", Class: sandbox.External, Targets: []string{"https://API.example.com/x"}}, sandbox.VerdictAllow},
		{"other host", sandbox.Call{Name: "fetch", Class: sandbox.External, Targets: []string{"https://evil.example.org/"}}, sandbox.VerdictApprove},
		{"one of two hosts is not allowed", sandbox.Call{Name: "fetch", Class: sandbox.External, Targets: []string{"https://api.example.com/", "https://evil.example.org/"}}, sandbox.VerdictApprove},
		{"no target", sandbox.Call{Name: "fetch", Class: sandbox.External}, sandbox.VerdictApprove},
		{"a path is not a host", sandbox.Call{Name: "fetch", Class: sandbox.External, Targets: []string{"/a/b"}}, sandbox.VerdictApprove},
		{"listed irreversible", sandbox.Call{Name: "countSend", Class: sandbox.Irreversible}, sandbox.VerdictAllow},
		{"other irreversible", sandbox.Call{Name: "exec", Class: sandbox.Irreversible}, sandbox.VerdictApprove},
		{"unknown class", sandbox.Call{Name: "x", Class: sandbox.Class(99)}, sandbox.VerdictApprove},
	} {
		if got := pol.Decide(ctx, tc.call).Verdict; got != tc.want {
			t.Errorf("%s: verdict %d, want %d", tc.name, got, tc.want)
		}
	}
}

func newSecretRedactor(t *testing.T, secret string) *redact.Redactor {
	t.Helper()
	return redact.New([]string{secret}, []string{"[REDACTED]"})
}

// The window the first review found: the expiry job meets an agent that is
// not (yet) waiting. It must not end as done while the approval is open.
func TestExpiryJobDoesNotLoseItsTimerWhileTheAgentIsBetweenStates(t *testing.T) {
	r, _ := hitlRig(t, func(o *Options) { o.Workers = 0 }, fakellm.Script(writeThenSend))
	ag, ap := r.waitingAtApproval()
	ctx := context.Background()
	w := &ApprovalExpireWorker{e: r.eng}
	job := &river.Job[ApprovalExpireArgs]{Args: ApprovalExpireArgs{ApprovalID: ap.ID}}
	snoozed := func(err error) bool {
		var se *river.JobSnoozeError
		return errors.As(err, &se)
	}

	if _, err := r.pool.Exec(ctx, `UPDATE approvals SET expires_at = now() - interval '1 second' WHERE id = $1`, ap.ID); err != nil {
		t.Fatal(err)
	}

	// Running with the suspension still on the row: what a resume that
	// waited for the next phase to repair the status used to leave.
	if _, err := r.pool.Exec(ctx, `UPDATE agents SET status = 'running' WHERE id = $1`, ag.ID); err != nil {
		t.Fatal(err)
	}
	if err := w.Work(ctx, job); !snoozed(err) {
		t.Fatalf("expiry while the agent is running = %v, want a snooze: the approval is still open", err)
	}
	if got := r.onlyApproval("pending"); got.ID != ap.ID {
		t.Fatal("the approval changed")
	}
	if _, err := r.pool.Exec(ctx, `UPDATE agents SET status = 'waiting' WHERE id = $1`, ag.ID); err != nil {
		t.Fatal(err)
	}
	if err := w.Work(ctx, job); err != nil {
		t.Fatal(err)
	}
	if got := r.onlyApproval("expired"); got.ID != ap.ID {
		t.Fatal("the approval did not expire")
	}
	// Done for good once the approval is settled.
	if err := w.Work(ctx, job); err != nil {
		t.Fatalf("expiry of a settled approval = %v, want done", err)
	}
}

func TestResumeRestoresASleep(t *testing.T) {
	r := newRig(t, func(o *Options) { o.Workers = 0 }, fakellm.Script(`sleep(3600000); answer("up")`))
	r.define("a", nil, Limits{})
	ag := r.start("a", "nap")
	ctx := context.Background()
	if _, err := r.eng.runPhase(ctx, nil, ag.ID, true); err != nil {
		t.Fatal(err)
	}
	if out, err := r.eng.runPhase(ctx, nil, ag.ID, false); err != nil || out != outFinished {
		t.Fatalf("act = %v, %v", out, err)
	}
	sl := r.agent(ag.ID)
	if sl.Status != StatusSleeping {
		t.Fatalf("status = %s, want sleeping", sl.Status)
	}
	if err := r.eng.Pause(ctx, r.tenant.ID, ag.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.pool.Exec(ctx, `DELETE FROM river_job`); err != nil {
		t.Fatal(err)
	}
	if err := r.eng.Resume(ctx, r.tenant.ID, ag.ID, ""); err != nil {
		t.Fatal(err)
	}
	got := r.agent(ag.ID)
	if got.Status != StatusSleeping || got.WakeAt == nil || got.WakeAt.Sub(*sl.WakeAt).Abs() > time.Millisecond {
		t.Fatalf("resumed agent = %s wake %v, want sleeping until %v", got.Status, got.WakeAt, sl.WakeAt)
	}
	var at time.Time
	if err := r.pool.QueryRow(ctx, `SELECT scheduled_at FROM river_job WHERE kind = 'agent_phase' AND args->>'agent_id' = $1 AND state = 'scheduled'`, ag.ID).Scan(&at); err != nil {
		t.Fatalf("the wake-up job was not scheduled: %v", err)
	}
	if at.Sub(*sl.WakeAt).Abs() > time.Millisecond {
		t.Fatalf("job at %s, wake-up at %s", at, sl.WakeAt)
	}
}

// A secret in a call's arguments must reach no column or feed a person or a
// client reads, not only the approval's own payload.
func TestSecretsReachNoStoredCopy(t *testing.T) {
	const secret = "hunter2-secret"
	r, _ := hitlRig(t, func(o *Options) {
		o.Workers = 0
		o.Redactor = newSecretRedactor(t, secret)
	}, fakellm.Script(`countSend("`+secret+`")`))
	ctx := context.Background()
	ag, ap := r.waitingAtApproval()
	r.assertNoSecret(secret)
	got, err := r.eng.Get(ctx, r.tenant.ID, ag.ID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(fmt.Sprintf("%+v %s", got, got.Suspension.Payload), secret) {
		t.Fatalf("Engine.Get exposes the secret: %+v", got)
	}
	if err := r.eng.Decide(ctx, r.tenant.ID, ap.ID, Decision{Reason: "no, " + secret, Actor: Actor{Name: "x", Admin: true}}); err != nil {
		t.Fatal(err)
	}
	if n := r.count(`SELECT count(*) FROM agents WHERE pending_resume::text LIKE '%' || $1 || '%'`, secret); n != 0 {
		t.Fatal("the secret is in agents.pending_resume")
	}
	r.assertNoSecret(secret)
}

func (r *rig) assertNoSecret(secret string) {
	r.t.Helper()
	for _, q := range []string{
		`SELECT count(*) FROM agents WHERE suspension::text LIKE '%' || $1 || '%' OR pending_resume::text LIKE '%' || $1 || '%'`,
		`SELECT count(*) FROM approvals WHERE payload::text LIKE '%' || $1 || '%' OR script LIKE '%' || $1 || '%' OR decision_reason LIKE '%' || $1 || '%'`,
		`SELECT count(*) FROM inputs WHERE request::text LIKE '%' || $1 || '%' OR answer::text LIKE '%' || $1 || '%'`,
		`SELECT count(*) FROM events WHERE payload::text LIKE '%' || $1 || '%'`,
	} {
		if n := r.count(q, secret); n != 0 {
			var types string
			_ = r.pool.QueryRow(context.Background(), `SELECT coalesce(string_agg(type || ': ' || payload::text, E'\n'), '') FROM events WHERE payload::text LIKE '%' || $1 || '%'`, secret).Scan(&types)
			r.t.Fatalf("the secret is stored by %s\n%s", q, types)
		}
	}
}

func TestAnswerIsStoredRedacted(t *testing.T) {
	const secret = "hunter2-secret"
	r := newRig(t, func(o *Options) {
		o.Workers = 0
		o.Redactor = newSecretRedactor(t, secret)
	}, fakellm.Script(`const v = ask({type: "text", message: "token?"}); answer("ok")`))
	r.define("a", nil, Limits{})
	ag := r.start("a", "ask")
	ctx := context.Background()
	for _, more := range []bool{true, false} {
		if _, err := r.eng.runPhase(ctx, nil, ag.ID, more); err != nil {
			t.Fatal(err)
		}
	}
	ins, err := r.eng.Inputs(ctx, r.tenant.ID, "pending")
	if err != nil || len(ins) != 1 {
		t.Fatalf("inputs = %v, %v", ins, err)
	}
	if err := r.eng.Answer(ctx, r.tenant.ID, ins[0].ID, json.RawMessage(`"`+secret+`"`), Actor{Name: "u"}); err != nil {
		t.Fatal(err)
	}
	r.assertNoSecret(secret)
}

// A message that is already waiting is what the resume continues with; adding
// "continue" beside it would start a run nobody asked for.
func TestResumeDoesNotAddContinueBesideAWaitingMessage(t *testing.T) {
	r := newRig(t, nil, fakellm.Script(`log("tick")`), fakellm.Script(`log("tock")`), answerNow)
	r.define("a", nil, Limits{MaxIterations: 2})
	ag := r.start("a", "loop")
	r.run()
	r.waitStatus(ag.ID, StatusPaused, wait)
	ctx := context.Background()
	if err := r.eng.Message(ctx, r.tenant.ID, ag.ID, "do this instead"); err != nil {
		t.Fatal(err)
	}
	if err := r.eng.Resume(ctx, r.tenant.ID, ag.ID, ""); err != nil {
		t.Fatal(err)
	}
	r.waitStatus(ag.ID, StatusCompleted, wait)
	var users []string
	for _, s := range r.steps(ag.ID) {
		if s.StepType == "user" {
			users = append(users, s.Content)
		}
	}
	if len(users) != 2 || users[1] != "do this instead" {
		t.Fatalf("user steps = %q, want the original and the waiting message only", users)
	}
	if n := r.count(`SELECT count(*) FROM agent_inbox WHERE consumed_at IS NULL`); n != 0 {
		t.Fatalf("%d messages left unconsumed", n)
	}
}
