package observability

import (
	"context"
	"fmt"
	"os"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/exporters/stdout/stdouttrace"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
)

// SetupTracing installs the global OpenTelemetry tracer provider (D15).
//
//	exporter = "none"   tracing disabled (default)
//	exporter = "stdout" spans printed to stderr, one JSON object each
//	exporter = "otlp"   spans sent over OTLP/HTTP; endpoint from OTEL_EXPORTER_OTLP_ENDPOINT
//
// The returned function flushes and shuts the provider down.
func SetupTracing(ctx context.Context, exporter string) (func(context.Context) error, error) {
	otel.SetTextMapPropagator(propagation.TraceContext{})

	var exp sdktrace.SpanExporter
	var err error
	switch exporter {
	case "", "none":
		return func(context.Context) error { return nil }, nil
	case "stdout":
		exp, err = stdouttrace.New(stdouttrace.WithWriter(os.Stderr))
	case "otlp":
		exp, err = otlptracehttp.New(ctx)
	default:
		return nil, fmt.Errorf("unknown OTEL_EXPORTER %q (want none, stdout or otlp)", exporter)
	}
	if err != nil {
		return nil, err
	}
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exp),
		sdktrace.WithResource(resource.NewSchemaless(semconv.ServiceName("keyloop-scheduler"))),
	)
	otel.SetTracerProvider(tp)
	return tp.Shutdown, nil
}
