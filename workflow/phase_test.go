package workflow

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/llm"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
)

const wait = 30 * time.Second

var answerNow = fakellm.Script(`answer("done")`)

// A phase that lost the fence must leave nothing behind, and the retry must
// start from the log as it was: the user step once, the message still in the
// inbox.
func TestFencing_EpochBumpedBetweenStepAndCommit(t *testing.T) {
	r := newRig(t, func(o *Options) { o.Workers = 0 }, answerNow, answerNow)
	r.define("a", nil, Limits{})
	ag := r.start("a", "hello")
	ctx := context.Background()

	var once sync.Once
	r.eng.hooks.beforeCommit = func(ctx context.Context, id string) {
		once.Do(func() {
			// What Pause or Kill does: an outsider changes the agent.
			if _, err := r.pool.Exec(ctx, `UPDATE agents SET epoch = epoch + 1, version = version + 1 WHERE id = $1`, id); err != nil {
				t.Error(err)
			}
		})
	}

	out, err := r.eng.runPhase(ctx, nil, ag.ID, false)
	if err != nil || out != outFenced {
		t.Fatalf("first phase = %v, %v; want it fenced", out, err)
	}
	if got := r.stepTypes(ag.ID); len(got) != 0 {
		t.Fatalf("a fenced phase wrote steps: %v", got)
	}
	if n := r.count(`SELECT count(*) FROM agent_inbox WHERE consumed_at IS NULL`); n != 1 {
		t.Fatalf("the fenced phase consumed the message: %d unconsumed", n)
	}
	if n := r.count(`SELECT count(*) FROM events WHERE agent_id = $1 AND type <> 'status'`, ag.ID); n != 0 {
		t.Fatalf("a fenced phase published %d events", n)
	}

	out, err = r.eng.runPhase(ctx, nil, ag.ID, false)
	if err != nil || out != outFinished {
		t.Fatalf("second phase = %v, %v; want it committed", out, err)
	}
	if got := strings.Join(r.stepTypes(ag.ID), ","); got != "user,execute_js" {
		t.Fatalf("steps after the retry = %s, want user,execute_js (one user step: the fenced one is gone)", got)
	}
	if n := r.count(`SELECT count(*) FROM agent_inbox WHERE consumed_at IS NULL`); n != 0 {
		t.Fatalf("the message was not consumed by the phase that committed")
	}
	if len(r.llm.Requests()) != 2 {
		t.Fatalf("model requests = %d, want 2 (the fenced phase's call was spent and dropped)", len(r.llm.Requests()))
	}
}

// Two workers handed the same agent (River rescued a job that was still
// running) both do the phase; exactly one may commit it.
func TestVersionRace_TwoWorkersOneCommit(t *testing.T) {
	r := newRig(t, func(o *Options) { o.Workers = 0 }, answerNow, answerNow)
	r.define("a", nil, Limits{})
	ag := r.start("a", "hello")

	var arrived sync.WaitGroup
	arrived.Add(2)
	r.eng.hooks.beforeCommit = func(context.Context, string) {
		// Both are past their Step before either commits, so the race is
		// decided by the database and not by who was faster.
		arrived.Done()
		arrived.Wait()
	}

	type result struct {
		out phaseOutcome
		err error
	}
	results := make(chan result, 2)
	for i := 0; i < 2; i++ {
		go func() {
			out, err := r.eng.runPhase(context.Background(), nil, ag.ID, false)
			results <- result{out, err}
		}()
	}
	var committed, fenced int
	for i := 0; i < 2; i++ {
		select {
		case res := <-results:
			switch {
			case res.err != nil:
				t.Fatalf("phase error: %v", res.err)
			case res.out == outFinished:
				committed++
			case res.out == outFenced:
				fenced++
			default:
				t.Fatalf("unexpected outcome %v", res.out)
			}
		case <-time.After(wait):
			t.Fatal("a phase never returned")
		}
	}
	if committed != 1 || fenced != 1 {
		t.Fatalf("committed %d, fenced %d; want one of each", committed, fenced)
	}
	if got := strings.Join(r.stepTypes(ag.ID), ","); got != "user,execute_js" {
		t.Fatalf("steps = %s, want exactly one phase's worth", got)
	}
	if v := r.agent(ag.ID).Version; v != 1 {
		t.Fatalf("version = %d, want 1 (one commit)", v)
	}
}

// An agent that answers takes two phases (think, then act). With room for
// both in one job they share it; with room for one the second is a new job,
// queued in the commit of the first.
func TestAgentAnswersInTwoPhases(t *testing.T) {
	for _, tc := range []struct {
		name      string
		perJob    int
		wantJobs  int
		wantTypes string
	}{
		{"both phases in one job", 4, 1, "user,execute_js,execute_js_result,response"},
		{"one phase per job", 1, 2, "user,execute_js,execute_js_result,response"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, func(o *Options) { o.MaxPhasesPerJob = tc.perJob }, fakellm.Script(`answer("all done")`))
			r.define("a", nil, Limits{})
			ag := r.start("a", "do it")
			r.run()

			got := r.waitStatus(ag.ID, StatusCompleted, wait)
			if g := strings.Join(r.stepTypes(ag.ID), ","); g != tc.wantTypes {
				t.Fatalf("steps = %s, want %s", g, tc.wantTypes)
			}
			if n := len(r.llm.Requests()); n != 1 {
				t.Fatalf("model requests = %d, want 1: the act phase must not think again", n)
			}
			if got.Version != 2 {
				t.Fatalf("version = %d, want 2: each phase commits on its own, whatever the job count", got.Version)
			}
			eventually(t, "the jobs to complete", wait, func() bool {
				return equal(r.jobStates(ag.ID), strings.Split(strings.TrimSuffix(strings.Repeat("completed,", tc.wantJobs), ","), ","))
			})
			if n := r.count(`SELECT count(*) FROM events WHERE agent_id = $1 AND type = 'response'`, ag.ID); n != 1 {
				t.Fatalf("response events = %d, want 1", n)
			}
			if n := r.count(`SELECT count(*) FROM events WHERE agent_id = $1 AND type = 'status'`, ag.ID); n != 2 {
				t.Fatalf("status events = %d, want created->running and running->completed", n)
			}
		})
	}
}

// A script that sleeps stops the run, the agent goes to sleep with a job
// scheduled at the wake-up time, and the script that runs after it sees the
// clock moved on.
func TestSleepSchedulesTheWakeUp(t *testing.T) {
	r := newRig(t, nil, fakellm.Script(`const t0 = Date.now(); sleep(1500); answer("slept " + (Date.now() - t0))`))
	r.define("a", nil, Limits{})
	ag := r.start("a", "nap")
	r.run()

	sl := r.waitStatus(ag.ID, StatusSleeping, wait)
	if sl.WakeAt == nil || sl.Suspension == nil || sl.Suspension.Reason != sandbox.SuspendSleep {
		t.Fatalf("a sleeping agent must carry its wake-up and its suspension: %+v", sl)
	}
	var scheduled time.Time
	eventually(t, "the wake-up job to be scheduled", wait, func() bool {
		err := r.pool.QueryRow(context.Background(),
			`SELECT scheduled_at FROM river_job WHERE kind = 'agent_phase' AND state = 'scheduled' AND args->>'agent_id' = $1`, ag.ID).Scan(&scheduled)
		return err == nil
	})
	if d := scheduled.Sub(*sl.WakeAt); d < -time.Millisecond || d > time.Millisecond {
		t.Fatalf("job scheduled at %s, agent wakes at %s", scheduled, sl.WakeAt)
	}

	r.waitStatus(ag.ID, StatusCompleted, wait)
	steps := r.steps(ag.ID)
	var result string
	for _, s := range steps {
		if s.StepType == "response" {
			result = s.Content
		}
	}
	if !strings.Contains(result, "slept ") {
		t.Fatalf("the resumed script did not run to its answer: %q (steps %v)", result, r.stepTypes(ag.ID))
	}
	m := regexp.MustCompile(`slept (\d+)`).FindStringSubmatch(result)
	ms, _ := strconv.Atoi(m[1])
	if ms < 1500 {
		t.Fatalf("the script saw %dms pass over a 1500ms sleep: %q", ms, result)
	}
	if n := len(r.llm.Requests()); n != 1 {
		t.Fatalf("model requests = %d, want 1: waking up must re-run the stored script, not think again", n)
	}
	types := strings.Join(r.stepTypes(ag.ID), ",")
	if types != "user,execute_js,suspend,resume,execute_js_result,response" {
		t.Fatalf("steps = %s", types)
	}
}

// A provider's 500 costs a retry, not an error in the agent's log: the failed
// phase is dropped whole and the retry commits once.
func TestTransientLLMErrorIsRetriedAndCommittedOnce(t *testing.T) {
	r := newRig(t, nil, fakellm.Fail, answerNow)
	r.define("a", nil, Limits{})
	ag := r.start("a", "hello")
	r.run()

	r.waitStatus(ag.ID, StatusCompleted, wait)
	if got := strings.Join(r.stepTypes(ag.ID), ","); got != "user,execute_js,execute_js_result,response" {
		t.Fatalf("steps = %s: the failed attempt left something behind", got)
	}
	if n := len(r.llm.Requests()); n != 2 {
		t.Fatalf("model requests = %d, want 2", n)
	}
	var attempt int
	if err := r.pool.QueryRow(context.Background(),
		`SELECT attempt FROM river_job WHERE kind = 'agent_phase' ORDER BY id LIMIT 1`).Scan(&attempt); err != nil || attempt != 2 {
		t.Fatalf("attempt = %d, %v; want the first job retried once", attempt, err)
	}
	if n := r.count(`SELECT count(*) FROM events WHERE agent_id = $1 AND type = 'error'`, ag.ID); n != 0 {
		t.Fatalf("the dropped attempt published %d error events", n)
	}
}

// On its last attempt a failing phase stops being retried and is kept, with
// its error step, so the failure is explained.
func TestTransientLLMErrorOnTheLastAttemptFailsTheAgent(t *testing.T) {
	r := newRig(t, nil, fakellm.Fail)
	r.define("a", nil, Limits{})
	ag := r.start("a", "hello")
	ctx := context.Background()

	// Replace the first job with one that has a single attempt: the engine
	// takes its attempts from River, and five of them would cost the test
	// five backoffs. The worker is not running yet, so nothing has seen it.
	if _, err := r.pool.Exec(ctx, `DELETE FROM river_job`); err != nil {
		t.Fatal(err)
	}
	opts := PhaseArgs{}.InsertOpts()
	opts.MaxAttempts = 1
	if _, err := r.eng.river.Insert(ctx, PhaseArgs{AgentID: ag.ID}, &opts); err != nil {
		t.Fatal(err)
	}
	r.run()

	got := r.waitStatus(ag.ID, StatusFailed, wait)
	if !strings.Contains(got.Failure, "llm") {
		t.Fatalf("failure = %q, want the model error", got.Failure)
	}
	types := r.stepTypes(ag.ID)
	if types[len(types)-1] != "error" {
		t.Fatalf("steps = %v, want the error step kept on the last attempt", types)
	}
}

// MaxIterations ends the run, not the agent: it pauses with a reason an
// operator can act on, and the error step explaining it is kept.
func TestMaxIterationsPausesTheAgent(t *testing.T) {
	r := newRig(t, nil, fakellm.Script(`log("tick")`), fakellm.Script(`log("tock")`))
	r.define("a", nil, Limits{MaxIterations: 2})
	ag := r.start("a", "loop")
	r.run()

	got := r.waitStatus(ag.ID, StatusPaused, wait)
	if got.WaitingReason != ReasonMaxIterations {
		t.Fatalf("paused for %q, want %q", got.WaitingReason, ReasonMaxIterations)
	}
	types := r.stepTypes(ag.ID)
	if types[len(types)-1] != "error" {
		t.Fatalf("steps = %v, want the run's error step kept", types)
	}
	if n := len(r.llm.Requests()); n != 2 {
		t.Fatalf("model requests = %d, want 2", n)
	}
	// Four phases fill a job, the fifth (the one that hits the limit) is the
	// next job's; none is left queued once the agent is paused.
	eventually(t, "the jobs to complete without a successor", wait, func() bool {
		return equal(r.jobStates(ag.ID), []string{"completed", "completed"})
	})
}

// A hard kill must reach into the model call that is in flight; waiting for it
// to end by itself can take the whole phase timeout.
func TestHardKillCancelsTheInFlightStep(t *testing.T) {
	r := newRig(t, nil, fakellm.Hang)
	r.define("a", nil, Limits{})
	ag := r.start("a", "hello")
	r.run()

	eventually(t, "the model request to arrive", wait, func() bool { return len(r.llm.Requests()) == 1 })
	// What Kill(hard) does: the status change and the notification together.
	tx, err := r.pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(context.Background(), `UPDATE agents SET status = 'killed', epoch = epoch + 1, version = version + 1 WHERE id = $1`, ag.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(context.Background(), `SELECT pg_notify('workflow_kill', $1)`, ag.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}

	eventually(t, "the model request to be abandoned", 10*time.Second, func() bool { return r.llm.Abandoned() == 1 })
	eventually(t, "the job to end", 10*time.Second, func() bool { return equal(r.jobStates(ag.ID), []string{"completed"}) })
	if got := r.stepTypes(ag.ID); len(got) != 0 {
		t.Fatalf("a killed phase left steps: %v", got)
	}
	if st := r.agent(ag.ID).Status; st != StatusKilled {
		t.Fatalf("status = %s, want killed", st)
	}
}

// A process that is going away drops its phase and gives the job back at no
// cost; whichever worker comes next runs it from the log.
func TestShutdownMidPhaseHandsTheJobToTheNextWorker(t *testing.T) {
	r := newRig(t, nil, fakellm.Hang, answerNow)
	r.define("a", nil, Limits{})
	ag := r.start("a", "hello")
	ctx := context.Background()
	if err := r.eng.StartWorker(ctx); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the model request to arrive", wait, func() bool { return len(r.llm.Requests()) == 1 })

	stopCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := r.eng.StopAndCancel(stopCtx); err != nil {
		t.Fatal(err)
	}
	if got := r.stepTypes(ag.ID); len(got) != 0 {
		t.Fatalf("the cancelled phase left steps: %v", got)
	}
	states := r.jobStates(ag.ID)
	if len(states) != 1 || (states[0] != "available" && states[0] != "scheduled") {
		t.Fatalf("job states after shutdown = %v, want one job back in the queue", states)
	}
	var attempt int
	if err := r.pool.QueryRow(ctx, `SELECT attempt FROM river_job WHERE kind = 'agent_phase'`).Scan(&attempt); err != nil || attempt > 0 {
		t.Fatalf("attempt = %d, %v; a shutdown must not cost an attempt", attempt, err)
	}

	// A new process: its own engine and River client on the same database.
	second := newEngine(t, r.pool, r.llm, nil)
	runWorker(t, second)
	eventually(t, "the next worker to finish the agent", wait, func() bool {
		a, err := second.Get(ctx, r.tenant.ID, ag.ID)
		return err == nil && a.Status == StatusCompleted
	})
	if got := strings.Join(r.stepTypes(ag.ID), ","); got != "user,execute_js,execute_js_result,response" {
		t.Fatalf("steps = %s", got)
	}
}

// A call that needs a person stops the run with the agent waiting, the
// suspension stored for whoever answers it, and nothing queued.
func TestApprovalSuspendLeavesTheAgentWaiting(t *testing.T) {
	send, sent := fakellm.CountingPack("send", sandbox.Irreversible)
	r := newRig(t, func(o *Options) { o.Capabilities = map[string]agentloop.Capability{"send": send} },
		fakellm.Script(`send("x"); answer("done")`))
	r.define("a", []string{"send"}, Limits{})
	ag := r.start("a", "mail them")
	r.run()

	got := r.waitStatus(ag.ID, StatusWaiting, wait)
	if got.WaitingReason != ReasonApproval {
		t.Fatalf("waiting for %q, want approval", got.WaitingReason)
	}
	if got.Suspension == nil || got.Suspension.Reason != sandbox.SuspendApproval || got.Suspension.Call.Name != "send" || got.Suspension.Call.Seq == 0 {
		t.Fatalf("suspension = %+v: a resume needs the script and the call", got.Suspension)
	}
	if sent.Load() != 0 {
		t.Fatalf("the handler ran %d times before anyone approved", sent.Load())
	}
	eventually(t, "the job to complete without a successor", wait, func() bool {
		return equal(r.jobStates(ag.ID), []string{"completed"})
	})
	if got := strings.Join(r.stepTypes(ag.ID), ","); got != "user,execute_js,suspend" {
		t.Fatalf("steps = %s", got)
	}
}

func TestTenantsAndDefinitions(t *testing.T) {
	r := newRig(t, func(o *Options) { o.Workers = 0 })
	ctx := context.Background()
	d1 := r.define("a", nil, Limits{})
	d2 := r.define("a", []string{"markdown"}, Limits{})
	if d1.Version != 1 || d2.Version != 2 {
		t.Fatalf("versions = %d, %d; want 1, 2", d1.Version, d2.Version)
	}
	ag := r.start("a", "hi")
	if ag.DefinitionVersion != 2 || ag.Status != StatusRunning {
		t.Fatalf("agent = %+v, want running on the latest version", ag)
	}
	other, tok, err := r.eng.CreateTenant(ctx, "other")
	if err != nil || tok == "" {
		t.Fatal(err)
	}
	if _, err := r.eng.Get(ctx, other.ID, ag.ID); err == nil {
		t.Fatal("another tenant read the agent")
	}
	if _, err := r.eng.Start(ctx, other.ID, StartSpec{Definition: "a", Message: "x"}); err == nil {
		t.Fatal("another tenant started an agent from a definition that is not its own")
	}
}

// A job that finds nothing to do must not strand an agent that became
// runnable while the job was running: the Resume or Message that changed it
// was refused a job of its own because this one was still there.
func TestFinishingJobPicksUpWorkThatArrivedMeanwhile(t *testing.T) {
	r := newRig(t, nil, answerNow)
	r.define("a", nil, Limits{})
	ag := r.start("a", "hello")
	ctx := context.Background()
	if _, err := r.pool.Exec(ctx, `UPDATE agents SET status = 'paused' WHERE id = $1`, ag.ID); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	r.eng.hooks.beforeFinish = func(ctx context.Context, id string) {
		once.Do(func() {
			if _, err := r.pool.Exec(ctx, `UPDATE agents SET status = 'running', version = version + 1 WHERE id = $1`, id); err != nil {
				t.Error(err)
			}
		})
	}
	r.run()

	r.waitStatus(ag.ID, StatusCompleted, wait)
	eventually(t, "both jobs to complete", wait, func() bool {
		return equal(r.jobStates(ag.ID), []string{"completed", "completed"})
	})
}

// A phase timeout during Think is the common way a slow model shows up; it
// must end in a retry and, on the last attempt, a failed agent, not a job
// River silently discards with the agent still marked running.
func TestPhaseTimeoutDuringThinkIsRetriedThenFails(t *testing.T) {
	r := newRig(t, nil, fakellm.Hang, fakellm.Hang)
	r.define("a", nil, Limits{PhaseTimeoutSeconds: 1})
	ag := r.start("a", "hello")
	ctx := context.Background()
	if _, err := r.pool.Exec(ctx, `DELETE FROM river_job`); err != nil {
		t.Fatal(err)
	}
	opts := PhaseArgs{}.InsertOpts()
	opts.MaxAttempts = 2
	if _, err := r.eng.river.Insert(ctx, PhaseArgs{AgentID: ag.ID}, &opts); err != nil {
		t.Fatal(err)
	}
	r.run()

	got := r.waitStatus(ag.ID, StatusFailed, wait)
	if !strings.Contains(got.Failure, "deadline") && !strings.Contains(got.Failure, "timeout") {
		t.Fatalf("failure = %q, want the timeout", got.Failure)
	}
	if n := len(r.llm.Requests()); n != 2 {
		t.Fatalf("model requests = %d, want 2 (one retry)", n)
	}
	eventually(t, "the job to end", wait, func() bool { return equal(r.jobStates(ag.ID), []string{"completed"}) })
}

// Whatever makes the last attempt fail, the agent must not be left running
// with no job: River discards the job and nothing else would queue one.
func TestLastAttemptErrorFailsTheAgent(t *testing.T) {
	r := newRig(t, nil, answerNow)
	r.define("a", nil, Limits{})
	ag := r.start("a", "hello")
	ctx := context.Background()
	if _, err := r.pool.Exec(ctx, `DELETE FROM river_job`); err != nil {
		t.Fatal(err)
	}
	// The definition is gone: loading it fails on every attempt, an error
	// that is neither the model's nor the loop's.
	if _, err := r.pool.Exec(ctx, `ALTER TABLE agents DROP CONSTRAINT agents_tenant_id_definition_id_definition_version_fkey`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.pool.Exec(ctx, `DELETE FROM definitions`); err != nil {
		t.Fatal(err)
	}
	opts := PhaseArgs{}.InsertOpts()
	opts.MaxAttempts = 1
	if _, err := r.eng.river.Insert(ctx, PhaseArgs{AgentID: ag.ID}, &opts); err != nil {
		t.Fatal(err)
	}
	r.run()

	got := r.waitStatus(ag.ID, StatusFailed, wait)
	if got.Failure == "" {
		t.Fatal("a failed agent must say why")
	}
}

// A job does not start another phase once its window is over, so a job's
// length is bounded by PhaseWindow plus one PhaseTimeout, which is what
// JobTimeout is checked against.
func TestJobStartsNoPhaseAfterItsWindow(t *testing.T) {
	r := newRig(t, func(o *Options) { o.PhaseWindow = time.Millisecond; o.MaxPhasesPerJob = 4 }, answerNow)
	r.define("a", nil, Limits{})
	ag := r.start("a", "hello")
	r.run()

	r.waitStatus(ag.ID, StatusCompleted, wait)
	eventually(t, "two jobs, one phase each", wait, func() bool {
		return equal(r.jobStates(ag.ID), []string{"completed", "completed"})
	})
}

type budgetClient struct{ llm.Client }

func (budgetClient) Stream(context.Context, llm.CompletionRequest, func(string)) (llm.CompletionResponse, error) {
	return llm.CompletionResponse{}, ErrBudgetExhausted
}

// A phase that is dropped must not eat the message it started from.
func TestStatusOnlyCommitLeavesTheInboxMessage(t *testing.T) {
	r := newRig(t, func(o *Options) { o.Workers = 0; o.LLM = budgetClient{} })
	r.define("a", nil, Limits{})
	ag := r.start("a", "hello")

	out, err := r.eng.runPhase(context.Background(), nil, ag.ID, false)
	if err != nil || out != outFinished {
		t.Fatalf("phase = %v, %v", out, err)
	}
	if st := r.agent(ag.ID); st.Status != StatusPaused || st.WaitingReason != ReasonBudget {
		t.Fatalf("agent = %s/%s, want paused for budget", st.Status, st.WaitingReason)
	}
	if n := r.count(`SELECT count(*) FROM agent_inbox WHERE consumed_at IS NULL`); n != 1 {
		t.Fatalf("unconsumed inbox rows = %d, want 1: the user step was dropped, so the message must stay", n)
	}
}

// A message that arrives while the answering phase runs was refused a job of
// its own; the commit must see it and keep the agent running.
func TestAnswerWithMessageArrivedMeanwhileKeepsRunning(t *testing.T) {
	r := newRig(t, func(o *Options) { o.Workers = 0 }, answerNow)
	r.define("a", nil, Limits{})
	ag := r.start("a", "hello")
	ctx := context.Background()
	if out, err := r.eng.runPhase(ctx, nil, ag.ID, true); err != nil || out != outContinue {
		t.Fatalf("think phase = %v, %v", out, err)
	}
	r.eng.hooks.beforeCommit = func(ctx context.Context, id string) {
		if _, err := r.pool.Exec(ctx, `INSERT INTO agent_inbox (agent_id, body) VALUES ($1, 'and another thing')`, id); err != nil {
			t.Error(err)
		}
	}
	if out, err := r.eng.runPhase(ctx, nil, ag.ID, false); err != nil || out != outFinished {
		t.Fatalf("act phase = %v, %v", out, err)
	}
	if st := r.agent(ag.ID).Status; st != StatusRunning {
		t.Fatalf("status = %s, want running: a message is waiting", st)
	}
}

// A finished job's deferred cleanup must not unregister the job that
// replaced it, or a hard kill would miss the phase that is actually running.
func TestRunsEndOfOldRegistrationKeepsTheNewOne(t *testing.T) {
	rs := newRuns()
	_, endOld := rs.begin(context.Background(), "a1")
	ctxNew, endNew := rs.begin(context.Background(), "a1")
	defer endNew()
	endOld()
	rs.kill("a1")
	if !errors.Is(context.Cause(ctxNew), errKilled) {
		t.Fatalf("the new registration was lost: cause %v", context.Cause(ctxNew))
	}
}
