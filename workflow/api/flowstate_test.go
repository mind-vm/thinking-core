package api_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/workflow"
	"github.com/mind-vm/thinking-core/workflow/examples/rechnungsfreigabe/host"
	"github.com/mind-vm/thinking-core/workflow/flowstate"
	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
)

func flowState(t *testing.T, e *env, token, id string) (flowstate.State, int) {
	t.Helper()
	var st flowstate.State
	code := e.call(token, "GET", "/v1/workflows/instances/"+id+"/flowit-state", nil, &st)
	return st, code
}

// The lead example at its approval, and after it: the picture an operator
// would see. The classifier answers over the limit, so the run stops at the
// question to finance.
func TestFlowStateOfTheLeadExample(t *testing.T) {
	e := newEnvWith(t, func(o *workflow.Options) {
		caps, effects := host.New(host.Backend{})
		for n, c := range caps {
			o.Capabilities[n] = c
		}
		o.Effects = effects
	}, true, 0,
		fakellm.Script(`answer('{"kunde":"ACME","betrag":25000,"email":"buchhaltung@acme.example"}')`),
		fakellm.Script(`answer('{"text":"Guten Tag, anbei die Rechnung."}')`),
	)
	putLead(t, e)
	tok := e.tokenA

	var a struct{ ID string }
	if c := e.call(tok, "POST", "/v1/agents", map[string]any{"definition": "rechnungsfreigabe",
		"input": map[string]any{"auftrag": "Rechnung für ACME über 25000 EUR", "mahnfrist": 50}}, &a); c != http.StatusCreated {
		t.Fatalf("POST agent = %d", c)
	}
	// The first wait is the classifier's; the run is at the approval once the
	// question exists.
	var list struct{ Approvals []struct{ ID string } }
	for deadline := time.Now().Add(20 * time.Second); len(list.Approvals) == 0; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no approval was asked")
		}
		e.call(tok, "GET", "/v1/approvals?status=pending", nil, &list)
	}
	e.waitStatus(tok, a.ID, "waiting")

	st, code := flowState(t, e, tok, a.ID)
	if code != http.StatusOK {
		t.Fatalf("flowit-state = %d", code)
	}
	var def struct {
		CodeHash string `json:"code_hash"`
	}
	e.call(tok, "GET", "/v1/definitions/rechnungsfreigabe", nil, &def)
	if st.CodeHash != def.CodeHash || st.CodeHash == "" {
		t.Errorf("code_hash = %q, want the version's %q", st.CodeHash, def.CodeHash)
	}
	want := map[string]string{
		"/agent:klassifizieren":     flowstate.StatusDone,
		"prüfung/stage:prüfung":     flowstate.StatusDone,
		"prüfung/branch:über Limit": flowstate.StatusDone,
		"prüfung/approval:finance":  flowstate.StatusRunning,
		"rechnung/stage:rechnung":   flowstate.StatusIdle,
		"zahlung/end:2":             flowstate.StatusIdle,
		"prüfung/end:1":             flowstate.StatusIdle,
	}
	for id, w := range want {
		if got := st.Nodes[id].Status; got != w {
			t.Errorf("%s = %q, want %s", id, got, w)
		}
	}
	if m := st.Nodes["prüfung/approval:finance"].Message; m != "wartet auf finance" {
		t.Errorf("approval message = %q", m)
	}
	if got := st.Edges["prüfung/branch:über Limit#when:über Limit->prüfung/approval:finance"]; got != flowstate.EdgeActive {
		t.Errorf("edge into the approval = %q, want active", got)
	}

	// Another tenant's instance and a missing one are 404, as is an agent.
	if _, code := flowState(t, e, e.tokenB, a.ID); code != http.StatusNotFound {
		t.Errorf("another tenant = %d, want 404", code)
	}
	if _, code := flowState(t, e, tok, "00000000-0000-4000-8000-000000000000"); code != http.StatusNotFound {
		t.Errorf("missing = %d, want 404", code)
	}

	// Finance says yes: the rest of the run follows, down to the end.
	if len(list.Approvals) != 1 {
		t.Fatalf("pending = %+v", list.Approvals)
	}
	fin := e.principal("fiona", "finance")
	if c := e.call(fin, "POST", "/v1/approvals/"+list.Approvals[0].ID, map[string]bool{"approve": true}, nil); c != http.StatusOK {
		t.Fatalf("decide = %d", c)
	}
	// The classifier's answer was read from a third party's text, so the mail
	// to its address needs a person too: a question with no role of its own.
	var mail struct{ Approvals []struct{ ID string } }
	for deadline := time.Now().Add(20 * time.Second); len(mail.Approvals) == 0; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the mail was never held for approval")
		}
		e.call(tok, "GET", "/v1/approvals?status=pending", nil, &mail)
	}
	e.waitStatus(tok, a.ID, "waiting")
	st, _ = flowState(t, e, tok, a.ID)
	if n := st.Nodes["versand/effect:notify"]; n.Status != flowstate.StatusRunning || n.Message != "wartet auf Freigabe" {
		t.Errorf("held mail = %+v", n)
	}
	if c := e.call(tok, "POST", "/v1/approvals/"+mail.Approvals[0].ID, map[string]bool{"approve": true}, nil); c != http.StatusOK {
		t.Fatalf("decide the mail = %d", c)
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		st, _ = flowState(t, e, tok, a.ID)
		if st.Nodes["prüfung/approval:finance"].Status == flowstate.StatusDone && st.Nodes["rechnung/stage:rechnung"].Status == flowstate.StatusDone {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the run never moved past the approval: %+v", st.Nodes)
		}
		time.Sleep(50 * time.Millisecond)
	}
	defer func() {
		if t.Failed() {
			var ag map[string]any
			e.call(tok, "GET", "/v1/agents/"+a.ID, nil, &ag)
			st, _ := flowState(t, e, tok, a.ID)
			t.Logf("agent %v\nstate %+v", ag, st)
		}
	}()
	// The reminder to the same address is held the same way.
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		var ag struct{ Status string }
		e.call(tok, "GET", "/v1/agents/"+a.ID, nil, &ag)
		if ag.Status == "completed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("not completed: %s", ag.Status)
		}
		var more struct{ Approvals []struct{ ID string } }
		e.call(tok, "GET", "/v1/approvals?status=pending", nil, &more)
		for _, p := range more.Approvals {
			e.call(tok, "POST", "/v1/approvals/"+p.ID, map[string]bool{"approve": true}, nil)
		}
	}
	st, _ = flowState(t, e, tok, a.ID)
	for _, id := range []string{"prüfung/approval:finance", "rechnung/code:createInvoice", "rechnung/join:1", "versand/effect:notify", "zahlung/wait:1", "zahlung/code:zahlungsstatus"} {
		if got := st.Nodes[id].Status; got != flowstate.StatusDone {
			t.Errorf("%s = %q (%s), want done", id, got, st.Nodes[id].Message)
		}
	}
	if got := st.Edges["prüfung/approval:finance#approved->rechnung/stage:rechnung"]; got != flowstate.EdgeDone {
		t.Errorf("approved edge = %q", got)
	}
	if got := st.Nodes["prüfung/end:1"].Status; got != flowstate.StatusSkipped {
		t.Errorf("the rejection end = %q, want skipped", got)
	}
	ends := 0
	for _, id := range []string{"zahlung/end:1", "zahlung/end:2"} {
		if st.Nodes[id].Status == flowstate.StatusDone {
			ends++
		}
	}
	if ends != 1 {
		t.Errorf("%d ends done, want exactly the one the run came to: %+v", ends, st.Nodes)
	}

	// An instance of a plain agent has no diagram. Started last: it would
	// otherwise take a canned reply the run above needs.
	var agent struct{ ID string }
	e.call(tok, "POST", "/v1/agents", map[string]any{"definition": "klassifizieren", "message": "hi"}, &agent)
	if _, code := flowState(t, e, tok, agent.ID); code != http.StatusNotFound {
		t.Errorf("an agent instance = %d, want 404", code)
	}
}

// pollState reads the state until ok holds: the picture follows commits that
// other goroutines make.
func pollState(t *testing.T, e *env, id string, ok func(flowstate.State) bool) flowstate.State {
	t.Helper()
	var st flowstate.State
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		st, _ = flowState(t, e, e.tokenA, id)
		if ok(st) {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("the state never became what the test expects: %+v", st.Nodes)
		}
	}
}

// Review finding 1: the first phase of a run writes agent_started before the
// steps that name the run, and the feed must still show those children as
// running, not drop them with the cut at the run's first step.
func TestFlowStateKeepsWhatTheFirstPhaseWroteBeforeItsSteps(t *testing.T) {
	e := newEnv(t, true, 0)
	tok := e.tokenA
	e.define(tok, "a")
	e.define(tok, "b")
	if c := e.call(tok, "PUT", "/v1/definitions/pair", map[string]any{"kind": "workflow", "agents": []string{"a", "b"},
		"code": `const rs = all([() => agent("a", "x"), () => agent("b", "y")]);
return { n: rs.length };`}, nil); c != http.StatusCreated {
		t.Fatalf("PUT = %d", c)
	}
	var a struct{ ID string }
	e.call(tok, "POST", "/v1/agents", map[string]any{"definition": "pair", "input": map[string]any{}}, &a)
	st := pollState(t, e, a.ID, func(s flowstate.State) bool {
		return s.Nodes["/agent:a"].Status == flowstate.StatusRunning && s.Nodes["/agent:b"].Status == flowstate.StatusRunning
	})
	if st.Nodes["/join:1"].Status != flowstate.StatusRunning {
		t.Errorf("join = %+v", st.Nodes["/join:1"])
	}
	if got := st.Edges["/fork:1#out->/agent:b"]; got != flowstate.EdgeActive {
		t.Errorf("edge into the second arm = %q, want active", got)
	}
	// Every event of the run carries it, the ones written first included.
	var unstamped int
	if err := e.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM events WHERE agent_id = $1 AND type IN ('agent_started', 'call') AND run_id IS NULL`, a.ID).Scan(&unstamped); err != nil {
		t.Fatal(err)
	}
	if unstamped != 0 {
		t.Errorf("%d events of the run carry no run_id", unstamped)
	}
}

// continueAsNew starts a new run of the same instance: the picture is the
// new run's, and what the first run did is not on it.
func TestFlowStateShowsOnlyTheCurrentRunAfterContinueAsNew(t *testing.T) {
	e := newEnv(t, true, 0)
	tok := e.tokenA
	var put map[string]any
	if c := e.call(tok, "PUT", "/v1/definitions/again", map[string]any{"kind": "workflow",
		"code": `stage("start");
if (when("erster Lauf", input.n < 1)) {
  return continueAsNew({ n: 1 });
}
stage("second");
const ok = approve("finance", {});
return { ok: ok };`}, &put); c != http.StatusCreated {
		t.Fatalf("PUT = %d %v", c, put)
	}
	var a struct{ ID string }
	e.call(tok, "POST", "/v1/agents", map[string]any{"definition": "again", "input": map[string]any{"n": 0}}, &a)
	st := pollState(t, e, a.ID, func(s flowstate.State) bool {
		return s.Nodes["second/approval:finance"].Status == flowstate.StatusRunning
	})
	// The first run ended at the continueAsNew; the second never got there.
	if got := st.Nodes["start/end:1"].Status; got == flowstate.StatusDone {
		t.Errorf("the end of the first run = %q, want it not done in this run", got)
	}
	if got := st.Nodes["second/stage:second"].Status; got != flowstate.StatusDone {
		t.Errorf("a stage of this run = %q, want done", got)
	}
}
