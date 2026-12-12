package workflow

import (
	"context"
	"errors"
	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
	"slices"
	"testing"

	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
)

func callEv(seq, index int, verdict string, cached bool, sites ...[2]int) agentloop.RunEvent {
	return agentloop.RunEvent{Type: "sandbox_event", Args: map[string]any{
		"kind": "call",
		"payload": map[string]any{
			"seq": int64(seq), "index": index, "name": "f", "verdict": verdict, "cached": cached, "sites": sites,
		},
	}}
}

// The collector keeps no cached account and replaces only a suspended one.
func TestCallFeed_DedupeSemantics(t *testing.T) {
	f := newCallFeed()
	at := [2]int{3, 5} // line 3 of the wrapped script is line 2 of the author's
	f.observe(callEv(1, 0, "allow", false, at))
	f.observe(callEv(1, 0, "allow", true, at)) // a replay: not news
	f.observe(callEv(1, 1, "suspended", false, at))
	f.observe(callEv(1, 1, "allow", false, at)) // the later account replaces it
	f.observe(callEv(1, 1, "deny", false, at))  // and then it stands
	f.observe(callEv(1, 2, "allow", true, at))  // cached only: kept, a dropped phase may have run it
	f.observe(callEv(1, 3, "allow", false))     // no site: nothing to place
	got := f.calls("a\nb\nc")
	if len(got) != 3 || got[2].Index != 2 {
		t.Fatalf("calls = %+v, want indexes 0, 1, 2", got)
	}
	if got[0].Index != 0 || got[0].Verdict != "allow" || got[0].Line != 2 || got[0].Col != 5 {
		t.Errorf("first = %+v", got[0])
	}
	if got[1].Index != 1 || got[1].Verdict != "allow" {
		t.Errorf("second = %+v, want the first later account", got[1])
	}
}

func (r *rig) callEvents(id string) []map[string]any { return r.eventTypes(id, "call") }

// keyed counts the accounts of each call.
func keyed(evs []map[string]any) map[[2]int]int {
	out := map[[2]int]int{}
	for _, e := range evs {
		out[[2]int{int(e["seq"].(float64)), int(e["index"].(float64))}]++
	}
	return out
}

func TestCallFeed_WorkflowInstance(t *testing.T) {
	r := newRig(t, nil)
	r.defineWorkflow("pay", approveFlow)
	// A webhook on everything a webhook may subscribe to must still see no
	// "call": there is one per gated call, which would be a request per call.
	if _, _, err := r.eng.CreateWebhook(context.Background(), r.tenant.ID, "https://hooks.example.test/x", nil); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(WebhookEvents, "call") {
		t.Fatal(`"call" must not be a webhook event`)
	}
	if _, _, err := r.eng.CreateWebhook(context.Background(), r.tenant.ID, "https://hooks.example.test/y", []string{"call"}); err == nil {
		t.Fatal("a subscription to call was accepted")
	}
	r.run()
	ag := r.startInstance("pay", `{"id":"inv-7"}`)
	ap := r.waitApproval("pending")
	r.waitStatus(ag.ID, StatusWaiting, wait)

	evs := r.callEvents(ag.ID)
	// stage (index 0) and approve (index 1, suspended): one account each.
	if k := keyed(evs); len(k) != 2 || k[[2]int{int(evs[0]["seq"].(float64)), 0}] != 1 {
		t.Fatalf("before the decision: %v", evs)
	}
	var susp map[string]any
	for _, e := range evs {
		if e["verdict"] == "suspended" {
			susp = e
		}
	}
	if susp == nil {
		t.Fatalf("no suspended call among %v", evs)
	}
	// The approval event names the call it waits at.
	aps := r.eventTypes(ag.ID, "approval")
	if len(aps) != 1 || aps[0]["seq"] != susp["seq"] || aps[0]["index"] != susp["index"] {
		t.Fatalf("approval %v does not name the suspended call %v", aps, susp)
	}
	if err := r.decide(ap.ID, true, Actor{Name: "fiona", Roles: []string{"finance"}}); err != nil {
		t.Fatal(err)
	}
	r.waitStatus(ag.ID, StatusCompleted, wait)

	evs = r.callEvents(ag.ID)
	k := keyed(evs)
	for id, n := range k {
		want := 1
		if float64(id[1]) == susp["index"].(float64) {
			want = 2 // the suspended account and exactly one later
		}
		if n != want {
			t.Errorf("call %v has %d accounts, want %d (%v)", id, n, want, evs)
		}
	}
	if len(k) != 2 {
		t.Errorf("only %d calls on the feed: %v", len(k), evs)
	}
	dec := r.eventTypes(ag.ID, "approval_decided")
	if len(dec) != 1 || dec[0]["seq"] != susp["seq"] || dec[0]["index"] != susp["index"] {
		t.Errorf("approval_decided = %v, want the call %v", dec, susp)
	}
	for _, e := range evs {
		if e["run_id"] == "" || e["line"].(float64) < 1 || e["col"].(float64) < 1 {
			t.Errorf("event without a position: %v", e)
		}
	}
	if n := r.count(`SELECT count(*) FROM webhook_deliveries d JOIN events e ON e.id = d.event_id WHERE e.type = 'call'`); n != 0 {
		t.Errorf("%d webhook deliveries for call events", n)
	}
}

// A phase that did not commit has no calls on the feed, and its re-run writes
// them once.
func TestCallFeed_FencedPhaseWritesNone(t *testing.T) {
	r := newRig(t, nil)
	r.defineWorkflow("pay", approveFlow)
	ag := r.startInstance("pay", `{"id":"inv-7"}`)
	ctx := context.Background()
	r.eng.hooks.beforeCommit = func(ctx context.Context, id string) {
		r.eng.hooks.beforeCommit = nil
		if _, err := r.pool.Exec(ctx, `UPDATE agents SET epoch = epoch + 1, version = version + 1 WHERE id = $1`, id); err != nil {
			t.Error(err)
		}
	}
	if out, err := r.eng.runPhase(ctx, nil, ag.ID, false); err != nil || out != outFenced {
		t.Fatalf("phase = %v, %v; want outFenced", out, err)
	}
	if n := len(r.callEvents(ag.ID)); n != 0 {
		t.Fatalf("a fenced phase wrote %d call events", n)
	}
	r.run()
	r.waitApproval("pending")
	for id, n := range keyed(r.callEvents(ag.ID)) {
		if n != 1 {
			t.Errorf("call %v has %d accounts after the re-run, want 1", id, n)
		}
	}
}

func TestCallFeed_AgentInstancesWriteNone(t *testing.T) {
	rec := &recorder{}
	r, _ := effectRig(t, rec, nil, fakellm.Script(writeThenNotify))
	r.defineAllowing("a", []string{"countWrite", "notify"}, []string{"notify"})
	r.run()
	ag := r.start("a", "go")
	r.waitStatus(ag.ID, StatusCompleted, wait)
	r.waitOutbox(ag.ID, "delivered")
	if n := len(r.callEvents(ag.ID)); n != 0 {
		t.Fatalf("an agent run wrote %d call events", n)
	}
	// The effect's events name the call that queued it.
	for _, typ := range []string{"effect_queued", "effect_delivered"} {
		evs := r.eventTypes(ag.ID, typ)
		if len(evs) != 1 {
			t.Fatalf("%s events = %v", typ, evs)
		}
		if _, ok := evs[0]["seq"]; !ok {
			t.Errorf("%s has no seq: %v", typ, evs[0])
		}
		if _, ok := evs[0]["index"]; !ok {
			t.Errorf("%s has no index: %v", typ, evs[0])
		}
	}
}

// A child's end names the spawn in the parent's script, so a diagram can put
// it on that node.
func TestCallFeed_AgentFinishedNamesTheSpawn(t *testing.T) {
	r := newChildRig(t, map[string][]string{"finder-m": {fakellm.Script(`answer("x")`)}}, nil)
	r.defineAgent("finder", "finder-m")
	r.defineParent("wf", `return agent("finder", "go");`, []string{"finder"})
	r.run()
	ag := r.startInstance("wf", `{}`)
	r.waitStatus(ag.ID, StatusCompleted, wait)
	fin := r.eventTypes(ag.ID, "agent_finished")
	if len(fin) != 1 {
		t.Fatalf("agent_finished = %v", fin)
	}
	if _, ok := fin[0]["seq"]; !ok {
		t.Errorf("no seq: %v", fin[0])
	}
	if fin[0]["index"] == nil {
		t.Errorf("no index: %v", fin[0])
	}
	calls := keyed(r.callEvents(ag.ID))
	if calls[[2]int{int(fin[0]["seq"].(float64)), int(fin[0]["index"].(float64))}] == 0 {
		t.Errorf("agent_finished %v names no call on the feed %v", fin[0], calls)
	}
}

// verdictsOf is each call's feed accounts in order, by name.
func verdictsOf(evs []map[string]any) map[string][]string {
	out := map[string][]string{}
	for _, e := range evs {
		n := e["name"].(string)
		out[n] = append(out[n], e["verdict"].(string))
	}
	return out
}

// A resumed phase that is dropped after the call cache took its calls: the
// retry replays them as cached, and they must still reach the feed.
func TestCallFeed_DroppedResumePhaseKeepsItsCalls(t *testing.T) {
	t.Run("fenced after the decision", func(t *testing.T) {
		r := newRig(t, nil)
		r.defineWorkflow("pay", approveFlow)
		r.run()
		ag := r.startInstance("pay", `{"id":"inv-7"}`)
		ap := r.waitApproval("pending")
		r.waitStatus(ag.ID, StatusWaiting, wait)
		fenced := make(chan struct{})
		r.eng.hooks.beforeCommit = func(ctx context.Context, id string) {
			r.eng.hooks.beforeCommit = nil
			if _, err := r.pool.Exec(ctx, `UPDATE agents SET epoch = epoch + 1, version = version + 1 WHERE id = $1`, id); err != nil {
				t.Error(err)
			}
			close(fenced)
		}
		if err := r.decide(ap.ID, true, Actor{Name: "fiona", Roles: []string{"finance"}}); err != nil {
			t.Fatal(err)
		}
		r.waitStatus(ag.ID, StatusCompleted, wait)
		<-fenced
		got := verdictsOf(r.callEvents(ag.ID))
		if want := []string{"suspended", "approved"}; !slices.Equal(got["wf.approve"], want) {
			t.Errorf("approve accounts = %v, want %v", got["wf.approve"], want)
		}
		if len(got["wf.stage"]) != 1 {
			t.Errorf("stage accounts = %v", got["wf.stage"])
		}
	})
	t.Run("commit fails after the decision", func(t *testing.T) {
		r, _ := effectRig(t, &recorder{}, nil)
		r.defineWorkflow("pay", `const ok = approve("finance", {}); countWrite("a"); return ok;`, "countWrite")
		r.run()
		ag := r.startInstance("pay", `{}`)
		ap := r.waitApproval("pending")
		r.waitStatus(ag.ID, StatusWaiting, wait)
		failed := make(chan struct{})
		r.eng.hooks.afterFlush = func() error {
			r.eng.hooks.afterFlush = nil
			close(failed)
			return errors.New("commit lost")
		}
		if err := r.decide(ap.ID, true, Actor{Name: "fiona", Roles: []string{"finance"}}); err != nil {
			t.Fatal(err)
		}
		r.waitStatus(ag.ID, StatusCompleted, wait)
		<-failed
		got := verdictsOf(r.callEvents(ag.ID))
		if len(got["countWrite"]) != 1 {
			t.Errorf("countWrite accounts = %v, want one; the retry replays it from the cache", got["countWrite"])
		}
		if want := []string{"suspended", "approved"}; !slices.Equal(got["wf.approve"], want) {
			t.Errorf("approve accounts = %v, want %v", got["wf.approve"], want)
		}
	})
}

// A phase that ends the instance without being committed (the last attempt
// timed out) has no retry to replay its calls, so its commit writes them. The
// real loop reports a run timeout as a failed run, which commits normally, so
// the status-only path is driven at the commit.
func TestCallFeed_TerminalDroppedPhaseWritesItsCalls(t *testing.T) {
	r := newRig(t, nil)
	r.defineWorkflow("w", `stage("a"); return 1;`)
	ag := r.startInstance("w", `{}`)
	ctx := context.Background()
	cur, err := loadAgent(ctx, r.pool, ag.ID)
	if err != nil {
		t.Fatal(err)
	}
	feed := newCallFeed()
	feed.observe(callEv(2, 0, "allow", false, [2]int{2, 6}))
	err = r.eng.commitPhase(ctx, commitSpec{
		Agent: cur, From: StatusRunning, Phase: r.eng.store.BeginPhase(), Effects: &effectStage{},
		Verdict: verdict{Action: actStatusOnly, Status: StatusFailed, Failure: "timed out"},
		Calls:   feed, Code: "stage(\"a\"); return 1;", CallsOnly: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := r.agent(ag.ID); got.Status != StatusFailed {
		t.Fatalf("status = %s", got.Status)
	}
	if v := verdictsOf(r.callEvents(ag.ID)); len(v["f"]) != 1 {
		t.Fatalf("calls = %v, want the one account", v)
	}
}

// The same, through the worker: a script suspended for a reason the engine
// cannot interpret ends the instance at once with nothing committed.
func TestCallFeed_FailAtOnceWritesItsCalls(t *testing.T) {
	weird := agentloop.Capability{
		Name: "weird",
		Build: func(agentloop.BuildContext) ([]sandbox.Pack, error) {
			return []sandbox.Pack{{
				Name: "weird", Prompt: "declare function weird(): string;",
				Funcs: []sandbox.FuncSpec{{Name: "weird", Class: sandbox.Read, NoSimulation: "test",
					Handler: func(sandbox.Call) (any, error) { return nil, sandbox.Suspend("nonsense", nil) }}},
			}}, nil
		},
	}
	r := newRig(t, func(o *Options) { o.Capabilities = map[string]agentloop.Capability{"weird": weird} })
	r.defineWorkflow("w", `stage("a"); weird(); return 1;`, "weird")
	r.run()
	ag := r.startInstance("w", `{}`)
	got := r.waitStatus(ag.ID, StatusFailed, wait)
	if v := verdictsOf(r.callEvents(ag.ID)); len(v["wf.stage"]) != 1 {
		t.Fatalf("calls = %v (failure %q), want the stage call", v, got.Failure)
	}
}

// A call the script saw fail says so on the feed, whatever its verdict was.
func TestCallFeed_ErrorOfAThrowingHandler(t *testing.T) {
	r := newRig(t, nil)
	r.defineWorkflow("bad", `try { sleep("x"); } catch (e) {} return 1;`)
	r.run()
	ag := r.startInstance("bad", `{}`)
	r.waitStatus(ag.ID, StatusCompleted, wait)
	for _, e := range r.callEvents(ag.ID) {
		if e["name"] == "sleep" {
			if s, _ := e["error"].(string); s == "" {
				t.Errorf("no error on %v", e)
			}
			return
		}
	}
	t.Fatalf("no sleep account in %v", r.callEvents(ag.ID))
}
