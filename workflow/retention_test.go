package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
)

// marker stands in everything a run is about.
const marker = "MARKERada"

// fullContents puts the marker everywhere a run can put contents.
const fullContents = `
correlate("k-" + input.who);
const m = signal("mail");
stage("read");
const c = count(m.text);
let e1 = ""; try { boom(m.text); } catch (e) { e1 = e.message; }
const a = agent("clerk", m.text);
const who = ask({ type: "text", message: "who is " + m.text });
const r = review("sales", { to: m.text, body: "x" }, { edit: ["body"] });
const ok = approve("sales", { about: m.text });
notify(r.data.body);
return { a, who, body: r.data.body, e1 };`

type eraseRig struct {
	*waitRig
	rec *recorder
}

func newEraseRig(t *testing.T) *eraseRig {
	w := &waitRig{}
	rec := &recorder{}
	count, _ := fakellm.CountingPack("count", sandbox.Read)
	boom := agentloop.Capability{Name: "boom", Build: func(agentloop.BuildContext) ([]sandbox.Pack, error) {
		return []sandbox.Pack{{Name: "boom", Prompt: "declare function boom(x: string): void;", Funcs: []sandbox.FuncSpec{{
			Name: "boom", Class: sandbox.Read, Handler: func(c sandbox.Call) (any, error) { return nil, fmt.Errorf("no customer %s", c.String(0)) }}}}}, nil
	}}
	w.rig = newRig(t, func(o *Options) {
		o.Now = func() time.Time { return time.Now().Add(time.Duration(w.skip.Load())) }
		o.Capabilities = map[string]agentloop.Capability{"count": count, "boom": boom}
		o.Effects = map[string]Effect{"notify": notifyEffect(rec)}
		o.EffectBackoff = func(int) time.Duration { return 20 * time.Millisecond }
	}, fakellm.Script(`answer("`+marker+` is known")`), fakellm.Script(`answer("`+marker+` is known")`))
	w.defineAgent("clerk", "m")
	if _, err := w.eng.PutDefinition(context.Background(), w.tenant.ID, Definition{ID: "full", Kind: KindWorkflow, Code: fullContents,
		Agents: map[string]int{"clerk": 0}, Packs: []string{"count", "boom", "notify"}, AllowIrreversible: []string{"notify"}}); err != nil {
		t.Fatal(err)
	}
	return &eraseRig{w, rec}
}

// full runs an instance through all of it to its end.
func (r *eraseRig) full() Agent {
	r.t.Helper()
	ctx := context.Background()
	ag := r.startInstance("full", `{"who":"`+marker+`"}`)
	r.mustSend(ag.ID, "mail", `{"text":"`+marker+`"}`)
	var in Input
	eventually(r.t, "the question", wait, func() bool {
		list, err := r.eng.Inputs(ctx, r.tenant.ID, "pending")
		if err == nil && len(list) == 1 {
			in = list[0]
		}
		return in.ID != ""
	})
	if err := r.eng.Answer(ctx, r.tenant.ID, in.ID, json.RawMessage(`"`+marker+`"`), Actor{Name: "sam"}); err != nil {
		r.t.Fatal(err)
	}
	for _, d := range []Decision{
		{Approve: true, Reason: "I know " + marker, Actor: salesperson, Edits: edits(`{"body":"dear ` + marker + `"}`)},
		{Approve: true, Reason: marker, Actor: salesperson},
	} {
		if err := r.eng.Decide(ctx, r.tenant.ID, r.waitApproval("pending").ID, d); err != nil {
			r.t.Fatal(err)
		}
	}
	return r.waitStatus(ag.ID, StatusCompleted, wait)
}

// holding lists the tables a text is still found in, over the whole database:
// a list of places to look would miss the one nobody thought of.
func (r *rig) holding(text string) []string {
	r.t.Helper()
	ctx := context.Background()
	rows, err := r.pool.Query(ctx, `SELECT table_name FROM information_schema.tables WHERE table_schema = current_schema() AND table_type = 'BASE TABLE' ORDER BY 1`)
	if err != nil {
		r.t.Fatal(err)
	}
	tables, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		r.t.Fatal(err)
	}
	out := []string{}
	for _, tbl := range tables {
		if r.count(`SELECT count(*) FROM `+pgx.Identifier{tbl}.Sanitize()+` x WHERE x::text LIKE '%' || $1 || '%'`, text) > 0 {
			out = append(out, tbl)
		}
	}
	return out
}

func (r *eraseRig) erase(id string) error {
	return r.eng.EraseContent(context.Background(), r.tenant.ID, id, theApp)
}

func TestErase_NothingOfTheContentsIsLeft(t *testing.T) {
	r := newEraseRig(t)
	ctx := context.Background()
	r.run()
	ag := r.full()
	r.waitOutbox(ag.ID, EffectDelivered)
	before := r.holding(marker)
	for _, tbl := range []string{"steps", "pack_calls", "agents", "agent_inbox", "events", "approvals", "inputs", "signals", "outbox"} {
		if !slices.Contains(before, tbl) {
			t.Errorf("the run put nothing into %s, so this test does not show that it is erased", tbl)
		}
	}
	other := r.startInstance("full", `{"who":"someone-else"}`)
	if err := r.erase(ag.ID); err != nil {
		t.Fatal(err)
	}
	if left := r.holding(marker); len(left) != 0 {
		t.Errorf("still in %v", left)
	}
	if left := r.holding("someone-else"); len(left) == 0 {
		t.Error("another instance was erased as well")
	}

	// What stays: that it ran, how it ended, who decided what.
	got := r.agent(ag.ID)
	if got.ErasedAt == nil || got.Status != StatusCompleted || got.Output != nil || got.CorrelationKey != "" || got.DefinitionID != "full" {
		t.Errorf("the instance = %+v", got)
	}
	list, err := r.eng.Approvals(ctx, r.tenant.ID, "approved")
	if err != nil || len(list) != 2 {
		t.Fatalf("approvals = %v, %v", list, err)
	}
	if a := list[0]; a.DecidedBy != "sam" || a.Role != "sales" || a.DecidedAt == nil || !sameJSON(string(a.Edits), `{"body":null}`) || !strings.Contains(string(a.Payload), `"sha256"`) {
		t.Errorf("the decision = %+v payload %s edits %s", a, a.Payload, a.Edits)
	}
	if ef := r.effect(ag.ID); ef.Status != EffectDelivered || ef.Name != "notify" || string(ef.Args) != "[]" {
		t.Errorf("the delivery = %+v", ef)
	}
	calls := r.eventTypes(ag.ID, "call")
	b, _ := json.Marshal(calls)
	if !strings.Contains(string(b), `"name":"boom"`) || !strings.Contains(string(b), `"error":"erased"`) {
		t.Errorf("the feed does not say which call failed: %s", b)
	}
	if evs := r.eventTypes(ag.ID, "content_erased"); len(evs) != 1 || evs[0]["by"] != "app" || evs[0]["agents"] != 2.0 {
		t.Errorf("content_erased = %v", evs)
	}
	if _, err := r.eng.FlowState(ctx, r.tenant.ID, ag.ID); err != nil {
		t.Errorf("the diagram of an erased instance: %v", err)
	}

	// Whoever asks for the contents hears that they are gone, and not that
	// there were none.
	if _, err := r.eng.Steps(ctx, r.tenant.ID, ag.ID, 0, 0); !errors.Is(err, ErrErased) {
		t.Errorf("steps: %v", err)
	}
	if _, err := loadInstanceRow(ctx, r.pool, r.tenant.ID, ag.ID); !errors.Is(err, ErrErased) {
		t.Errorf("as the source of a replay: %v", err)
	}
	if err := r.erase(ag.ID); err != nil {
		t.Errorf("erased twice: %v", err)
	}
	if n := r.eventCount(ag.ID, "content_erased"); n != 1 {
		t.Errorf("%d reports", n)
	}
	_ = other
}

func TestErase_RefusesWhatIsNotOver(t *testing.T) {
	r := newEraseRig(t)
	ctx := context.Background()
	fails := errors.New("no answer from " + marker)
	r.rec.fail = func(int) error { return fails }
	r.run()
	running := r.startInstance("full", `{"who":"x"}`)
	if err := r.erase(running.ID); !errors.Is(err, ErrState) {
		t.Errorf("a waiting instance: %v", err)
	}
	if err := r.eng.Kill(ctx, r.tenant.ID, running.ID, true); err != nil {
		t.Fatal(err)
	}

	ag := r.full()
	var child string
	if err := r.pool.QueryRow(ctx, `SELECT id::text FROM agents WHERE parent_id = $1`, ag.ID).Scan(&child); err != nil {
		t.Fatal(err)
	}
	if err := r.erase(child); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), ag.ID) {
		t.Errorf("a started agent alone: %v", err)
	}
	for _, status := range []string{EffectPending, EffectUnclear, EffectBlocked} {
		if _, err := r.pool.Exec(ctx, `UPDATE outbox SET status = $2 WHERE agent_id = $1`, ag.ID, status); err != nil {
			t.Fatal(err)
		}
		var open *OpenDeliveriesError
		if err := r.erase(ag.ID); !errors.As(err, &open) || !errors.Is(err, ErrState) || len(open.Effects) != 1 || open.Effects[0].Name != "notify" {
			t.Errorf("with a delivery that is %s: %v", status, err)
		}
	}
	if len(r.holding(marker)) == 0 {
		t.Fatal("a refused erasure erased")
	}
	if _, err := r.pool.Exec(ctx, `UPDATE outbox SET status = 'failed', last_error = $2 WHERE agent_id = $1`, ag.ID, fails.Error()); err != nil {
		t.Fatal(err)
	}
	if err := r.erase(ag.ID); err != nil {
		t.Error(err)
	}
	if err := r.eng.EraseContent(ctx, "00000000-0000-0000-0000-000000000000", ag.ID, theApp); !errors.Is(err, ErrNotFound) {
		t.Errorf("another tenant: %v", err)
	}
}

func TestErase_AFinishedAgentTakesNoMoreMessages(t *testing.T) {
	r := newRig(t, nil, fakellm.Script(`answer("hello")`), fakellm.Script(`answer("again")`))
	r.define("a", nil, Limits{})
	r.run()
	ag := r.start("a", "hi")
	r.waitStatus(ag.ID, StatusCompleted, wait)
	if err := r.eng.EraseContent(context.Background(), r.tenant.ID, ag.ID, theApp); err != nil {
		t.Fatal(err)
	}
	if err := r.eng.Message(context.Background(), r.tenant.ID, ag.ID, "and?"); !errors.Is(err, ErrErased) {
		t.Errorf("message: %v", err)
	}
}

func TestRetention_CountsFromTheEnd(t *testing.T) {
	w := newWaitRig(t)
	ctx := context.Background()
	w.defineWorkflow("short", `return "`+marker+`";`)
	w.defineWorkflow("long", `return "`+marker+`";`)
	w.defineWorkflow("open", `signal("never"); return 1;`)
	w.run()
	short, long, open := w.startInstance("short", `null`), w.startInstance("long", `null`), w.startInstance("open", `null`)
	w.waitStatus(short.ID, StatusCompleted, wait)
	w.waitStatus(long.ID, StatusCompleted, wait)

	set := func(def string, days int, dry bool) int {
		t.Helper()
		n, err := w.eng.SetRetention(ctx, w.tenant.ID, def, days, dry, theApp)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	sweep := func(want int) {
		t.Helper()
		if n, err := w.eng.eraseOverdue(ctx); err != nil || n != want {
			t.Errorf("erased %d, %v; want %d", n, err, want)
		}
	}
	w.skip.Add(int64(1000 * day))
	sweep(0) // nothing is set: nothing is erased, however old
	if n := set("", 30, true); n != 2 {
		t.Errorf("a dry run counts %d, want 2", n)
	}
	sweep(0)
	w.skip.Add(int64(-1000 * day))

	set("", 30, false)
	set("long", 90, false)
	w.skip.Add(int64(29 * day))
	sweep(0)
	w.skip.Add(int64(2 * day))
	sweep(1)
	if w.agent(short.ID).ErasedAt == nil || w.agent(long.ID).ErasedAt != nil {
		t.Error("the default holds where nothing else is set, and the workflow's own setting before it")
	}
	if evs := w.eventTypes(short.ID, "content_erased"); len(evs) != 1 || evs[0]["cause"] != "retention" {
		t.Errorf("events = %v", evs)
	}
	w.skip.Add(int64(60 * day))
	sweep(1)
	sweep(0)
	if w.agent(open.ID).ErasedAt != nil {
		t.Error("an instance that has not ended was erased")
	}

	list, err := w.eng.Retentions(ctx, w.tenant.ID)
	if err != nil || len(list) != 2 || list[0].Definition != "" || list[0].Days != 30 || list[1].Days != 90 || list[1].SetBy != "app" {
		t.Errorf("settings = %+v, %v", list, err)
	}
	set("long", 0, false)
	if list, _ = w.eng.Retentions(ctx, w.tenant.ID); len(list) != 1 {
		t.Errorf("after removing one: %+v", list)
	}
	for _, days := range []int{-1, maxRetentionDays + 1} {
		if _, err := w.eng.SetRetention(ctx, w.tenant.ID, "", days, false, theApp); !errors.Is(err, ErrInvalid) {
			t.Errorf("%d days: %v", days, err)
		}
	}
	if _, err := w.eng.SetRetention(ctx, w.tenant.ID, "shrot", 1, false, theApp); !errors.Is(err, ErrNotFound) {
		t.Errorf("a misspelt workflow: %v", err)
	}
}

// Every column that can hold contents has been thought about. A new one fails
// here until eraseSQL empties it or this list says why it may stay.
func TestErase_EveryColumnIsAccountedFor(t *testing.T) {
	r := newRig(t, nil)
	kept := map[string]string{
		"steps": "run_id step_type", "sessions": "model",
		"pack_calls": "name",
		"agents":     "definition_id status run_id waiting_reason trace_id stage parent_sources origin origin_ref started_by",
		"inputs":     "status answered_by", "signals": "name source sent_by",
		"approvals": "func class status decided_by role roles editable",
		"outbox":    "name idem_key status class decided_by decision connection", "events": "type run_id",
		"call_accounts": "verdict", "branch_accounts": "run_id label",
		// Rows that are deleted, or belong to the authoring of a workflow.
		"grants": "func key label", "agent_inbox": "body initial_state",
	}
	rows, err := r.pool.Query(context.Background(),
		`SELECT table_name, column_name FROM information_schema.columns c WHERE table_schema = current_schema()
		 AND data_type IN ('text', 'json', 'jsonb', 'ARRAY', 'bytea') AND (table_name IN ('agents', 'sessions')
		   OR EXISTS (SELECT 1 FROM information_schema.columns k WHERE k.table_schema = c.table_schema AND k.table_name = c.table_name AND k.column_name IN ('agent_id', 'session_id')))
		 ORDER BY 1, 2`)
	if err != nil {
		t.Fatal(err)
	}
	type col struct{ table, name string }
	cols, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (col, error) { var c col; return c, r.Scan(&c.table, &c.name) })
	if err != nil || len(cols) < 40 {
		t.Fatalf("%d columns, %v", len(cols), err)
	}
	for _, c := range cols {
		if slices.Contains(strings.Fields(kept[c.table]), c.name) {
			continue
		}
		if !slices.ContainsFunc(eraseSQL, func(q string) bool {
			return strings.HasPrefix(q, "UPDATE "+c.table+" ") && strings.Contains(q, c.name+" = ")
		}) {
			t.Errorf("%s.%s is neither erased nor known to hold no contents", c.table, c.name)
		}
	}
}
