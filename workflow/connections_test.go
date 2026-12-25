package workflow

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// mailbox is a host whose sign-in can expire: a function and an effect use it.
type mailbox struct {
	expired      atomic.Bool
	calls, sent  atomic.Int64
	beforeReturn func()
}

func (m *mailbox) check() error {
	if !m.expired.Load() {
		return nil
	}
	if m.beforeReturn != nil {
		m.beforeReturn()
	}
	return NeedsConnection("mail/ada", errors.New("token expired"))
}

func newMailRig(t *testing.T) (*rig, *mailbox, *atomic.Int64) {
	m := &mailbox{}
	before, n := fakellm.CountingPack("count", sandbox.Write)
	read := agentloop.Capability{Name: "readMail", Build: func(agentloop.BuildContext) ([]sandbox.Pack, error) {
		return []sandbox.Pack{{Name: "readMail", Prompt: "declare function readMail(): string;", Funcs: []sandbox.FuncSpec{{
			Name: "readMail", Class: sandbox.Read, Handler: func(sandbox.Call) (any, error) {
				m.calls.Add(1)
				if err := m.check(); err != nil {
					// As a pack would wrap it.
					return nil, fmt.Errorf("readMail: %w", err)
				}
				return "hello", nil
			}}}}}, nil
	}}
	r := newRig(t, func(o *Options) {
		o.Capabilities = map[string]agentloop.Capability{"count": before, "readMail": read}
		o.Effects = map[string]Effect{"sendMail": {
			Class: sandbox.Irreversible, Prompt: "declare function sendMail(to: string): void;", Unrepeatable: true,
			Deliver: func(context.Context, Delivery) error {
				if err := m.check(); err != nil {
					return err
				}
				m.sent.Add(1)
				return nil
			}}}
	})
	if _, err := r.eng.PutDefinition(context.Background(), r.tenant.ID, Definition{ID: "mail", Kind: KindWorkflow, Code: `
count("before");
let text = "caught";
try { text = readMail(); } catch (e) { }
return text;`, Packs: []string{"count", "readMail"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.eng.PutDefinition(context.Background(), r.tenant.ID, Definition{ID: "send", Kind: KindWorkflow, Code: `sendMail("bob@x"); return "queued";`,
		Packs: []string{"sendMail"}, AllowIrreversible: []string{"sendMail"}}); err != nil {
		t.Fatal(err)
	}
	return r, m, n
}

func (r *rig) ready(name string) int {
	r.t.Helper()
	n, err := r.eng.ConnectionReady(context.Background(), r.tenant.ID, name)
	if err != nil {
		r.t.Fatal(err)
	}
	return n
}

func (r *rig) waitReason(id, reason string) Agent {
	r.t.Helper()
	eventually(r.t, "the agent to wait for "+reason, wait, func() bool {
		a := r.agent(id)
		return a.Status == StatusWaiting && a.WaitingReason == reason
	})
	return r.agent(id)
}

func TestConnection_TheCallIsMadeAgainOnceItIsReady(t *testing.T) {
	r, m, before := newMailRig(t)
	m.expired.Store(true)
	r.run()
	ag := r.startInstance("mail", `null`)
	r.waitReason(ag.ID, ReasonConnection)
	other := r.startInstance("mail", `null`)
	r.waitReason(other.ID, ReasonConnection)

	need, err := r.eng.ConnectionsNeeded(context.Background(), r.tenant.ID)
	if err != nil || len(need) != 1 || need[0].Connection != "mail/ada" || need[0].Agents != 2 {
		t.Fatalf("needed = %+v, %v", need, err)
	}
	// The first failure is reported, not each one after it.
	evs := r.eventTypes(ag.ID, "connection_needed")
	if len(evs) != 1 || evs[0]["connection"] != "mail/ada" || evs[0]["name"] != "readMail" || evs[0]["error"] != "token expired" {
		t.Fatalf("events = %v", evs)
	}
	if n := r.eventCount(other.ID, "connection_needed"); n != 0 {
		t.Errorf("reported again: %d", n)
	}
	if n := r.ready("mail/bob"); n != 0 {
		t.Errorf("another connection woke %d", n)
	}
	// Said too early: they come back to wait, and that is news.
	if n := r.ready("mail/ada"); n != 2 {
		t.Errorf("woke %d, want 2", n)
	}
	eventually(t, "both to fail again", wait, func() bool { return m.calls.Load() == 4 })
	r.waitReason(ag.ID, ReasonConnection)
	r.waitReason(other.ID, ReasonConnection)
	if n := r.eventCount(ag.ID, "connection_needed") + r.eventCount(other.ID, "connection_needed"); n != 2 {
		t.Errorf("%d reports, want one per round", n)
	}

	m.expired.Store(false)
	r.ready("mail/ada")
	r.wantOutput(ag, `"hello"`)
	r.wantOutput(other, `"hello"`)
	if n := before.Load(); n != 2 {
		t.Errorf("the call before it ran %d times for 2 instances", n)
	}
	if need, _ = r.eng.ConnectionsNeeded(context.Background(), r.tenant.ID); len(need) != 0 {
		t.Errorf("still needed: %+v", need)
	}
}

// The person signs in while the call that failed is not yet recorded as
// waiting. Without the mark the instance would wait for a word already spoken.
func TestConnection_ReadyWhileTheCallFails(t *testing.T) {
	r, m, _ := newMailRig(t)
	m.expired.Store(true)
	m.beforeReturn = func() {
		if m.expired.CompareAndSwap(true, false) {
			if n, err := r.eng.ConnectionReady(context.Background(), r.tenant.ID, "mail/ada"); err != nil || n != 0 {
				t.Errorf("ready = %d, %v", n, err)
			}
		}
	}
	r.run()
	r.wantOutput(r.startInstance("mail", `null`), `"hello"`)

	m.expired.Store(true)
	ag := r.startInstance("send", `null`)
	r.waitOutbox(ag.ID, EffectDelivered)
	if m.sent.Load() != 1 {
		t.Errorf("sent %d", m.sent.Load())
	}
}

// The other half of the race: ready comes when the commit has looked and not
// yet committed. It has to wait for the commit and then find the instance.
func TestConnection_ReadyWhileTheWaitIsRecorded(t *testing.T) {
	r, m, _ := newMailRig(t)
	ctx := context.Background()
	ag := r.startInstance("mail", `null`)
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if wait, first, err := r.eng.mustWait(ctx, tx, r.tenant.ID, "mail/ada", 0); err != nil || !wait || !first {
		t.Fatalf("mustWait = %v %v %v", wait, first, err)
	}
	done := make(chan int, 1)
	go func() {
		n, err := r.eng.ConnectionReady(ctx, r.tenant.ID, "mail/ada")
		if err != nil {
			t.Error(err)
		}
		done <- n
	}()
	select {
	case <-done:
		t.Fatal("ready did not wait for the wait that is being recorded")
	case <-time.After(300 * time.Millisecond):
	}
	if _, err := tx.Exec(ctx, `UPDATE agents SET status = 'waiting', waiting_reason = 'connection',
		suspension = '{"reason":"event","call":{"seq":1,"index":0},"payload":{"mode":"connection","connection":"mail/ada"}}' WHERE id = $1`, ag.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if n := <-done; n != 1 {
		t.Errorf("ready woke %d, want the one just recorded", n)
	}
	_ = m
}

func TestConnection_APausedAgentDoesNotWaitAgain(t *testing.T) {
	r, m, _ := newMailRig(t)
	ctx := context.Background()
	m.expired.Store(true)
	r.run()
	ag := r.startInstance("mail", `null`)
	r.waitReason(ag.ID, ReasonConnection)
	if err := r.eng.Pause(ctx, r.tenant.ID, ag.ID); err != nil {
		t.Fatal(err)
	}
	m.expired.Store(false)
	r.ready("mail/ada")
	if got := r.agent(ag.ID); got.Status != StatusPaused {
		t.Fatalf("status = %s: a pause is a person's", got.Status)
	}
	if err := r.eng.Resume(ctx, r.tenant.ID, ag.ID, ""); err != nil {
		t.Fatal(err)
	}
	r.wantOutput(ag, `"hello"`)
}

// Even an effect that must not be repeated is made after the sign-in: nothing
// had happened. The attempt does not count.
func TestConnection_ADeliveryIsHeldBack(t *testing.T) {
	r, m, _ := newMailRig(t)
	m.expired.Store(true)
	r.run()
	ag := r.startInstance("send", `null`)
	r.wantOutput(ag, `"queued"`)
	r.waitOutbox(ag.ID, EffectBlocked)
	if got := r.effect(ag.ID); got.Attempts != 0 || got.Connection != "mail/ada" || got.LastError != "token expired" || got.StartedAt != nil {
		t.Fatalf("held back = %+v", got)
	}
	if a, b := r.eventCount(ag.ID, "connection_needed"), r.eventCount(ag.ID, "effect_blocked"); a != 1 || b != 1 {
		t.Errorf("%d connection_needed, %d effect_blocked", a, b)
	}
	// Ready may come at once: no job is left that a new one could be taken for.
	if n := r.count(`SELECT count(*) FROM river_job j WHERE kind = 'outbox_effect' AND ` + liveJob); n != 0 {
		t.Errorf("%d jobs left", n)
	}
	m.expired.Store(false)
	if n := r.ready("mail/ada"); n != 1 {
		t.Errorf("ready set %d going", n)
	}
	r.waitOutbox(ag.ID, EffectDelivered)
	if m.sent.Load() != 1 {
		t.Errorf("sent %d", m.sent.Load())
	}
}

func TestConnection_AHeldBackDeliveryCanBeTakenBack(t *testing.T) {
	r, m, _ := newMailRig(t)
	ctx := context.Background()
	m.expired.Store(true)
	r.run()
	a, b := r.startInstance("send", `null`), r.startInstance("send", `null`)
	r.waitOutbox(a.ID, EffectBlocked)
	r.waitOutbox(b.ID, EffectBlocked)
	if err := r.eng.CancelEffect(ctx, r.tenant.ID, r.effect(a.ID).ID, "called", theApp); err != nil {
		t.Fatal(err)
	}
	m.expired.Store(false)
	if n := r.ready("mail/ada"); n != 1 {
		t.Errorf("ready set %d going, want only the one not taken back", n)
	}
	eventually(t, "the other mail", wait, func() bool { return m.sent.Load() == 1 })
	if got := r.effect(a.ID); got.Status != EffectCancelled {
		t.Errorf("taken back = %s", got.Status)
	}
}

func TestConnection_AWaitingInstanceIsNotMigrated(t *testing.T) {
	r, m, _ := newMailRig(t)
	ctx := context.Background()
	m.expired.Store(true)
	r.run()
	ag := r.startInstance("mail", `null`)
	r.waitReason(ag.ID, ReasonConnection)
	d, err := r.eng.PutDefinition(ctx, r.tenant.ID, Definition{ID: "mail", Kind: KindWorkflow, Code: `count("before"); return readMail();`, Packs: []string{"count", "readMail"}})
	if err != nil {
		t.Fatal(err)
	}
	calls := m.calls.Load()
	res := (&migRig{rig: r}).planOne(ag, d.Version-1, d.Version)
	if res.Outcome == MigrationMigratable {
		t.Errorf("migratable, although nobody knows what the call will return: %+v", res)
	}
	if m.calls.Load() != calls {
		t.Error("the dry run read the mailbox")
	}
}

// A shadow run reads for real and must not wait for a person.
func TestConnection_AShadowRunSaysWhatItNeeds(t *testing.T) {
	r := newSimRig(t)
	r.caps.add("readMail", sandbox.FuncSpec{Name: "readMail", Class: sandbox.Read, Shadow: "reads the mailbox and marks nothing as seen",
		Handler: func(sandbox.Call) (any, error) { return nil, NeedsConnection("mail/ada", errors.New("expired")) }})
	client, _ := realClient(t, fakellm.Script(`answer(readMail())`))
	sc := shadowScenario(t, "name: s\nagent: sh\ninput: go\nshadow: {}\n")
	res := r.shadow(sc, shadowDef("readMail"), "", &shadowRun{Client: client})
	if res.Status != scenario.StatusError || !strings.Contains(res.Failure, "mail/ada") {
		t.Errorf("status %s failure %q", res.Status, res.Failure)
	}
}

func TestNeedsConnection_Names(t *testing.T) {
	if NeedsConnection("x", nil) != nil {
		t.Error("no error became one")
	}
	base := errors.New("expired")
	for _, name := range []string{"", strings.Repeat("x", 201)} {
		var se *sandbox.SuspendError
		if err := NeedsConnection(name, base); errors.As(err, &se) || !errors.Is(err, base) {
			t.Errorf("name of %d bytes: %v; want a plain error, or the agent waits for something nobody can name", len(name), err)
		}
	}
}
