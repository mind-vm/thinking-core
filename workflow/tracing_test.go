package workflow

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
)

func newRecorder() (*sdktrace.TracerProvider, *tracetest.SpanRecorder) {
	sr := tracetest.NewSpanRecorder()
	return sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr)), sr
}

func spansNamed(sr *tracetest.SpanRecorder, name string) []sdktrace.ReadOnlySpan {
	var out []sdktrace.ReadOnlySpan
	for _, s := range sr.Ended() {
		if s.Name() == name {
			out = append(out, s)
		}
	}
	return out
}

func attrOf(s sdktrace.ReadOnlySpan, key string) string {
	for _, kv := range s.Attributes() {
		if string(kv.Key) == key {
			return kv.Value.Emit()
		}
	}
	return ""
}

// everything is every string a span would carry out of the process.
func everything(s sdktrace.ReadOnlySpan) string {
	var b strings.Builder
	b.WriteString(s.Name() + " " + s.Status().Description)
	for _, kv := range s.Attributes() {
		b.WriteString(" " + string(kv.Key) + "=" + kv.Value.Emit())
	}
	for _, ev := range s.Events() {
		b.WriteString(" " + ev.Name)
		for _, kv := range ev.Attributes {
			b.WriteString(" " + kv.Value.Emit())
		}
	}
	return b.String()
}

// descendsFrom walks parent ids up to the span with id want.
func descendsFrom(sr *tracetest.SpanRecorder, s sdktrace.ReadOnlySpan, want string) bool {
	byID := map[string]sdktrace.ReadOnlySpan{}
	for _, x := range sr.Ended() {
		byID[x.SpanContext().SpanID().String()] = x
	}
	for cur := s; ; {
		p := cur.Parent().SpanID().String()
		if p == want {
			return true
		}
		next, ok := byID[p]
		if !ok {
			return false
		}
		cur = next
	}
}

func (r *rig) traceID(agentID string) string {
	r.t.Helper()
	var id *string
	if err := r.pool.QueryRow(context.Background(), `SELECT trace_id FROM agents WHERE id = $1`, agentID).Scan(&id); err != nil {
		r.t.Fatal(err)
	}
	if id == nil {
		return ""
	}
	return *id
}

// A run takes several phases, in different jobs and processes; they are one
// trace because the id is stored, not remembered.
func TestTrace_PhasesOfOneRunShareATrace(t *testing.T) {
	tp, sr := newRecorder()
	r, _ := hitlRig(t, func(o *Options) { o.Workers = 0; o.TracerProvider = tp }, fakellm.Script(writeThenSend))
	ag, _ := r.waitingAtApproval()

	phases := spansNamed(sr, "workflow.phase")
	if len(phases) != 2 {
		t.Fatalf("phase spans = %d, want 2", len(phases))
	}
	a, b := phases[0].SpanContext().TraceID(), phases[1].SpanContext().TraceID()
	if a != b {
		t.Fatalf("the two phases are in different traces: %s, %s", a, b)
	}
	if got := r.traceID(ag.ID); got != a.String() {
		t.Fatalf("agents.trace_id = %q, want %s", got, a)
	}
	if phases[0].Parent().SpanID() != phases[1].Parent().SpanID() || !phases[0].Parent().IsRemote() {
		t.Fatal("the phases must hang under the run's one parent")
	}
	if attrOf(phases[0], "workflow.agent_id") != ag.ID || attrOf(phases[0], "workflow.tenant_id") != r.tenant.ID {
		t.Fatalf("phase attrs = %v", phases[0].Attributes())
	}
	if attrOf(phases[0], "workflow.phase") != "think" || attrOf(phases[1], "workflow.phase") != "act" {
		t.Fatalf("phases = %q, %q", attrOf(phases[0], "workflow.phase"), attrOf(phases[1], "workflow.phase"))
	}
	if attrOf(phases[0], "workflow.outcome") != "continue" || attrOf(phases[1], "workflow.outcome") != "finished" {
		t.Fatalf("outcomes = %q, %q", attrOf(phases[0], "workflow.outcome"), attrOf(phases[1], "workflow.outcome"))
	}
	if n := len(spansNamed(sr, "workflow.commit")); n != 2 {
		t.Fatalf("commit spans = %d, want 2", n)
	}
	for _, c := range spansNamed(sr, "workflow.commit") {
		if !descendsFrom(sr, c, phases[0].SpanContext().SpanID().String()) && !descendsFrom(sr, c, phases[1].SpanContext().SpanID().String()) {
			t.Fatal("a commit span is not under a phase")
		}
	}
}

func TestTrace_LoopSpansHangUnderThePhase(t *testing.T) {
	tp, sr := newRecorder()
	r := newRig(t, func(o *Options) { o.Workers = 0; o.TracerProvider = tp }, answerNow)
	r.define("a", nil, Limits{})
	ag := r.start("a", "go")
	if out, err := r.eng.runPhase(context.Background(), nil, ag.ID, false); err != nil || out != outFinished {
		t.Fatalf("think = %v, %v", out, err)
	}
	phases, calls := spansNamed(sr, "workflow.phase"), spansNamed(sr, "agentloop.llm_call")
	if len(phases) != 1 || len(calls) != 1 {
		t.Fatalf("phases = %d, llm calls = %d", len(phases), len(calls))
	}
	if !descendsFrom(sr, calls[0], phases[0].SpanContext().SpanID().String()) {
		t.Fatal("agentloop.llm_call is not under workflow.phase")
	}
}

func TestTrace_NextRunIsANewTrace(t *testing.T) {
	tp, sr := newRecorder()
	r := newRig(t, func(o *Options) { o.Workers = 0; o.TracerProvider = tp }, answerNow, answerNow)
	r.define("a", nil, Limits{})
	ag := r.start("a", "one")
	ctx := context.Background()
	// A phase may finish a run or only think; drive until nothing is left.
	drive := func() {
		for i := 0; i < 4 && r.agent(ag.ID).Status == StatusRunning; i++ {
			if _, err := r.eng.runPhase(ctx, nil, ag.ID, false); err != nil {
				t.Fatal(err)
			}
		}
	}
	drive()
	if st := r.agent(ag.ID).Status; st != StatusCompleted {
		t.Fatalf("status = %s", st)
	}
	if id := r.traceID(ag.ID); id != "" {
		t.Fatalf("a finished run keeps trace_id %q", id)
	}
	first := spansNamed(sr, "workflow.phase")[0].SpanContext().TraceID()
	if err := r.eng.Message(ctx, r.tenant.ID, ag.ID, "two"); err != nil {
		t.Fatal(err)
	}
	drive()
	phases := spansNamed(sr, "workflow.phase")
	if last := phases[len(phases)-1].SpanContext().TraceID(); last == first {
		t.Fatal("the second run reused the first run's trace")
	}
}

// The gate's call events become spans with the verdict the gate reached.
func TestTrace_PackCallSpansCarryTheVerdict(t *testing.T) {
	tp, sr := newRecorder()
	r, _ := hitlRig(t, func(o *Options) { o.Workers = 0; o.TracerProvider = tp }, fakellm.Script(writeThenSend))
	r.waitingAtApproval()
	calls := spansNamed(sr, "workflow.pack_call")
	got := map[string]string{}
	for _, c := range calls {
		got[attrOf(c, "workflow.call.name")] = attrOf(c, "workflow.call.verdict")
		if attrOf(c, "workflow.call.class") == "" || attrOf(c, "workflow.call.cached") == "" {
			t.Fatalf("pack call attrs = %v", c.Attributes())
		}
		if !c.EndTime().After(c.StartTime()) && !c.EndTime().Equal(c.StartTime()) {
			t.Fatal("pack call ends before it starts")
		}
	}
	if got["countWrite"] != "allow" || got["countSend"] != "suspended" {
		t.Fatalf("verdicts = %v", got)
	}
	phases := spansNamed(sr, "workflow.phase")
	if !descendsFrom(sr, calls[0], phases[1].SpanContext().SpanID().String()) {
		t.Fatal("a pack call is not under the act phase")
	}
}

// Nothing a span carries may contain a secret: the targets, a pack's error
// and a phase's failure all pass through the engine's Redactor.
func TestTrace_SpansAreRedacted(t *testing.T) {
	const secret = "hunter2-secret"
	tp, sr := newRecorder()
	boom := agentloop.Capability{
		Name: "boom", Description: "fails",
		Build: func(agentloop.BuildContext) ([]sandbox.Pack, error) {
			return []sandbox.Pack{{
				Name: "boom", Prompt: "declare function boom(t: string): string;",
				Funcs: []sandbox.FuncSpec{{
					Name: "boom", Class: sandbox.Read,
					Targets: func(args []any) []string { return []string{"https://x.example/?key=" + secret} },
					Handler: func(c sandbox.Call) (any, error) { return nil, errors.New("cannot reach " + secret) },
				}},
			}}, nil
		},
	}
	r := newRig(t, func(o *Options) {
		o.Workers = 0
		o.TracerProvider = tp
		o.Redactor = newSecretRedactor(t, secret)
		o.Capabilities = map[string]agentloop.Capability{"boom": boom}
	}, fakellm.Script(`try { boom("x") } catch (e) { state.why = "failed" }`))
	r.define("a", []string{"boom"}, Limits{})
	ag := r.start("a", "go")
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if _, err := r.eng.runPhase(ctx, nil, ag.ID, i == 0); err != nil {
			t.Fatal(err)
		}
	}
	// What a phase reports when the model's error quotes the secret.
	_, sp := tp.Tracer("t").Start(ctx, "workflow.phase")
	r.eng.endPhase(sp, outRetry, fmt.Errorf("401 for key %s", secret))

	calls := spansNamed(sr, "workflow.pack_call")
	if len(calls) != 1 || calls[0].Status().Description == "" {
		t.Fatalf("pack call spans = %d", len(calls))
	}
	for _, s := range sr.Ended() {
		if strings.Contains(everything(s), secret) {
			t.Fatalf("span %s carries the secret: %s", s.Name(), everything(s))
		}
	}
	if !strings.Contains(everything(calls[0]), "[REDACTED]") {
		t.Fatalf("pack call = %s", everything(calls[0]))
	}
}

// Without a provider nothing is stored and nothing is recorded.
func TestTrace_NoProviderStoresNothing(t *testing.T) {
	r, _ := hitlRig(t, func(o *Options) { o.Workers = 0 }, fakellm.Script(writeThenSend))
	ag, _ := r.waitingAtApproval()
	if id := r.traceID(ag.ID); id != "" {
		t.Fatalf("trace_id = %q without a TracerProvider", id)
	}
}

func TestTrace_WebhookDeliverySpan(t *testing.T) {
	tp, sr := newRecorder()
	rc := newReceiver(t)
	rc.status = func(int) int { return 500 }
	r := newRig(t, func(o *Options) { withClient(o); o.TracerProvider = tp })
	r.subscribe(rc.srv.URL, "approval")
	r.emit("approval", map[string]any{"q": "?"})
	if n, err := r.eng.webhooks().runOnce(context.Background()); err != nil || n != 1 {
		t.Fatalf("runOnce = %d, %v", n, err)
	}
	ds := spansNamed(sr, "workflow.webhook_deliver")
	if len(ds) != 1 || attrOf(ds[0], "workflow.event_type") != "approval" || attrOf(ds[0], "workflow.attempt") != "1" {
		t.Fatalf("webhook spans = %v", ds)
	}
	if ds[0].Status().Description != "receiver answered 500" {
		t.Fatalf("status = %q", ds[0].Status().Description)
	}
	if strings.Contains(everything(ds[0]), rc.srv.URL) {
		t.Fatal("the span carries the tenant's url")
	}
}

// A delivery is a span of its own; the error a receiver returns can quote a
// secret, and the arguments are not attributes at all.
func TestTrace_EffectDeliverSpan(t *testing.T) {
	const secret = "hunter2-secret"
	tp, sr := newRecorder()
	rec := &recorder{fail: func(int) error { return Permanent(errors.New("rejected " + secret)) }}
	r, _ := effectRig(t, rec, func(o *Options) {
		o.TracerProvider = tp
		o.Redactor = newSecretRedactor(t, secret)
	}, fakellm.Script(writeThenNotify))
	r.defineAllowing("a", []string{"countWrite", "notify"}, []string{"notify"})
	ag := r.start("a", "go")
	r.run()
	r.waitOutbox(ag.ID, "failed")

	ds := spansNamed(sr, "workflow.effect_deliver")
	if len(ds) != 1 {
		t.Fatalf("effect spans = %d, want 1", len(ds))
	}
	d := ds[0]
	if attrOf(d, "workflow.effect.name") != "notify" || attrOf(d, "workflow.agent_id") != ag.ID || attrOf(d, "workflow.attempt") != "1" {
		t.Fatalf("attrs = %v", d.Attributes())
	}
	if d.Status().Description != "rejected [REDACTED]" {
		t.Fatalf("status = %q", d.Status().Description)
	}
	for _, s := range sr.Ended() {
		if strings.Contains(everything(s), secret) || strings.Contains(everything(s), "bob@x") {
			t.Fatalf("span %s carries a secret or an argument: %s", s.Name(), everything(s))
		}
	}
}
