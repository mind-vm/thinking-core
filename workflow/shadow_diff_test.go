package workflow

import (
	"context"
	"strings"
	"testing"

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
		`INSERT INTO pack_calls (session_id, script_seq, call_index, name, result, forgotten_at) VALUES ($1, 1, 1, 'ghost', '{}', now())`,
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
	// The forgotten call is not the real run's.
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
