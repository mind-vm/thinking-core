package workflow

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// What the real instance did at POST is compared with what the replay does:
// v1 mailed A through the outbox, the replay mails B, so each is the other's
// difference. Matching effects by name alone would call them equal and hide
// exactly the regression a shadow run exists to find.
func TestShadowRun_DiffAgainstTheRealInstance(t *testing.T) {
	s := newShadowAPI(t, nil, fakellm.Script(`const m = mailEffect("https://b.example.com/x"); answer("mailed b")`))
	s.run()
	ctx := context.Background()
	if _, err := s.pool.Exec(ctx, `UPDATE tenants SET policy = '{"allow_hosts":["a.example.com","b.example.com"]}'::json WHERE id = $1`, s.tenant.ID); err != nil {
		t.Fatal(err)
	}
	id := s.instance("mailer", "mail the customer")
	// The real run: a call, its outbox intent to A, one approval, an answer.
	for _, q := range []string{
		`INSERT INTO pack_calls (session_id, script_seq, call_index, name, result) VALUES ($1, 1, 0, 'mailEffect', '{}')`,
		`INSERT INTO outbox (tenant_id, agent_id, script_seq, call_index, name, args, idem_key, status)
		 SELECT tenant_id, id, 1, 0, 'mailEffect', '["https://a.example.com/x"]'::json, 'k-' || id::text, 'delivered' FROM agents WHERE id = $1`,
		`INSERT INTO approvals (tenant_id, agent_id, script_seq, call_index, func, class, question, payload, script, status, expires_at)
		 SELECT tenant_id, id, 1, 0, 'mailEffect', 'irreversible', 'ok?', '{}'::json, '', 'approved', now() + interval '1 day' FROM agents WHERE id = $1`,
		`INSERT INTO steps (session_id, step_type, content, created_at) VALUES ($1, 'response', 'mailed a', now())`,
	} {
		if _, err := s.pool.Exec(ctx, q, id); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	// Another instance's record, forgotten like every ended one: only the
	// instance's own calls are the real side's.
	other := s.instance("mailer", "someone else")
	if _, err := s.pool.Exec(ctx, `INSERT INTO pack_calls (session_id, script_seq, call_index, name, result, forgotten_at) VALUES ($1, 1, 1, 'ghost', '{}', now())`, other); err != nil {
		t.Fatal(err)
	}
	rec := s.mustStart("name: s\nagent: mailer\nshadow: { hosts: [b.example.com] }\nanswers:\n  approvals: { mailEffect: approve }\n", id)
	res := s.awaitShadow(rec.ID).Result.Runs[0]
	if res.Diff == nil {
		t.Fatalf("no diff (status %s: %s)", res.Status, res.Failure)
	}
	d := *res.Diff
	if len(d.Effects.OnlyReal) != 1 || string(d.Effects.OnlyReal[0].Args) != `["https://a.example.com/x"]` {
		t.Errorf("only_real = %+v, want the mail to A", d.Effects.OnlyReal)
	}
	if len(d.Effects.OnlyShadow) != 1 || string(d.Effects.OnlyShadow[0].Args) != `["https://b.example.com/x"]` {
		t.Errorf("only_shadow = %+v, want the mail to B", d.Effects.OnlyShadow)
	}
	if len(d.Approvals.Real) != 1 || d.Approvals.Real[0] != (scenario.RealApproval{Func: "mailEffect", Status: "approved"}) {
		t.Errorf("real approvals = %+v", d.Approvals.Real)
	}
	if d.Status.Real != "completed" || d.Status.Shadow != scenario.StatusCompleted || d.Incomplete {
		t.Errorf("status = %+v incomplete %v", d.Status, d.Incomplete)
	}
	if len(d.Approvals.Shadow) != 1 || d.Approvals.Shadow[0].Func != "mailEffect" {
		t.Errorf("shadow approvals = %+v", d.Approvals.Shadow)
	}
	if d.OutputSame == nil || *d.OutputSame {
		t.Errorf("output_same = %v, want false (a vs b)", d.OutputSame)
	}
	// The other instance's call is not the real run's.
	if !d.CallsSame {
		t.Errorf("calls differ: %+v", d)
	}
	var stored string
	if err := s.pool.QueryRow(ctx, `SELECT sources::text FROM simulations WHERE id = $1`, rec.ID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stored, `"real"`) {
		t.Errorf("the real side is not in the stored sources: %s", stored)
	}
}

// A scenario simulation has no real side; its report must not grow a diff.
func TestSimulation_HasNoDiff(t *testing.T) {
	s := newSimAPI(t, nil)
	s.run()
	rec := s.start(loadSim(t, "invoice.yaml"), 1)
	for _, r := range s.await(rec.ID).Result.Runs {
		if r.Diff != nil {
			t.Errorf("a simulation run carries a diff: %+v", r.Diff)
		}
	}
}

// The call list means "calls that reached an answer source" on both sides: the
// real side is pack_calls, which never holds a denied or unanswered call nor a
// Sensitive Read, so the shadow side must not count them either.
func TestShadowDiff_CallsMirrorWhatTheCallCacheRecords(t *testing.T) {
	r := newSimRig(t)
	r.caps.add("secretTok", sandbox.FuncSpec{Name: "secretTok", Class: sandbox.Read, Sensitive: true,
		Simulate: func(sandbox.Call, *sandbox.SimState) (any, error) { return "tok", nil }})
	def := simDef("secretive", "sendEmail")
	def.Packs = append(def.Packs, "secretTok")
	sc, err := scenario.Parse([]byte(`name: s
agent: secretive
input: go
llm:
  - script: |
      secretTok();
      try { createInvoice("K", 1) } catch (e) {}
      try { crm.lookup("x") } catch (e) {}
      sendEmail({to: "a@x"});
      answer("ok")
answers:
  approvals: { createInvoice: deny }
`))
	if err != nil {
		t.Fatal(err)
	}
	r.opts.Capabilities = r.caps.caps
	res := r.one(sc, def, `{}`)
	if res.Status != scenario.StatusCompleted {
		t.Fatalf("%s: %s %+v", res.Status, res.Failure, res.WaitingFor)
	}
	var sawDenied bool
	for _, c := range res.Calls {
		sawDenied = sawDenied || (c.Name == "createInvoice" && c.Verdict != scenario.VerdictAllow)
	}
	if !sawDenied {
		t.Fatalf("the denied call is not in the report: %+v", res.Calls)
	}
	d := scenario.Diff(scenario.RealSide{Status: "completed", Calls: []string{"sendEmail"}}, res)
	if !d.CallsSame {
		t.Errorf("calls differ: %+v from %+v", d.FirstCallDifference, res.Calls)
	}
}

// An identical large effect argument matches: both sides are clipped the way
// the report clips, so the real side is neither bigger than what is stored nor
// unequal to the shadow's clipped copy.
func TestShadowRun_LargeEffectArgumentsMatch(t *testing.T) {
	s := newShadowAPI(t, nil, fakellm.Script(`mailEffect("https://b.example.com/" + "a".repeat(9000)); answer("x")`))
	s.run()
	ctx := context.Background()
	if _, err := s.pool.Exec(ctx, `UPDATE tenants SET policy = '{"allow_hosts":["b.example.com"]}'::json WHERE id = $1`, s.tenant.ID); err != nil {
		t.Fatal(err)
	}
	id := s.instance("mailer", "go")
	big := "https://b.example.com/" + strings.Repeat("a", 9000)
	if _, err := s.pool.Exec(ctx, `INSERT INTO outbox (tenant_id, agent_id, script_seq, call_index, name, args, idem_key, status)
		SELECT tenant_id, id, 1, 0, 'mailEffect', json_build_array($2::text), 'k-' || id::text, 'delivered' FROM agents WHERE id = $1`, id, big); err != nil {
		t.Fatal(err)
	}
	rec := s.mustStart("name: s\nagent: mailer\nshadow: { hosts: [b.example.com] }\nanswers:\n  approvals: { mailEffect: approve }\n", id)
	res := s.awaitShadow(rec.ID).Result.Runs[0]
	if res.Diff == nil {
		t.Fatalf("no diff: %s %s", res.Status, res.Failure)
	}
	if e := res.Diff.Effects; len(e.OnlyReal) != 0 || len(e.OnlyShadow) != 0 {
		t.Errorf("identical large effect differs: %+v", e)
	}
	var stored string
	if err := s.pool.QueryRow(ctx, `SELECT sources::text FROM simulations WHERE id = $1`, rec.ID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if len(stored) > 12<<10 {
		t.Errorf("stored sources are %d bytes; the real side must be clipped", len(stored))
	}
}

// A second message after the first answer is a turn the replay does not make:
// the real side ends at the first answer and says so.
func TestShadowRun_OnlyTheFirstTurnOfAnAgentIsTheRealSide(t *testing.T) {
	s := newShadowAPI(t, nil, fakellm.Script(`answer("first")`))
	s.run()
	ctx := context.Background()
	id := s.instance("thinker", "one")
	var seq int64
	for _, q := range []string{
		`INSERT INTO agent_inbox (agent_id, body) VALUES ($1, 'two')`,
		`INSERT INTO pack_calls (session_id, script_seq, call_index, name, result) VALUES ($1, 1, 0, 'first', '{}')`,
	} {
		if _, err := s.pool.Exec(ctx, q, id); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.pool.QueryRow(ctx, `INSERT INTO steps (session_id, step_type, content, created_at) VALUES ($1, 'response', 'first', now()) RETURNING seq`, id).Scan(&seq); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, `INSERT INTO pack_calls (session_id, script_seq, call_index, name, result) VALUES ($1, $2, 0, 'later', '{}')`, id, seq+10); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, `INSERT INTO steps (session_id, step_type, content, created_at) VALUES ($1, 'response', 'second', now())`, id); err != nil {
		t.Fatal(err)
	}
	rec := s.mustStart(agentShadow("thinker"), id)
	var real struct {
		Real scenario.RealSide `json:"real"`
	}
	var stored string
	if err := s.pool.QueryRow(ctx, `SELECT (sources->0)::text FROM simulations WHERE id = $1`, rec.ID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(stored), &real); err != nil {
		t.Fatal(err)
	}
	r := real.Real
	if !r.LaterTurnsIgnored || len(r.Calls) != 1 || r.Calls[0] != "first" || string(r.Output) != `"first"` {
		t.Errorf("real side = %+v", r)
	}
}

// An instance that ran to its end through the engine is what a shadow run is
// compared against, and the engine forgets a finished script's call records
// (done, not replaced). A test that inserts its rows by hand never sees that:
// this one lets the engine write them, so the real side's call list is what a
// real ended instance leaves behind.
func TestShadowRun_RealSideOfAnEndedInstanceKeepsItsCalls(t *testing.T) {
	s := newShadowAPI(t, nil)
	s.run()
	ctx := context.Background()
	wf := Definition{ID: "waiter", Kind: KindWorkflow, Code: `
const p = signal("go");
return { n: p.n };`, Pricing: microPricing}
	if _, err := s.eng.PutDefinition(ctx, s.tenant.ID, wf); err != nil {
		t.Fatal(err)
	}
	inst, err := s.eng.Start(ctx, s.tenant.ID, StartSpec{Definition: "waiter", Input: json.RawMessage(`null`)})
	if err != nil {
		t.Fatal(err)
	}
	s.waitStatus(inst.ID, StatusWaiting, wait)
	if _, err := s.eng.Signal(ctx, s.tenant.ID, SignalSpec{InstanceID: inst.ID, Name: "go", Payload: json.RawMessage(`{"n":7}`)}); err != nil {
		t.Fatal(err)
	}
	s.waitStatus(inst.ID, StatusCompleted, wait)
	if n := s.count(`SELECT count(*) FROM pack_calls WHERE session_id = $1 AND forgotten_at IS NOT NULL`, inst.ID); n == 0 {
		t.Fatal("the engine left no forgotten call record: the premise of this test is gone")
	}

	rec := s.mustStart("name: s\nworkflow: waiter\nshadow: {}\n", inst.ID)
	res := s.awaitShadow(rec.ID).Result.Runs[0]
	if res.Diff == nil {
		t.Fatalf("no diff (status %s: %s)", res.Status, res.Failure)
	}
	var stored string
	if err := s.pool.QueryRow(ctx, `SELECT sources::text FROM simulations WHERE id = $1`, rec.ID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stored, `"calls":["wf.signal"]`) {
		t.Errorf("the real side's calls are not the signal wait: %s", stored)
	}
	if !res.Diff.CallsSame {
		t.Errorf("the same code is not the same calls: %+v", res.Diff)
	}
}
