package workflow

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/mind-vm/thinking-core/agentloop"
)

const tracerName = "github.com/mind-vm/thinking-core/workflow"

// Span names. A run is one trace: workflow.phase spans (one per phase, in
// whichever job and process ran it) with the loop's own spans, the gated
// calls and the commit beneath them. Deliveries are not part of a run's
// phases, so they stand as roots of their own.
const (
	spanPhase          = "workflow.phase"
	spanPackCall       = "workflow.pack_call"
	spanCommit         = "workflow.commit"
	spanEffectDeliver  = "workflow.effect_deliver"
	spanWebhookDeliver = "workflow.webhook_deliver"
)

// tracerFor is the engine's tracer: a no-op one without a provider, so the
// call sites need no nil checks and cost a few allocations.
func tracerFor(tp trace.TracerProvider) trace.Tracer {
	if tp == nil {
		tp = noop.NewTracerProvider()
	}
	return tp.Tracer(tracerName)
}

// tracing reports whether anyone will see a span. Trace ids are only made and
// stored when they will, so an engine without a provider writes exactly what
// it wrote before.
func (e *Engine) tracing() bool { return e.opts.TracerProvider != nil }

// redactErr is err with the engine's secrets removed. Span statuses and
// attributes leave the process for a collector the operator may not own, and
// an error from a model or a pack can quote the very key it was given.
func (e *Engine) redactErr(err error) error {
	if err == nil {
		return nil
	}
	return errors.New(e.opts.Redactor.Apply(err.Error()))
}

func (e *Engine) failSpan(span trace.Span, err error) {
	if err == nil {
		return
	}
	r := e.redactErr(err)
	span.RecordError(r)
	span.SetStatus(codes.Error, r.Error())
}

func newTraceID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// runParent is the context phases of one run hang under. The span id is
// derived from the trace id, not drawn, so every process arrives at the same
// parent from the stored id alone. Remote because that span is never emitted:
// it stands for the run, which no single process owns.
func runParent(ctx context.Context, traceID string) context.Context {
	tid, err := trace.TraceIDFromHex(traceID)
	if err != nil {
		return ctx
	}
	sum := sha256.Sum256(tid[:])
	var sid trace.SpanID
	copy(sid[:], sum[:8])
	return trace.ContextWithRemoteSpanContext(ctx, trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: tid, SpanID: sid, TraceFlags: trace.FlagsSampled, Remote: true,
	}))
}

// traceIDOf is the trace of the run ag is in, read apart from the agent
// because it is not part of what callers of Get see. Empty means the next
// phase starts a trace.
func (e *Engine) traceIDOf(ctx context.Context, agentID string) string {
	var id *string
	if err := e.pool.QueryRow(ctx, `SELECT trace_id FROM agents WHERE id = $1`, agentID).Scan(&id); err != nil || id == nil {
		return ""
	}
	return *id
}

// startPhase opens the phase span under the run's trace and returns the trace
// id the commit must store.
func (e *Engine) startPhase(ctx context.Context, ag Agent) (context.Context, trace.Span, string) {
	if !e.tracing() {
		return ctx, noop.Span{}, ""
	}
	id := e.traceIDOf(ctx, ag.ID)
	if _, err := trace.TraceIDFromHex(id); err != nil {
		id = newTraceID()
	}
	attrs := []attribute.KeyValue{
		attribute.String("workflow.agent_id", ag.ID),
		attribute.String("workflow.tenant_id", ag.TenantID),
		attribute.String("workflow.status", string(ag.Status)),
	}
	// Only when true: an unwatched run is the norm and not worth an
	// attribute on every span of every trace.
	if ag.Watched {
		attrs = append(attrs, attribute.Bool("workflow.watched", true))
	}
	ctx, span := e.tracer.Start(runParent(ctx, id), spanPhase, trace.WithAttributes(attrs...))
	return ctx, span, id
}

var outcomeNames = map[phaseOutcome]string{
	outContinue: "continue", outFinished: "finished", outFenced: "fenced",
	outRetry: "retry", outSnooze: "snooze", outStop: "stop", outElsewhere: "elsewhere",
}

func (e *Engine) endPhase(span trace.Span, out phaseOutcome, err error) {
	span.SetAttributes(attribute.String("workflow.outcome", outcomeNames[out]))
	e.failSpan(span, err)
	span.End()
}

// onLoopEvent turns the loop's call events into spans. The event arrives after
// the call ran, so the span is started in the past: the gate reports how long
// it took, and the trace should show the call where it happened, not as a
// point at the end.
func (e *Engine) onLoopEvent(ctx context.Context) func(agentloop.RunEvent) {
	if !e.tracing() {
		return nil
	}
	return func(ev agentloop.RunEvent) {
		if ev.Type != "sandbox_event" || ev.Args["kind"] != "call" {
			return
		}
		p, _ := ev.Args["payload"].(map[string]any)
		if p == nil {
			return
		}
		name, _ := p["name"].(string)
		class, _ := p["class"].(string)
		verdict, _ := p["verdict"].(string)
		cached, _ := p["cached"].(bool)
		ms, _ := p["ms"].(int64)
		msg, _ := p["error"].(string)
		attrs := []attribute.KeyValue{
			attribute.String("workflow.call.name", name),
			attribute.String("workflow.call.class", class),
			attribute.String("workflow.call.verdict", verdict),
			attribute.Bool("workflow.call.cached", cached),
			attribute.Int64("workflow.call.ms", ms),
		}
		if i, ok := p["index"].(int); ok {
			attrs = append(attrs, attribute.Int("workflow.call.index", i))
		}
		if ts, ok := p["targets"].([]string); ok && len(ts) > 0 {
			red := make([]string, len(ts))
			for i, t := range ts {
				red[i] = e.opts.Redactor.Apply(t)
			}
			attrs = append(attrs, attribute.StringSlice("workflow.call.targets", red))
		}
		now := time.Now()
		_, span := e.tracer.Start(ctx, spanPackCall, trace.WithTimestamp(now.Add(-time.Duration(ms)*time.Millisecond)), trace.WithAttributes(attrs...))
		if msg != "" {
			msg = e.opts.Redactor.Apply(msg)
			span.SetStatus(codes.Error, msg)
			span.SetAttributes(attribute.String("workflow.call.error", msg))
		}
		span.End(trace.WithTimestamp(now))
	}
}
