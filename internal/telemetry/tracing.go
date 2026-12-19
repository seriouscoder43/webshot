// Package telemetry configures tracing and log correlation for webshotd.
package telemetry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/seriouscoder43/webshot/internal/config"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// New builds a tracer provider for the configured collector. Export is
// batched when tracing is enabled. The caller owns provider shutdown.
func New(
	ctx context.Context,
	c config.Config,
) (*sdktrace.TracerProvider, error) {
	if err := c.Tracing.Validate(); err != nil {
		return nil, err
	}

	opts := []sdktrace.TracerProviderOption{
		sdktrace.WithResource(resource.NewSchemaless(attribute.String("service.name", "webshotd"))),
		sdktrace.WithRawSpanLimits(sdktrace.SpanLimits{
			AttributeValueLengthLimit:   1024,
			AttributeCountLimit:         64,
			EventCountLimit:             64,
			LinkCountLimit:              16,
			AttributePerEventCountLimit: 16,
			AttributePerLinkCountLimit:  16,
		}),
	}

	if !c.Tracing.Enabled {
		opts = append(opts, sdktrace.WithSampler(sdktrace.NeverSample()))
		return sdktrace.NewTracerProvider(opts...), nil
	}

	exporter, err := otlptracehttp.New(
		ctx,
		otlptracehttp.WithEndpointURL(c.Tracing.Endpoint),
		otlptracehttp.WithHeaders(map[string]string{}),
		otlptracehttp.WithCompression(otlptracehttp.NoCompression),
		otlptracehttp.WithEncoding(otlptracehttp.EncodingProtobuf),
		otlptracehttp.WithTimeout(5*time.Second),
	)
	if err != nil {
		return nil, fmt.Errorf("initialize tracing: %w", err)
	}

	// Inherit a parent's sampling decision across HTTP and background work.
	// The configured ratio applies to root traces.
	opts = append(
		opts,
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(c.Tracing.SampleRatio))),
		sdktrace.WithBatcher(
			exporter,
			sdktrace.WithMaxQueueSize(2048),
			sdktrace.WithMaxExportBatchSize(512),
			sdktrace.WithBatchTimeout(time.Second),
			sdktrace.WithExportTimeout(5*time.Second),
		),
	)

	return sdktrace.NewTracerProvider(opts...), nil
}

// Continue uses the span context from parent and cancellation and deadlines from lifetime.
func Continue(lifetime, parent context.Context) context.Context {
	return trace.ContextWithSpanContext(
		lifetime,
		trace.SpanContextFromContext(parent),
	)
}

// Traceparent encodes the trace context so another webshotd replica can continue the trace.
func Traceparent(ctx context.Context) string {
	carrier := propagation.MapCarrier{}
	(propagation.TraceContext{}).Inject(ctx, carrier)
	return carrier.Get("traceparent")
}

func WithTraceparent(ctx context.Context, parent string) context.Context {
	return (propagation.TraceContext{}).Extract(ctx, propagation.MapCarrier{"traceparent": parent})
}

// Fail deliberately excludes error messages: driver and browser errors can
// contain SQL values, credentials or captured URLs. Detailed errors stay in logs.
func Fail(span trace.Span, err error) {
	if err == nil {
		return
	}

	kind := fmt.Sprintf("%T", err)
	if errors.Is(err, context.DeadlineExceeded) {
		kind = "deadline_exceeded"
	} else if errors.Is(err, context.Canceled) {
		kind = "canceled"
	}

	span.SetAttributes(attribute.String("error.type", kind))
	span.SetStatus(codes.Error, "operation failed")
}

func End(span trace.Span, err error) {
	Fail(span, err)
	span.End()
}

// LogHandler attaches valid trace and span IDs from the context to log records.
type LogHandler struct {
	slog.Handler
}

func (h LogHandler) Handle(ctx context.Context, record slog.Record) error {
	sc := trace.SpanContextFromContext(ctx)
	if sc.IsValid() {
		record.AddAttrs(
			slog.String("trace_id", sc.TraceID().String()),
			slog.String("span_id", sc.SpanID().String()),
		)
	}

	return h.Handler.Handle(ctx, record)
}

func (h LogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return LogHandler{Handler: h.Handler.WithAttrs(attrs)}
}

func (h LogHandler) WithGroup(name string) slog.Handler {
	return LogHandler{Handler: h.Handler.WithGroup(name)}
}
