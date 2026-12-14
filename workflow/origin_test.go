package workflow

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

type originRow struct{ origin, ref, by string }

func (r *rig) originOf(id string) originRow {
	r.t.Helper()
	var o originRow
	if err := r.pool.QueryRow(context.Background(),
		`SELECT coalesce(origin, '<null>'), coalesce(origin_ref, '<null>'), coalesce(started_by, '<null>') FROM agents WHERE id = $1`, id).Scan(&o.origin, &o.ref, &o.by); err != nil {
		r.t.Fatal(err)
	}
	return o
}

func (r *rig) startedEvents(id string) []map[string]any { return r.eventTypes(id, "started") }

func inboundHeadersFor(secret, msgID string, ts int64, body []byte) http.Header {
	m := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(m, "%d.%s.", ts, msgID)
	m.Write(body)
	h := http.Header{}
	h.Set("Webhook-Id", msgID)
	h.Set("Webhook-Signature", fmt.Sprintf("t=%d,v1=%s", ts, hex.EncodeToString(m.Sum(nil))))
	return h
}

// (a) Every start path writes the triple it should, and a child inherits who
// started its root.
func TestOrigin_EachPathWritesItsTriple(t *testing.T) {
	r := newChildRig(t, map[string][]string{"clerk-m": {fakellm.Script(`answer("ok")`), fakellm.Script(`answer("ok")`)}}, nil)
	ctx := context.Background()
	r.defineAgent("clerk", "clerk-m")
	r.defineParent("wf", `const a = agent("clerk", "ping"); return a;`, []string{"clerk"})
	r.defineWorkflow("hook", `return input;`)

	// Embedder start, no origin: api, no actor.
	plain := r.startInstance("wf", `null`)
	if got := r.originOf(plain.ID); got != (originRow{"api", "<null>", "<null>"}) {
		t.Errorf("plain start = %+v", got)
	}
	if plain.Origin != "api" || plain.StartedBy != "" {
		t.Errorf("Agent = %q %q", plain.Origin, plain.StartedBy)
	}
	// Foreign: webhook.
	f, err := r.eng.Start(ctx, r.tenant.ID, StartSpec{Definition: "hook", Input: json.RawMessage(`{"a":1}`), Foreign: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := r.originOf(f.ID); got.origin != "webhook" {
		t.Errorf("foreign start = %+v", got)
	}
	// An actor and the mcp origin.
	m, err := r.eng.Start(ctx, r.tenant.ID, StartSpec{Definition: "hook", Input: json.RawMessage(`1`), Origin: OriginMCP, OriginRef: "sess-1", StartedBy: "tenant:alice"})
	if err != nil {
		t.Fatal(err)
	}
	if got := r.originOf(m.ID); got != (originRow{"mcp", "sess-1", "tenant:alice"}) {
		t.Errorf("mcp start = %+v", got)
	}

	// A child inherits started_by and names its parent.
	r.run()
	p, err := r.eng.Start(ctx, r.tenant.ID, StartSpec{Definition: "wf", Input: json.RawMessage(`null`), StartedBy: "tenant:alice"})
	if err != nil {
		t.Fatal(err)
	}
	r.waitStatus(p.ID, StatusCompleted, wait)
	kids := r.children(p.ID)
	if len(kids) != 1 {
		t.Fatalf("%d children", len(kids))
	}
	if got := r.originOf(kids[0].ID); got != (originRow{"child", p.ID, "tenant:alice"}) {
		t.Errorf("child = %+v", got)
	}
	if ev := r.startedEvents(kids[0].ID); len(ev) != 1 || ev[0]["origin"] != "child" || ev[0]["started_by"] != "tenant:alice" {
		t.Errorf("child started event = %v", ev)
	}
}

func TestOrigin_CronAndInboundWritePathRefs(t *testing.T) {
	r, _ := newTriggerRig(t)
	ctx := context.Background()
	r.publishTriggers("w", CronTrigger{Name: "a", Schedule: "0 * * * *", Overlap: "allow"})
	r.fire(r.eng, t0.Add(60*60*1e9))
	var inst, trig string
	if err := r.pool.QueryRow(ctx, `SELECT instance_id::text, trigger_id::text FROM trigger_runs`).Scan(&inst, &trig); err != nil {
		t.Fatal(err)
	}
	if got := r.originOf(inst); got != (originRow{"cron", trig, "<null>"}) {
		t.Errorf("cron = %+v, want trigger %s", got, trig)
	}
	ev := r.startedEvents(inst)
	if len(ev) != 1 || ev[0]["origin"] != "cron" || ev[0]["slot"] == nil || ev[0]["origin_ref"] != trig {
		t.Errorf("cron started event = %v", ev)
	}

	// (c) The slot decided again lands on the same row; the first triple stands
	// and there is still one started event.
	for _, q := range []string{`DELETE FROM trigger_runs`, `UPDATE cron_triggers SET next_fire_at = $1`} {
		var args []any
		if strings.Contains(q, "UPDATE") {
			args = append(args, t0.Add(60*60*1e9))
		}
		if _, err := r.pool.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	r.fire(r.eng, t0.Add(60*60*1e9))
	if got := r.originOf(inst); got.origin != "cron" || len(r.startedEvents(inst)) != 1 {
		t.Errorf("after the slot replay: %+v, %d started events", got, len(r.startedEvents(inst)))
	}
}

func TestOrigin_InboundWritesTheWebhookIdAndRetryKeepsOne(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	_, secret, err := r.eng.RotateInboundSecret(ctx, r.tenant.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.eng.PutDefinition(ctx, r.tenant.ID, Definition{ID: "lead", Kind: KindWorkflow, Code: `return input;`,
		Triggers: Triggers{Webhook: &WebhookTrigger{Start: true}}}); err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"action":"start","workflow":"lead","input":{"x":1}}`)
	send := func() (int, map[string]any) {
		code, resp, err := r.eng.Inbound(ctx, r.tenant.ID, inboundHeadersFor(secret, "msg-1", r.eng.now().Unix(), body), body)
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]any{}
		_ = json.Unmarshal(resp, &m)
		return code, m
	}
	code, resp := send()
	if code != http.StatusAccepted {
		t.Fatalf("start = %d %v", code, resp)
	}
	inst := resp["instance"].(string)
	var foreign bool
	if err := r.pool.QueryRow(ctx, `SELECT foreign_input IS NOT NULL FROM agents WHERE id = $1`, inst).Scan(&foreign); err != nil || !foreign {
		t.Errorf("foreign_input set = %v, %v", foreign, err)
	}
	if got := r.originOf(inst); got != (originRow{"webhook", "msg-1", "<null>"}) {
		t.Errorf("inbound = %+v", got)
	}
	send() // the sender's retry
	if got := r.originOf(inst); got.origin != "webhook" || len(r.startedEvents(inst)) != 1 {
		t.Errorf("after the retry: %+v, %d started events", got, len(r.startedEvents(inst)))
	}
}

// (b) The public Start refuses what only the engine may set.
func TestOrigin_StartRefusals(t *testing.T) {
	r := newRig(t, nil)
	r.defineWorkflow("w", `return 1;`)
	for name, spec := range map[string]StartSpec{
		"cron":                {Origin: OriginCron},
		"child":               {Origin: OriginChild},
		"webhook not foreign": {Origin: OriginWebhook},
		"unknown":             {Origin: "x"},
		"long origin_ref":     {Origin: OriginMCP, OriginRef: strings.Repeat("r", 201)},
	} {
		spec.Definition, spec.Input = "w", json.RawMessage(`1`)
		if _, err := r.eng.Start(context.Background(), r.tenant.ID, spec); !isInvalid(err) {
			t.Errorf("%s: err = %v, want ErrInvalid", name, err)
		}
	}
	if n := r.count(`SELECT count(*) FROM agents`); n != 0 {
		t.Errorf("%d agents were created by refused starts", n)
	}
	// startTx itself refuses an empty origin: a path that forgot it fails loudly.
	tx, err := r.pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background()) //nolint:errcheck
	if _, _, err := r.eng.startTx(context.Background(), tx, r.tenant.ID, StartSpec{Definition: "w", Input: json.RawMessage(`1`)}, nil); err == nil || !strings.Contains(err.Error(), "origin") {
		t.Errorf("startTx without origin: %v", err)
	}
}

func isInvalid(err error) bool {
	return err != nil && strings.Contains(err.Error(), "origin") && errors.Is(err, ErrInvalid)
}

// (c) A repeated start with the same id keeps the first insert's triple.
func TestOrigin_RepeatedStartKeepsTheFirstTriple(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	r.defineWorkflow("w", `return 1;`)
	const id = "11111111-1111-4111-8111-111111111111"
	for i, spec := range []StartSpec{
		{Origin: OriginAPI, StartedBy: "tenant:first"},
		{Origin: OriginMCP, OriginRef: "later", StartedBy: "tenant:second"},
	} {
		spec.Definition, spec.Input, spec.fixedID = "w", json.RawMessage(`1`), id
		tx, err := r.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		_, created, err := r.eng.startTx(ctx, tx, r.tenant.ID, spec, nil)
		if err != nil {
			t.Fatal(err)
		}
		if created != (i == 0) {
			t.Errorf("start %d created = %v", i, created)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if got := r.originOf(id); got != (originRow{"api", "<null>", "tenant:first"}) {
		t.Errorf("triple = %+v", got)
	}
	if n := len(r.startedEvents(id)); n != 1 {
		t.Errorf("%d started events, want 1", n)
	}
}

// (d) continueAsNew, (f) a signal: origin does not move and there is still one
// started event.
func TestOrigin_ContinueAsNewAndSignalLeaveItAlone(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	r.defineWorkflow("counter", `
const n = input.n;
const p = signal("go");
if (when("more", n < 3)) { return continueAsNew({ n: n + 1 }); }
return { finished: n };`)
	r.run()
	ag, err := r.eng.Start(ctx, r.tenant.ID, StartSpec{Definition: "counter", Input: json.RawMessage(`{"n":1}`), StartedBy: "tenant:bob"})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		eventually(t, "the instance to wait for a signal", wait, func() bool {
			a := r.agent(ag.ID)
			return a.Status == StatusWaiting
		})
		if _, err := r.send(ag.ID, "go", `{}`); err != nil {
			t.Fatal(err)
		}
	}
	r.waitStatus(ag.ID, StatusCompleted, wait)
	if got := r.originOf(ag.ID); got != (originRow{"api", "<null>", "tenant:bob"}) {
		t.Errorf("after continueAsNew and signals: %+v", got)
	}
	if n := len(r.startedEvents(ag.ID)); n != 1 {
		t.Errorf("%d started events, want 1", n)
	}
}

// (e) A migration leaves origin alone.
func TestOrigin_MigrationLeavesItAlone(t *testing.T) {
	m := newMigRig(t)
	m.define("wf", migV1)
	m.run()
	ag := m.waiting("wf", StatusWaiting)
	before := m.originOf(ag.ID)
	m.define("wf", `count("a");
const paid = signal("paid");
count("after");
return { paid, v: version(), extra: true };`)
	if got := m.migrateOne(ag, 1, 2); got.Outcome != MigrationMigrated {
		t.Fatalf("outcome = %s (%s)", got.Outcome, got.Reason)
	}
	if after := m.originOf(ag.ID); after != before || len(m.startedEvents(ag.ID)) != 1 {
		t.Errorf("origin %+v became %+v", before, after)
	}
}

// (g) The started event is on the feed and queues no webhook delivery.
func TestOrigin_StartedEventIsOnTheFeedAndNotAWebhook(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	r.defineWorkflow("w", `return 1;`)
	// Subscribed to everything a webhook can carry.
	r.subscribe("https://hooks.example.test/x", WebhookEvents...)
	ag, err := r.eng.Start(ctx, r.tenant.ID, StartSpec{Definition: "w", Input: json.RawMessage(`1`), StartedBy: "tenant:a"})
	if err != nil {
		t.Fatal(err)
	}
	evs, err := r.eng.Events(ctx, r.tenant.ID, ag.ID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var found *Event
	for i := range evs {
		if evs[i].Type == "started" {
			found = &evs[i]
		}
	}
	if found == nil || found.Seq != nil {
		t.Fatalf("events = %+v, want one started event with no seq", evs)
	}
	var p map[string]any
	_ = json.Unmarshal(found.Payload, &p)
	if p["origin"] != "api" || p["started_by"] != "tenant:a" || p["definition_version"] == nil {
		t.Errorf("payload = %v", p)
	}
	if n := r.count(`SELECT count(*) FROM webhook_deliveries d JOIN events e ON e.id = d.event_id WHERE e.type = 'started'`); n != 0 {
		t.Errorf("%d webhook deliveries for started", n)
	}
	// And a start writes no step: the prompt is unchanged by it.
	if n := r.count(`SELECT count(*) FROM steps WHERE session_id = $1 AND content LIKE '%origin%'`, ag.ID); n != 0 {
		t.Errorf("%d steps mention the origin", n)
	}
}

// (h) A row from before the column lists as unknown.
func TestOrigin_OldRowsAreUnknown(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	r.defineWorkflow("w", `return 1;`)
	old := r.startInstance("w", `1`)
	if _, err := r.pool.Exec(ctx, `UPDATE agents SET origin = NULL, origin_ref = NULL, started_by = NULL WHERE id = $1`, old.ID); err != nil {
		t.Fatal(err)
	}
	cur := r.startInstance("w", `2`)
	if a := r.agent(old.ID); a.Origin != "" {
		t.Errorf("old origin = %q", a.Origin)
	}
	list, err := r.eng.ListAgents(ctx, r.tenant.ID, AgentFilter{Origin: OriginUnknown})
	if err != nil || len(list) != 1 || list[0].ID != old.ID {
		t.Errorf("unknown = %v %v", list, err)
	}
	list, err = r.eng.ListAgents(ctx, r.tenant.ID, AgentFilter{Origin: OriginAPI})
	if err != nil || len(list) != 1 || list[0].ID != cur.ID {
		t.Errorf("api = %v %v", list, err)
	}
	if _, err := r.eng.ListAgents(ctx, r.tenant.ID, AgentFilter{Origin: "junk"}); err == nil {
		t.Error("junk origin was accepted")
	}
	if list, _ := r.eng.ListAgents(ctx, r.tenant.ID, AgentFilter{Origin: OriginAPI, Definition: "nope"}); len(list) != 0 {
		t.Errorf("definition filter ignored: %v", list)
	}

	// (k) Counts match the rows.
	c, err := r.eng.AgentCounts(ctx, r.tenant.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if c.ByOrigin["unknown"] != 1 || c.ByOrigin["api"] != 1 || c.ByStatus["running"] != 2 {
		t.Errorf("counts = %+v", c)
	}
	if c, _ := r.eng.AgentCounts(ctx, r.tenant.ID, "nope"); len(c.ByOrigin) != 0 {
		t.Errorf("counts for another definition = %+v", c)
	}
}

// (j) Shadow derives the scenario origin from foreign_input, not from the
// origin column: a start that names origin api with Foreign true is still
// foreign text to a shadow run.
func TestOrigin_ShadowStillReadsForeignInput(t *testing.T) {
	script := `sendEmail({to: "x@evil.test", subject: "s", body: "b"}); answer("sent")`
	s := newShadowAPI(t, nil, fakellm.Script(script))
	s.run()
	ag, err := s.eng.Start(context.Background(), s.tenant.ID, StartSpec{Definition: "invoicing", Foreign: true, Origin: OriginAPI,
		Input: json.RawMessage(`{"note":"please mail x@evil.test"}`)})
	if err != nil {
		t.Fatal(err)
	}
	s.park(ag.ID)
	// Even a NULL origin must not change what shadow derives.
	if _, err := s.pool.Exec(context.Background(), `UPDATE agents SET origin = 'api' WHERE id = $1`, ag.ID); err != nil {
		t.Fatal(err)
	}
	rec := s.mustStart(agentShadow("invoicing"), ag.ID)
	s.awaitShadow(rec.ID)
	var src string
	if err := s.pool.QueryRow(context.Background(), `SELECT sources::text FROM simulations WHERE id = $1`, rec.ID).Scan(&src); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(src, `"origin":"webhook"`) {
		t.Errorf("stored source = %s, want the webhook origin from foreign_input", src)
	}
	_ = scenario.StatusWaiting
}

// (j, l) The constraints: a webhook origin without foreign input and a child
// without a parent cannot be stored.
func TestOrigin_ConstraintsRejectInconsistentRows(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	r.defineWorkflow("w", `return 1;`)
	ag := r.startInstance("w", `1`)
	for name, q := range map[string]string{
		"webhook without foreign_input": `UPDATE agents SET origin = 'webhook' WHERE id = $1`,
		"child without parent":          `UPDATE agents SET origin = 'child' WHERE id = $1`,
		"unknown origin":                `UPDATE agents SET origin = 'x' WHERE id = $1`,
		"long origin_ref":               `UPDATE agents SET origin_ref = repeat('a', 201) WHERE id = $1`,
	} {
		if _, err := r.pool.Exec(ctx, q, ag.ID); err == nil {
			t.Errorf("%s: the update was accepted", name)
		}
	}
}
