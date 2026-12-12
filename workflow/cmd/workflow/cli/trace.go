package cli

import (
	"context"
	"log/slog"
	"os"
	"time"

	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// startTracing returns a TracerProvider that exports over OTLP/HTTP when
// OTEL_EXPORTER_OTLP_ENDPOINT (or its traces-specific variant) is set, and nil
// otherwise. Nil, not a provider that drops spans: the engine then stores no
// trace ids either, so a deployment that does not trace is untouched. The
// exporter reads the standard OTEL_* variables itself (headers, protocol
// details, service name), which is why none of them are flags here.
func startTracing(ctx context.Context, log *slog.Logger) (trace.TracerProvider, func()) {
	if os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") == "" && os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT") == "" {
		return nil, func() {}
	}
	exp, err := otlptracehttp.New(ctx)
	if err != nil {
		// A broken telemetry setting must not keep the agents from running.
		log.Warn("tracing disabled: could not create the OTLP exporter", "error", err)
		return nil, func() {}
	}
	tp := sdktrace.NewTracerProvider(sdktrace.WithBatcher(exp))
	return tp, func() {
		// A context of its own: the process's is the one that was cancelled.
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := tp.Shutdown(sctx); err != nil {
			log.Warn("flushing traces failed", "error", err)
		}
	}
}
