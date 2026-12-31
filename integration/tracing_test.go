//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/seriouscoder43/webshot/internal/api"
	"github.com/seriouscoder43/webshot/internal/archive"
	"github.com/seriouscoder43/webshot/internal/link"
	"github.com/seriouscoder43/webshot/internal/service"
	"github.com/seriouscoder43/webshot/internal/storage"
	"github.com/seriouscoder43/webshot/internal/store"
	"github.com/seriouscoder43/webshot/internal/testsupport"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// Scheduling runs outside the submission trace. Check the statement names
// across all traces from the worker and both database pools.
func checkQuerySpans(t *testing.T, spans []sdktrace.ReadOnlySpan) {
	t.Helper()
	want := map[string]string{
		"check_allowlist_prefix":          "shared_state_db",
		"check_denylist_prefix":           "shared_state_db",
		"select_latest_crawl_job_by_link": "shared_state_db",
		"select_crawl_job":                "shared_state_db",
		"select_attempt":                  "shared_state_db",
		"select_reserved_attempts":        "shared_state_db",
		"insert_attempt":                  "shared_state_db",
		"lock_capture_attempt":            "shared_state_db",
		"select_capture_by_link_hash":     "capture_meta_db",
		"insert_capture":                  "capture_meta_db",
	}
	for _, span := range spans {
		name, ok := strings.CutPrefix(span.Name(), "postgresql.")
		if !ok || want[name] == "" {
			continue
		}
		attrs := attribute.NewSet(span.Attributes()...)
		summary, _ := attrs.Value("db.query.summary")
		database, _ := attrs.Value("db.namespace")
		if summary.AsString() != name || database.AsString() != want[name] {
			t.Errorf("%s has summary %q and database %q", span.Name(), summary.AsString(), database.AsString())
		}
		delete(want, name)
	}
	if len(want) > 0 {
		t.Errorf("missing query spans: %v", want)
	}
}

func TestAsyncJobTracing(t *testing.T) {
	t.Parallel()

	for _, outcome := range []string{"success", "canceled", "panic"} {
		t.Run(
			outcome,
			func(t *testing.T) {
				t.Parallel()
				_, c := database(t)
				recorder := tracetest.NewSpanRecorder()
				provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
				defer provider.Shutdown(context.Background())

				tracer := provider.Tracer("test")
				db, err := store.Open(t.Context(), c, tracer)
				if err != nil {
					t.Fatal(err)
				}

				defer db.Close()

				endpoint := httptest.NewServer(http.HandlerFunc(func(
					w http.ResponseWriter,
					r *http.Request,
				) {
					w.WriteHeader(http.StatusOK)
				}))
				defer endpoint.Close()

				c.S3.Endpoint = endpoint.URL
				c.S3.CredentialsFile = filepath.Join(t.TempDir(), "credentials.json")

				if err := testsupport.WriteS3Credentials(
					c.S3.CredentialsFile,
					"test",
					"secret",
					"session",
					time.Now().Add(time.Hour),
				); err != nil {
					t.Fatal(err)
				}

				objects := storage.New(c, tracer)

				entered := make(chan struct{})
				release := make(chan struct{})
				crawl := captureFunc(func(
					ctx context.Context,
					_ link.Link,
				) (archive.Result, error) {
					close(entered)

					select {
					case <-ctx.Done():
						return archive.Result{}, ctx.Err()
					case <-release:
					}

					if ctx.Err() != nil {
						return archive.Result{}, errors.New("submission cancellation reached crawler")
					}

					if outcome == "panic" {
						panic("test crawler panic")
					}

					return archive.Result{
						WACZ:      []byte("archive"),
						Hash:      make([]byte, 32),
						ReplayURL: "https://example.com/private-page",
					}, nil
				})
				worker := testCrawler{crawl, db, c.Crawler.RunTimeout + c.Crawler.Overhead}
				svc := service.New(t.Context(), c, db, objects, worker, tracer)
				defer svc.Stop()

				public, _ := svc.Handlers()
				server := httptest.NewServer(public)
				defer server.Close()

				requestCtx, cancelRequest := context.WithCancel(t.Context())
				defer cancelRequest()

				req, err := http.NewRequestWithContext(
					requestCtx,
					"POST",
					server.URL+"/v1/capture",
					bytes.NewBufferString(`{"link":"example.com/private-page"}`),
				)
				if err != nil {
					t.Fatal(err)
				}

				req.Header.Set(
					"traceparent",
					"00-0123456789abcdef0123456789abcdef-0123456789abcdef-01",
				)
				client := server.Client()
				client.Transport = validatingTransport{client.Transport, publicAPI}
				response, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}

				var job api.CaptureJob
				err = json.UnmarshalRead(response.Body, &job)
				response.Body.Close()
				cancelRequest()
				if err != nil || response.StatusCode != 202 {
					t.Fatalf("submission: %d %v", response.StatusCode, err)
				}

				select {
				case <-entered:
				case <-time.After(5 * time.Second):
					t.Fatal("job did not start")
				}

				if outcome == "canceled" {
					svc.Stop()
				} else {
					close(release)
					terminal(t, &fixture{db: db}, job.Uuid)
					svc.Stop()
				}

				stored, err := db.Job(t.Context(), job.Uuid)
				if err != nil || (stored.Status == "succeeded") != (outcome == "success") {
					t.Fatalf("job outcome: %+v %v", stored, err)
				}

				byName := map[string]sdktrace.ReadOnlySpan{}

				for _, span := range recorder.Ended() {
					if span.SpanContext().TraceID().String() != "0123456789abcdef0123456789abcdef" {
						continue
					}

					byName[span.Name()] = span

					for _, attr := range span.Attributes() {
						if strings.Contains(attr.Value.String(), "private-page") || strings.Contains(attr.Value.String(), "secret") {
							t.Fatalf("sensitive query data in trace: %v", attr)
						}
					}
				}

				for _, name := range []string{
					"POST /v1/capture",
					"capture.job",
					"capture.browser",
					"capture.wait",
					"postgresql.insert_crawl_job",
					"postgresql.acquire",
				} {
					if byName[name] == nil {
						t.Fatalf("missing %s in trace", name)
					}
				}

				requestSpan, jobSpan := byName["POST /v1/capture"], byName["capture.job"]
				if jobSpan.Parent().SpanID() != requestSpan.SpanContext().SpanID() ||
					byName["postgresql.insert_crawl_job"].Parent().SpanID() != requestSpan.SpanContext().SpanID() {
					t.Fatal("job or submission query lost request ancestry")
				}

				if (jobSpan.Status().Code == codes.Error) != (outcome != "success") {
					t.Fatalf("incorrect job span status: %v", jobSpan.Status())
				}

				finalization := "postgresql.update_crawl_job_failed"

				if outcome == "success" {
					checkQuerySpans(t, recorder.Ended())
					finalization = "postgresql.update_crawl_job_succeeded"

					if byName["s3.PutObject"] == nil || byName["s3.PutObject"].Parent().SpanID() != jobSpan.SpanContext().SpanID() {
						t.Fatal("S3 upload lost job ancestry")
					}
				}

				if byName[finalization] == nil || byName[finalization].Parent().SpanID() != jobSpan.SpanContext().SpanID() {
					t.Fatal("terminal update lost trace after cancellation")
				}

				if len(recorder.Started()) != len(recorder.Ended()) {
					t.Fatal("operation left spans unfinished")
				}
			},
		)
	}
}
