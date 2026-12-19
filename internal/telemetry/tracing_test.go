package telemetry

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/seriouscoder43/webshot/internal/config"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"
)

func TestExportAndShutdown(t *testing.T) {
	t.Parallel()
	received := make(chan *collector.ExportTraceServiceRequest, 4)
	server := httptest.NewServer(http.HandlerFunc(func(
		w http.ResponseWriter,
		r *http.Request,
	) {
		if r.Method != "POST" || r.URL.Path != "/custom/v1/traces" || r.Header.Get("Content-Type") != "application/x-protobuf" {
			t.Errorf(
				"unexpected export request: %s %s %s",
				r.Method,
				r.URL.Path,
				r.Header.Get("Content-Type"),
			)
		}

		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}

		var request collector.ExportTraceServiceRequest

		if err := proto.Unmarshal(data, &request); err != nil {
			t.Error(err)
			return
		}

		received <- &request
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	defer server.Close()

	c := config.Defaults()
	c.Tracing.Enabled = true
	c.Tracing.Endpoint = server.URL + "/custom/v1/traces"
	provider, err := New(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}

	ctx, parent := provider.Tracer("test").Start(t.Context(), "parent")
	_, child := provider.Tracer("test").Start(ctx, "child")
	child.End()
	parent.End()
	shutdown, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	if err := provider.Shutdown(shutdown); err != nil {
		t.Fatal(err)
	}

	var request *collector.ExportTraceServiceRequest

	select {
	case request = <-received:
	default:
		t.Fatal("shutdown did not flush spans")
	}

	if len(request.ResourceSpans) != 1 {
		t.Fatalf("resources: %v", request)
	}

	resource := request.ResourceSpans[0]
	foundService := false

	for _, attr := range resource.Resource.Attributes {
		if attr.Key == "service.name" && attr.Value.GetStringValue() == "webshotd" {
			foundService = true
		}
	}

	if !foundService || len(resource.ScopeSpans) != 1 || len(resource.ScopeSpans[0].Spans) != 2 {
		t.Fatalf("missing webshotd service name or spans: %v", resource)
	}

	spans := resource.ScopeSpans[0].Spans
	if spans[0].Name != "child" || spans[1].Name != "parent" ||
		!bytes.Equal(spans[0].TraceId, spans[1].TraceId) ||
		!bytes.Equal(spans[0].ParentSpanId, spans[1].SpanId) {
		t.Fatalf("broken exported ancestry: %v", spans)
	}
}

func TestContinueAndLogCorrelation(t *testing.T) {
	t.Parallel()
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	t.Cleanup(func() {
		_ = provider.Shutdown(context.Background())
	})
	request, cancelRequest := context.WithCancel(t.Context())
	request, parent := provider.Tracer("test").Start(request, "request")
	lifetime, cancelLifetime := context.WithCancel(t.Context())
	defer cancelLifetime()

	job, child := provider.Tracer("test").Start(Continue(lifetime, request), "job")
	parent.End()
	cancelRequest()

	if job.Err() != nil {
		t.Fatal("request cancellation reached the async job")
	}

	var buffer bytes.Buffer
	logger := slog.New(LogHandler{Handler: slog.NewJSONHandler(&buffer, nil)}).With(
		"operation",
		"test",
	)
	logger.ErrorContext(job, "failed")
	var entry map[string]any

	if err := json.Unmarshal(buffer.Bytes(), &entry); err != nil {
		t.Fatal(err)
	}

	if entry["trace_id"] != child.SpanContext().TraceID().String() ||
		entry["span_id"] != child.SpanContext().SpanID().String() || entry["operation"] != "test" {
		t.Fatalf("missing log correlation: %s", buffer.Bytes())
	}

	cancelLifetime()
	if !errors.Is(job.Err(), context.Canceled) {
		t.Fatal("service cancellation did not reach job")
	}

	End(child, errors.New("sensitive URL and SQL values"))
	spans := recorder.Ended()
	if len(spans) != 2 || spans[1].Parent().SpanID() != parent.SpanContext().SpanID() ||
		spans[1].Status().Code != codes.Error || spans[1].Status().Description != "operation failed" {
		t.Fatalf("unexpected job span: %v", spans)
	}
}

func TestDisabledTracing(t *testing.T) {
	t.Parallel()
	c := config.Defaults()
	provider, err := New(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}

	defer provider.Shutdown(context.Background())

	remote := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    trace.TraceID{1},
		SpanID:     trace.SpanID{1},
		TraceFlags: trace.FlagsSampled,
		Remote:     true,
	})
	_, span := provider.Tracer("test").Start(
		trace.ContextWithRemoteSpanContext(t.Context(), remote),
		"disabled",
	)
	defer span.End()

	if span.IsRecording() || span.SpanContext().IsSampled() {
		t.Fatal("disabled tracing recorded a sampled remote parent")
	}
}
