package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/seriouscoder43/webshot/internal/config"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestHTTPTracing(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		status int
		panic  bool
	}{
		{
			name:   "success",
			status: 204,
		},
		{
			name:   "client error",
			status: 403,
		},
		{
			name:   "server error",
			status: 503,
		},
		{
			name:   "panic",
			status: 500,
			panic:  true,
		},
	} {
		t.Run(
			tc.name,
			func(t *testing.T) {
				t.Parallel()
				recorder := tracetest.NewSpanRecorder()
				provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
				defer provider.Shutdown(context.Background())

				svc := &Service{
					Config: config.Defaults(),
					tracer: provider.Tracer("test"),
				}
				mux := http.NewServeMux()
				mux.HandleFunc(
					"GET /jobs/{id}",
					func(
						w http.ResponseWriter,
						r *http.Request,
					) {
						if tc.panic {
							panic("test panic")
						}

						if r.PathValue("id") != "private-id" {
							t.Error("tracing changed route matching")
						}

						w.WriteHeader(tc.status)
					},
				)
				r := httptest.NewRequest("GET", "/jobs/private-id?token=secret", nil)
				r.Header.Set(
					"traceparent",
					"00-0123456789abcdef0123456789abcdef-0123456789abcdef-01",
				)
				response := httptest.NewRecorder()
				svc.middleware("public", mux).ServeHTTP(response, r)
				spans := recorder.Ended()
				if len(spans) != 1 {
					t.Fatalf("spans: %v", spans)
				}

				span := spans[0]
				if span.Name() != "GET /jobs/{id}" || span.Parent().SpanID().String() != "0123456789abcdef" ||
					span.SpanContext().TraceID().String() != "0123456789abcdef0123456789abcdef" {
					t.Fatalf("incorrect route or propagation: %v", span)
				}

				if response.Code != tc.status || (span.Status().Code == codes.Error) != (tc.status >= 500) {
					t.Fatalf("HTTP/span status: %d / %v", response.Code, span.Status())
				}

				foundStatus := false

				for _, attr := range span.Attributes() {
					if attr.Key == "http.response.status_code" && attr.Value.AsInt64() == int64(tc.status) {
						foundStatus = true
					}

					if strings.Contains(attr.Value.String(), "private-id") || strings.Contains(attr.Value.String(), "secret") {
						t.Fatalf("request data leaked into span: %v", attr)
					}
				}

				if !foundStatus {
					t.Fatal("missing response status")
				}
			},
		)
	}
}
