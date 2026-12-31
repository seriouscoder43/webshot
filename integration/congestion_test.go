//go:build integration

package integration

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/seriouscoder43/webshot/internal/api/common"
	"github.com/seriouscoder43/webshot/internal/capture"
	"github.com/seriouscoder43/webshot/internal/remote"
	"github.com/seriouscoder43/webshot/internal/service"
	"github.com/seriouscoder43/webshot/internal/store"
	"github.com/seriouscoder43/webshot/internal/store/sharedstate"
	"go.opentelemetry.io/otel/trace/noop"
)

// The tests issue attempt tokens directly. Keep live attempts alone while
// webshotd processes saved results and releases finished reservations.
type resultCrawler struct{ *remote.Runner }

func (resultCrawler) Reconcile(context.Context, []store.Reservation) ([]uuid.UUID, error) {
	return nil, nil
}

func (r resultCrawler) Cleanup(ctx context.Context, id uuid.UUID) (bool, error) {
	// Keep the metadata read that precedes Pod deletion in Runner.Cleanup.
	a, err := r.DB.Attempt(ctx, id)
	return a.Revoked, err
}

func checkMetrics(t *testing.T, reg prometheus.Gatherer, lines ...string) {
	t.Helper()
	w := httptest.NewRecorder()
	promhttp.HandlerFor(reg, promhttp.HandlerOpts{}).ServeHTTP(w, httptest.NewRequest("GET", "/service/monitor", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("scrape: %d %s", w.Code, w.Body)
	}
	for _, line := range lines {
		if !strings.Contains(w.Body.String(), "\n"+line+"\n") {
			t.Errorf("missing metric %q", line)
		}
	}
}

type resultMetrics struct {
	unfinished, oldest, waitSum, uploadWaitSum float64
	waiting                                    float64
	pauses                                     float64
	waits, queued                              uint64
}

func sampleResults(t *testing.T, reg prometheus.Gatherer) resultMetrics {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var result resultMetrics
	for _, f := range families {
		switch f.GetName() {
		case "capture_scheduling_pauses_total":
			result.pauses = f.Metric[0].GetCounter().GetValue()
		case "capture_result_uploads_waiting":
			result.waiting = f.Metric[0].GetGauge().GetValue()
		case "capture_results_unfinished":
			result.unfinished = f.Metric[0].GetGauge().GetValue()
		case "capture_oldest_result_age_seconds":
			result.oldest = f.Metric[0].GetGauge().GetValue()
		case "capture_result_wait_seconds":
			hist := f.Metric[0].GetHistogram()
			result.waitSum, result.waits = hist.GetSampleSum(), hist.GetSampleCount()
		case "capture_result_upload_wait_seconds":
			hist := f.Metric[0].GetHistogram()
			result.uploadWaitSum, result.queued = hist.GetSampleSum(), hist.GetSampleCount()
		}
	}
	return result
}

// Pause at EOF to keep the request active after its bytes have been counted.
type pausedEOF struct {
	ready  chan<- struct{}
	resume <-chan struct{}
}

func (p pausedEOF) Read([]byte) (int, error) {
	p.ready <- struct{}{}
	<-p.resume
	return 0, io.EOF
}

func serveCapture(t *testing.T, h http.Handler, method, path, token string, body io.Reader) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, body)
	req.Header.Set("Authorization", "Bearer "+token)
	return captureAPI.serve(t, h, req)
}

func holdUploads(t *testing.T, h http.Handler, attempts []store.Attempt, data []byte) func() {
	t.Helper()
	ready := make(chan struct{}, len(attempts))
	resume := make(chan struct{})
	var wg sync.WaitGroup
	release := sync.OnceFunc(func() {
		close(resume)
		wg.Wait()
	})
	t.Cleanup(release)
	for _, a := range attempts {
		wg.Go(func() {
			body := io.MultiReader(bytes.NewReader(data), pausedEOF{ready, resume})
			w := serveCapture(t, h, "PUT", "/v1/result", a.Token, body)
			if w.Code != http.StatusNoContent {
				t.Errorf("concurrent upload: %d %s", w.Code, w.Body)
			}
		})
	}
	timeout := time.After(5 * time.Second)
	for range attempts {
		select {
		case <-ready:
		case <-timeout:
			t.Fatal("uploads did not start")
		}
	}
	return release
}

func waitForQueuedUploads(t *testing.T, reg prometheus.Gatherer, want int) {
	t.Helper()
	for until := time.Now().Add(5 * time.Second); time.Now().Before(until); {
		families, err := reg.Gather()
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range families {
			if f.GetName() == "capture_result_uploads_waiting" && f.Metric[0].GetGauge().GetValue() == float64(want) {
				return
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("did not observe %d queued uploads", want)
}

func TestCaptureRequestBurst(t *testing.T) {
	db, c := database(t)
	r := &remote.Runner{Config: c, DB: db, CaptureConfig: capture.Config{ProxyURL: "http://127.0.0.1:8083"}}
	reg := prometheus.NewRegistry()
	h := r.Handler(reg)
	var attempts [12]store.Attempt
	for i := range attempts {
		attempts[i] = gatewayAttempt(t, db)
	}
	b, err := json.Marshal(captureResult(mustLink(t, attempts[0].Link)))
	if err != nil {
		t.Fatal(err)
	}

	release := holdUploads(t, h, attempts[:2], b)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer release()
	for _, a := range attempts[2:11] {
		wg.Go(func() {
			w := serveCapture(t, h, "PUT", "/v1/result", a.Token, bytes.NewReader(b))
			if w.Code != http.StatusNoContent {
				t.Errorf("queued upload: %d %s", w.Code, w.Body)
			}
		})
	}
	waitForQueuedUploads(t, reg, 9)
	checkMetrics(t, reg, "capture_requests_in_flight 11", "capture_result_uploads_in_flight 2",
		fmt.Sprintf("capture_result_upload_bytes_in_flight %d", 2*len(b)))

	// A waiting attempt owns its request slot. Another Pod can still make
	// progress while both upload slots are occupied.
	token := attempts[11].Token
	for _, tc := range []struct {
		method, path, token, body string
		want                      int
	}{
		{"GET", "/v1/assignment", token, "", 200},
		{"POST", "/v1/policy", token, `{"link":"test-target"}`, 200},
		{"POST", "/v1/policy", token, "{", 400},
		{"POST", "/v1/policy", token, `{"link":"127.0.0.1"}`, 400},
		{"GET", "/v1/assignment", attempts[0].Token, "", 429},
		{"POST", "/v1/policy", attempts[2].Token, `{"link":"test-target"}`, 429},
		{"PUT", "/v1/result", attempts[0].Token, "", 409},
		{"PUT", "/v1/result", attempts[2].Token, "", 409},
		{"PUT", "/v1/result", strings.Repeat("x", 64), "", 401},
	} {
		w := serveCapture(t, h, tc.method, tc.path, tc.token, strings.NewReader(tc.body))
		if w.Code != tc.want {
			t.Fatalf("%s during burst: %d %s, want %d", tc.path, w.Code, w.Body, tc.want)
		}
	}
	checkMetrics(t, reg, "capture_result_uploads_waiting 9",
		`capture_requests_total{admission="rejected",operation="assignment"} 1`,
		`capture_requests_total{admission="rejected",operation="policy"} 1`,
		`capture_requests_total{admission="rejected",operation="result"} 2`)
	release()
	wg.Wait()

	if w := serveCapture(t, h, "PUT", "/v1/result", token, strings.NewReader("{")); w.Code != http.StatusBadRequest {
		t.Fatalf("truncated upload: %d %s", w.Code, w.Body)
	}
	if w := serveCapture(t, h, "PUT", "/v1/result", token, bytes.NewReader(b)); w.Code != http.StatusNoContent {
		t.Fatalf("result after burst: %d %s", w.Code, w.Body)
	}
	checkMetrics(t, reg, "capture_requests_in_flight 0", "capture_result_uploads_in_flight 0",
		"capture_result_upload_bytes_in_flight 0", "capture_result_uploads_waiting 0",
		"capture_result_upload_wait_seconds_count 9", `capture_requests_total{admission="admitted",operation="result"} 13`)

	// A fresh replica must see the wait accumulated before it started.
	if _, err := db.Shared.Exec(t.Context(), "update capture_attempt set result_submitted_at = result_submitted_at - interval '5 seconds'"); err != nil {
		t.Fatal(err)
	}
	s := service.New(t.Context(), c, db, &objects{data: make(map[uuid.UUID][]byte)}, resultCrawler{r}, noop.NewTracerProvider().Tracer("test"))
	defer s.Stop()
	for _, a := range attempts {
		if j := terminal(t, &fixture{db: db}, a.JobID); j.Status != "succeeded" {
			t.Fatalf("job after burst: %+v", j)
		}
	}
	s.Stop()
	checkMetrics(t, s.Registry, "capture_results_unfinished 0", "capture_oldest_result_age_seconds 0",
		"capture_scheduling_pauses_total 1",
		"capture_results_processing 0", "capture_result_wait_seconds_count 12", `capture_result_wait_seconds_bucket{le="5"} 0`)
}

type observedCrawler struct {
	resultCrawler
	passes chan []store.Reservation
}

func (c observedCrawler) Reconcile(ctx context.Context, live []store.Reservation) ([]uuid.UUID, error) {
	select {
	case c.passes <- live:
	case <-ctx.Done():
	}
	return nil, nil
}

func TestDispatchDuringQueuedUpload(t *testing.T) {
	ctx := t.Context()
	db, c := database(t)
	r := &remote.Runner{Config: c, DB: db}
	reg := prometheus.NewRegistry()
	h := r.Handler(reg)
	body, err := json.Marshal(captureResult(mustLink(t, "test-target")))
	if err != nil {
		t.Fatal(err)
	}
	attempts := []store.Attempt{gatewayAttempt(t, db), gatewayAttempt(t, db), gatewayAttempt(t, db)}
	release := holdUploads(t, h, attempts[:2], body)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer release()
	wg.Go(func() {
		w := serveCapture(t, h, "PUT", "/v1/result", attempts[2].Token, bytes.NewReader(body))
		if w.Code != http.StatusNoContent {
			t.Errorf("queued upload: %d %s", w.Code, w.Body)
		}
	})
	waitForQueuedUploads(t, reg, 1)

	create := func() *store.Job {
		t.Helper()
		job, _, err := db.CreateJob(ctx, mustLink(t, "example.com"), 0, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		return job
	}
	// A restart left a reservation without a Pod request.
	reserved := create()
	staged, err := db.Stage(ctx)
	if err != nil || staged == nil || staged.JobID != reserved.ID {
		t.Fatalf("stage: %v %v", staged, err)
	}
	fresh, expired := create(), create()
	if _, err := db.Shared.Exec(ctx, "update crawl_job set deadline = now() where id = $1", expired.ID); err != nil {
		t.Fatal(err)
	}
	crawler := observedCrawler{resultCrawler{r}, make(chan []store.Reservation)}
	s := service.New(ctx, c, db, &objects{data: make(map[uuid.UUID][]byte)}, crawler, noop.NewTracerProvider().Tracer("test"))
	defer s.Stop()
	next := func() []store.Reservation {
		t.Helper()
		select {
		case live := <-crawler.passes:
			return live
		case <-time.After(5 * time.Second):
			t.Fatal("dispatch stalled")
			return nil
		}
	}
	if live := next(); len(live) != 3 {
		t.Fatalf("expected only the three running captures during the pause: %+v", live)
	}
	// Another replica requests the Pod. Reconcile it even during the pause.
	_, err = sharedstate.New(db.Shared).SetCaptureCreationIntent(ctx, sharedstate.SetCaptureCreationIntentParams{
		AttemptID:         staged.AttemptID,
		CreationRequested: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if live := next(); len(live) != 4 || live[3].JobID != reserved.ID || !live[3].CreationRequested {
		t.Fatalf("missed the outstanding Pod request: %+v", live)
	}
	if err := startTestAttempt(ctx, db, reserved.ID, reserved.Deadline); err != nil {
		t.Fatal(err)
	}
	if live := next(); len(live) != 4 || live[3].Status != "running" {
		t.Fatalf("expected four running captures during the pause: %+v", live)
	}
	if _, err := db.Attempt(ctx, fresh.ID); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("reserved a new job during the pause: %v", err)
	}
	if j := terminal(t, &fixture{db: db}, expired.ID); j.Status != "failed" || j.StartedAt != nil {
		t.Fatalf("job did not expire while paused: %+v", j)
	}
	checkMetrics(t, s.Registry, "capture_pending_pod_limit 0", "capture_scheduling_pauses_total 1")
	release()
	wg.Wait()
	for until := time.Now().Add(5 * time.Second); time.Now().Before(until); {
		live := next()
		if len(live) != 2 || live[0].JobID != reserved.ID || live[1].JobID != fresh.ID {
			continue
		}
		if a, err := db.Attempt(ctx, fresh.ID); err != nil || !a.JobDeadline.Equal(fresh.Deadline) {
			t.Fatalf("deadline changed on resume: %v %v", a.JobDeadline, err)
		}
		if ok, _ := db.FinishedJobs(); ok == uint64(len(attempts)) {
			checkMetrics(t, s.Registry, "capture_pending_pod_limit 1", "capture_scheduling_pauses_total 1")
			return
		}
	}
	t.Fatal("dispatch did not resume and finish the uploads")
}

func TestQueuedUploadCancellation(t *testing.T) {
	db, c := database(t)
	b, err := json.Marshal(captureResult(mustLink(t, "test-target")))
	if err != nil {
		t.Fatal(err)
	}
	for _, reason := range []string{"canceled", "expired", "revoked"} {
		t.Run(reason, func(t *testing.T) {
			r := &remote.Runner{Config: c, DB: db}
			reg := prometheus.NewRegistry()
			h := r.Handler(reg)
			release := holdUploads(t, h, []store.Attempt{gatewayAttempt(t, db), gatewayAttempt(t, db)}, b)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			a := gatewayAttempt(t, db)
			if reason == "expired" {
				if _, err := db.Shared.Exec(ctx, "update capture_attempt set deadline = now() + interval '1 second' where attempt_id = $1", a.AttemptID); err != nil {
					t.Fatal(err)
				}
			}
			body := bytes.NewReader(b)
			req := httptest.NewRequestWithContext(ctx, "PUT", "/v1/result", body)
			req.Header.Set("Authorization", "Bearer "+a.Token)
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				done <- captureAPI.serve(t, h, req)
			}()
			waitForQueuedUploads(t, reg, 1)
			switch reason {
			case "canceled":
				cancel()
			case "revoked":
				if err := db.Revoke(ctx, a.JobID); err != nil {
					t.Fatal(err)
				}
				release()
			}
			var w *httptest.ResponseRecorder
			select {
			case w = <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("queued request did not end")
			}
			if w.Code != http.StatusConflict || body.Len() != len(b) {
				t.Fatalf("queued request: %d, read %d bytes", w.Code, len(b)-body.Len())
			}
			saved, err := db.AttemptWithResult(t.Context(), a.JobID)
			if err != nil || len(saved.Result) != 0 {
				t.Fatalf("queued upload stored %d bytes: %v", len(saved.Result), err)
			}
			if reason == "canceled" {
				w := serveCapture(t, h, "POST", "/v1/policy", a.Token, strings.NewReader(`{"link":"test-target"}`))
				if w.Code != http.StatusOK {
					t.Fatalf("canceled request retained slot: %d", w.Code)
				}
			}
			release()
			checkMetrics(t, reg, "capture_requests_in_flight 0", "capture_result_uploads_waiting 0",
				"capture_result_uploads_in_flight 0", "capture_result_upload_wait_seconds_count 1")
		})
	}
}

func TestStalledUploadReleasesSlotAtAttemptDeadline(t *testing.T) {
	db, c := database(t)
	r := &remote.Runner{Config: c, DB: db}
	reg := prometheus.NewRegistry()
	server := httptest.NewServer(r.Handler(reg))
	defer server.Close()
	conn, err := net.DialTimeout("tcp", server.Listener.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}

	// Send one byte and leave the connection open. No client-side cancellation
	// or server-wide timeout can free the upload slot before the attempt ends.
	a := runningAttempt(t, db, time.Second)
	if _, err := fmt.Fprintf(conn, "PUT /v1/result HTTP/1.1\r\nHost: localhost\r\nAuthorization: Bearer %s\r\nContent-Length: 100\r\n\r\n{", a.Token); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("PUT", "/v1/result", nil)
	resp, err := http.ReadResponse(bufio.NewReader(conn), req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if err := captureAPI.validate(req, resp); err != nil {
		t.Fatalf("stalled upload: %v", err)
	}
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("stalled upload: %s", resp.Status)
	}
	checkMetrics(t, reg, "capture_requests_in_flight 0", "capture_result_uploads_in_flight 0",
		"capture_result_upload_bytes_in_flight 0")
}

func TestAPIRejectionReasons(t *testing.T) {
	db, c := database(t)
	c.MaxRequests = 1
	r := &remote.Runner{Config: c, DB: db}
	s := service.New(t.Context(), c, db, &objects{}, resultCrawler{r}, noop.NewTracerProvider().Tracer("test"))
	defer s.Stop()
	public, admin := s.Handlers()
	checkRejection := func(api contract, h http.Handler, req *http.Request, message string) {
		t.Helper()
		w := api.serve(t, h, req)
		if w.Code != http.StatusTooManyRequests || decode[common.ErrorEnvelope](t, w.Body.Bytes()).Error.Message != message {
			t.Errorf("%s %s: got %d %s, want 429 %q", req.Method, req.URL.Path, w.Code, w.Body, message)
		}
	}

	type operation struct{ method, path string }
	checkLimit := func(api contract, h http.Handler, operations []operation) {
		t.Helper()
		// Hold the listener's only slot with a POST blocked on its body.
		ready, resume := make(chan struct{}, 1), make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			req := httptest.NewRequest("POST", operations[0].path, pausedEOF{ready, resume})
			api.serve(t, h, req)
		}()
		defer func() {
			close(resume)
			<-done
		}()
		select {
		case <-ready:
		case <-time.After(5 * time.Second):
			t.Fatal("API did not start reading the request")
		}
		for _, op := range operations {
			checkRejection(api, h, httptest.NewRequest(op.method, op.path, nil), "too many requests")
		}
	}
	checkLimit(publicAPI, public, []operation{
		{"POST", "/v1/capture"},
		{"GET", "/v1/capture?link=example.com"},
		{"GET", "/v1/capture/prefix?prefix=example.com"},
		{"GET", "/v1/capture/jobs/" + uuid.New().String()},
		{"GET", "/v1/capture/" + uuid.New().String()},
	})
	checkLimit(adminAPI, admin, []operation{
		{"POST", "/v1/denylist/check"},
		{"POST", "/v1/denylist/deny-and-purge"},
		{"POST", "/v1/allowlist/check"},
		{"POST", "/v1/allowlist/add"},
		{"POST", "/v1/allowlist/remove"},
	})
	_, err := db.Shared.Exec(t.Context(), `
		insert into crawl_job (id, link, status, deadline)
		select gen_random_uuid(), 'test-target', 'pending', now() + interval '1 minute'
		from generate_series(1, 200)`)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/v1/capture", strings.NewReader(`{"link":"example.com"}`))
	checkRejection(publicAPI, public, req, "capture queue is full")
	checkMetrics(t, s.Registry, `api_requests_rejected_total{limit="admin"} 5`,
		`api_requests_rejected_total{limit="public"} 5`, `api_requests_rejected_total{limit="capture_queue"} 1`)
}
