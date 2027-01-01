//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/seriouscoder43/webshot/internal/api"
	"github.com/seriouscoder43/webshot/internal/archive"
	"github.com/seriouscoder43/webshot/internal/capture"
	"github.com/seriouscoder43/webshot/internal/kube"
	"github.com/seriouscoder43/webshot/internal/link"
	"github.com/seriouscoder43/webshot/internal/remote"
	"github.com/seriouscoder43/webshot/internal/service"
	"github.com/seriouscoder43/webshot/internal/store"
	"github.com/seriouscoder43/webshot/internal/store/sharedstate"
	"go.opentelemetry.io/otel/trace/noop"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

type queuedCapture struct {
	runner *remote.Runner
	job    *store.Job

	mu                             sync.Mutex
	pod                            corev1.Pod
	creates, deletes, secretWrites int
	secretName, secretToken        string
	failSecretDelete               bool
}

func TestBrowserLinkPolicy(t *testing.T) {
	t.Parallel()
	db, c := database(t)
	a := gatewayAttempt(t, db)
	runner := remote.Runner{Config: c, DB: db}
	server := httptest.NewServer(runner.Handler(prometheus.NewRegistry()))
	defer server.Close()
	client, err := capture.NewClient(server.URL, a.Token)
	if err != nil {
		t.Fatal(err)
	}
	client.HTTP.Transport = validatingTransport{client.HTTP.Transport, captureAPI}
	if err := db.AddPrefix(t.Context(), mustLink(t, "test-target/café/icons"), false); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		path string
		deny bool
	}{
		{"/cafe\u0301//icons/logo.svg?next=//", true},
		{"/café/icons-extra", false},
	} {
		req, err := link.ParseRequest("https://test-target" + tc.path)
		if err != nil {
			t.Fatal(err)
		}
		reason, err := client.Policy(t.Context(), req.Link, false)
		if err != nil || (reason != "") != tc.deny {
			t.Fatalf("policy for %q = %q, %v", tc.path, reason, err)
		}
	}
}

func newQueuedCapture(t *testing.T) *queuedCapture {
	t.Helper()
	db, c := database(t)
	job, _, err := db.CreateJob(t.Context(), mustLink(t, "example.com"), 0, c.Crawler.JobTimeout())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Stage(t.Context()); err != nil {
		t.Fatal(err)
	}
	f := &queuedCapture{job: job}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		name := filepath.Base(req.URL.Path)
		kind := filepath.Base(filepath.Dir(req.URL.Path))
		switch {
		case req.Method == "GET" && name == "pods":
			var pods corev1.PodList
			if f.pod.UID != "" {
				pods.Items = append(pods.Items, f.pod)
			}
			_ = json.MarshalWrite(w, &pods)
		case req.Method == "POST" && name == "pods":
			if err := json.UnmarshalRead(req.Body, &f.pod); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			f.creates++
			f.pod.UID = types.UID(fmt.Sprintf("pod-%d", f.creates))
			f.pod.Status.Phase = "Pending"
			_ = json.MarshalWrite(w, f.pod)
		case req.Method == "GET" && kind == "pods" && name == f.pod.Name:
			_ = json.MarshalWrite(w, f.pod)
		case req.Method == "DELETE" && kind == "pods" && name == f.pod.Name:
			var options metav1.DeleteOptions
			if err := json.UnmarshalRead(req.Body, &options); err != nil ||
				options.Preconditions == nil || options.Preconditions.UID == nil || *options.Preconditions.UID != f.pod.UID ||
				options.GracePeriodSeconds == nil || *options.GracePeriodSeconds != 2 {
				t.Errorf("wrong Pod deletion precondition: %v %v", options, err)
				w.WriteHeader(http.StatusConflict)
				return
			}
			f.deletes++
		case req.Method == "PATCH" && kind == "pods" && name == f.pod.Name:
			f.pod = corev1.Pod{}
		case req.Method == "DELETE" && kind == "secrets":
			if f.failSecretDelete {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			if name == f.secretName {
				f.secretToken = ""
			}
		case req.Method == "POST" && name == "secrets":
			var secret corev1.Secret
			if err := json.UnmarshalRead(req.Body, &secret); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if secret.Name != f.pod.Name || secret.Type != corev1.SecretTypeOpaque ||
				secret.Immutable == nil || !*secret.Immutable || secret.StringData["egress-ca.crt"] == "" {
				t.Error("expected an immutable attempt Secret with the egress CA")
			}
			f.secretName = secret.Name
			f.secretToken = secret.StringData["token"]
			f.secretWrites++
			w.WriteHeader(http.StatusCreated)
		case req.Method == "GET" && kind == "secrets" && name == f.secretName && f.secretToken != "":
			_ = json.MarshalWrite(w, &corev1.Secret{Data: map[string][]byte{"token": []byte(f.secretToken)}})
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(api.Close)

	dir := t.TempDir()
	tokenPath, caPath := filepath.Join(dir, "token"), filepath.Join(dir, "egress-ca.crt")
	ca, _ := gatewayCertificate(t)
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Certificate[0]}), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tokenPath, []byte("webshotd-test"), 0600); err != nil {
		t.Fatal(err)
	}
	f.runner = &remote.Runner{
		Config: c,
		DB:     db,
		Kube: &kube.Client{
			HTTP: api.Client(),
			Config: capture.Config{
				API:         api.URL,
				Generation:  "first",
				Namespace:   "captures",
				TokenFile:   tokenPath,
				ProtocolURL: "http://127.0.0.1:8082",
				EgressCA:    caPath,
			},
		},
	}

	f.step(t)
	return f
}

func (f *queuedCapture) step(t *testing.T) {
	t.Helper()
	active, err := f.runner.DB.Active(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if ready, err := f.runner.Reconcile(t.Context(), active); err != nil || len(ready) != 0 {
		t.Fatalf("reconcile: %v %v", ready, err)
	}
}

func TestCaptureWaitsForKubeletBeforeStarting(t *testing.T) {
	f := newQueuedCapture(t)
	f.step(t) // It is still unscheduled.

	before, err := f.runner.DB.Attempt(t.Context(), f.job.ID)
	if err != nil || before.PodUID != "pod-1" || !before.Deadline.IsZero() {
		t.Fatalf("unscheduled Pod: %v %v", before.PodUID, err)
	}
	if acquired := f.runner.DB.Shared.Stat().AcquiredConns(); acquired != 0 {
		t.Fatalf("unscheduled Pod held %d database connections", acquired)
	}

	f.mu.Lock()
	writesWhileWaiting := f.secretWrites
	startedAt := f.job.CreatedAt.Add(time.Second).Truncate(time.Second)
	f.pod.Spec.NodeName = "capture-node"
	f.pod.Status.StartTime = new(metav1.NewTime(startedAt))
	f.mu.Unlock()
	if writesWhileWaiting != 0 {
		t.Fatal("webshotd issued the attempt Secret before Pod start")
	}
	f.step(t) // The kubelet reports Pod start and webshotd creates the attempt Secret.
	f.runner.Kube.Config.Generation = "second"
	f.step(t) // A running attempt must reuse the deadline and Secret across a rollout.

	after, err := f.runner.DB.Attempt(t.Context(), f.job.ID)
	want := f.job.CreatedAt.Add(f.runner.Config.Crawler.JobTimeout())
	if err != nil || !after.Deadline.Equal(want) {
		t.Fatalf("deadline = %s, want %s: %v", after.Deadline, want, err)
	}
	f.mu.Lock()
	granted := f.deletes == 0 && f.secretWrites == 1 && f.secretToken == after.Token
	f.mu.Unlock()
	if !granted {
		t.Fatal("expected one Secret containing the scheduled attempt's token")
	}
	if job, err := f.runner.DB.Job(t.Context(), f.job.ID); err != nil || job.Status != "running" {
		t.Fatalf("scheduled job: %v %v", job, err)
	}
}

func TestQueuedPodReplacement(t *testing.T) {
	for _, change := range []string{"generation", "runtime"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			f := newQueuedCapture(t)
			db := f.runner.DB
			before, err := db.Attempt(ctx, f.job.ID)
			if err != nil {
				t.Fatal(err)
			}
			snapshot, err := db.Active(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if change == "generation" {
				f.runner.Kube.Config.Generation = "second"
			} else {
				f.runner.Config.Crawler.Overhead -= 10 * time.Second
			}

			// Lose a response after deleting the old Pod. A fresh replica
			// must finish cleanup even though GET now returns 404.
			f.mu.Lock()
			f.failSecretDelete = true
			f.mu.Unlock()
			if _, err := f.runner.Reconcile(ctx, snapshot); err == nil {
				t.Fatal("expected interrupted replacement")
			}
			old, err := db.Attempt(ctx, f.job.ID)
			if err != nil || !old.Replacing || !old.Revoked || !old.Deadline.IsZero() || old.Status != "pending" {
				t.Fatalf("replacement intent was not saved: %v", err)
			}
			f.mu.Lock()
			f.failSecretDelete = false
			f.mu.Unlock()
			next := &remote.Runner{Config: f.runner.Config, DB: openTestStore(t, f.runner.Config), Kube: f.runner.Kube}
			var wg sync.WaitGroup
			for _, runner := range []*remote.Runner{f.runner, next} {
				wg.Go(func() {
					if _, err := runner.Reconcile(ctx, snapshot); err != nil {
						t.Error(err)
					}
				})
			}
			wg.Wait()
			if active, err := db.Active(ctx); err != nil || len(active) != 0 {
				t.Fatalf("retired Pod still reserved: %v %v", active, err)
			}
			if _, err := db.Stage(ctx); err != nil {
				t.Fatal(err)
			}
			f.runner = next
			f.step(t)
			after, err := db.Attempt(ctx, f.job.ID)
			if err != nil || after.Status != "pending" || after.AttemptID == before.AttemptID ||
				after.Token == before.Token || after.PodUID == before.PodUID || after.Revoked ||
				!after.JobDeadline.Equal(f.job.Deadline) || !after.Deadline.IsZero() {
				t.Fatalf("incorrect replacement for job %s: %v", f.job.ID, err)
			}
			if n, err := sharedstate.New(db.Shared).ConfirmCaptureTermination(ctx, old.AttemptID); err != nil || n != 0 {
				t.Fatalf("stale confirmation touched another Pod: %v", err)
			}
			if _, err := next.Reconcile(ctx, snapshot); err != nil {
				t.Fatal(err)
			}

			f.mu.Lock()
			valid := f.creates == 2 && f.deletes == 1 && f.secretWrites == 0 &&
				f.pod.Name == kube.Name(after.AttemptID) && next.Kube.Matches(&f.pod, next.Config.Crawler.JobTimeout())
			f.pod.Spec.NodeName = "capture-node"
			start := f.job.CreatedAt.Add(time.Second).Truncate(time.Second)
			f.pod.Status.StartTime = new(metav1.NewTime(start))
			f.mu.Unlock()
			if !valid {
				t.Fatal("unexpected Pod, Secret or replacement count")
			}
			f.step(t)
			running, err := db.Attempt(ctx, f.job.ID)
			want := f.job.Deadline
			if change == "runtime" {
				want = start.Add(next.Config.Crawler.JobTimeout())
			}
			if err != nil || !running.Deadline.Equal(want) {
				t.Fatalf("replacement deadline = %s, want %s: %v", running.Deadline, want, err)
			}
			if err := next.Kube.DeleteSecret(ctx, old); err != nil {
				t.Fatal(err)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.secretWrites != 1 || f.secretName != kube.Name(after.AttemptID) || f.secretToken != after.Token {
				t.Fatal("delayed cleanup affected the replacement Secret")
			}
		})
	}
}

func TestQueuedPodUIDMismatch(t *testing.T) {
	f := newQueuedCapture(t)
	f.runner.Kube.Config.Generation = "second"
	f.mu.Lock()
	f.pod.UID = "unexpected"
	f.mu.Unlock()
	active, err := f.runner.DB.Active(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.runner.Reconcile(t.Context(), active); err == nil {
		t.Fatal("accepted a different Pod with the same name")
	}
	job, err := f.runner.DB.Job(t.Context(), f.job.ID)
	if err != nil || job == nil || job.Status != "failed" || job.StartedAt != nil || job.FinishedAt == nil {
		t.Fatalf("job failed before startup: %+v %v", job, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deletes != 0 || f.secretWrites != 0 {
		t.Fatal("modified the unexpected Pod or granted it access")
	}
}

func TestPendingFailureTiming(t *testing.T) {
	t.Parallel()
	f := newQueuedCapture(t)
	lock := acquireAttemptLock(t, f.runner.DB, f.job.ID)
	duration, err := lock.Finish(t.Context(), nil, "crawler_failed", "capture failed")
	lock.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if duration != nil {
		t.Fatalf("pending job recorded %d ms of execution", *duration)
	}

	svc := newFixtureWithStore(t, f.runner.DB, f.runner.Config, nil)
	job := getPublic[api.CaptureJob](t, svc.public.URL, "/v1/capture/jobs/"+f.job.ID.String())
	if job.StartedAt != nil || job.FinishedAt == nil {
		t.Fatalf("unexpected timestamps for a job that never ran: %+v", job)
	}
}

func TestCompletionsBeforeStart(t *testing.T) {
	t.Parallel()
	f := newQueuedCapture(t)
	ctx := t.Context()
	db := f.runner.DB

	// Dispatch expires two unreserved jobs together, then discovers that
	// the queued Pod stopped before the worker could start.
	for range 2 {
		if _, _, err := db.CreateJob(ctx, mustLink(t, "expired.example"), 0, 0); err != nil {
			t.Fatal(err)
		}
	}
	f.mu.Lock()
	f.pod.Status.Phase = "Failed"
	f.mu.Unlock()

	s := service.New(ctx, f.runner.Config, db, &objects{}, f.runner, noop.NewTracerProvider().Tracer("test"))
	t.Cleanup(s.Stop)
	if job := terminal(t, &fixture{db: db}, f.job.ID); job.Status != "failed" || job.StartedAt != nil {
		t.Fatalf("queued job: %+v", job)
	}
	s.Stop()

	// Retrying either update must leave the counters unchanged.
	if err := db.ExpirePending(ctx); err != nil {
		t.Fatal(err)
	}
	lock := acquireAttemptLock(t, db, f.job.ID)
	_, err := lock.Finish(ctx, nil, "crawler_failed", "capture failed")
	lock.Unlock()
	if err == nil {
		t.Fatal("finished the same job twice")
	}

	_, admin := s.Handlers()
	server := httptest.NewServer(admin)
	defer server.Close()
	metrics := request(t, nil, server.URL, "GET", "/service/monitor", nil, http.StatusOK)
	if !bytes.Contains(metrics, []byte(`capture_jobs_finished_total{result="failed"} 3`+"\n")) {
		t.Error("expected three failed jobs")
	}
	if !bytes.Contains(metrics, []byte(`capture_jobs_timed_out_total{stage="pending"} 2`+"\n")) {
		t.Error("expected two pending timeouts")
	}
	if bytes.Contains(metrics, []byte(`capture_captures_total{result="failed"}`)) ||
		bytes.Contains(metrics, []byte(`capture_duration_ms_sum{result="failed"}`)) {
		t.Error("jobs that never ran affected execution metrics")
	}
}

func TestDispatchDuringKubernetesOutage(t *testing.T) {
	t.Parallel()
	f := newQueuedCapture(t)
	ctx := t.Context()
	db := f.runner.DB
	// One Pod waited too long, another capture already submitted its
	// result, and a third job still needs a Pod.
	if _, err := db.Shared.Exec(ctx, "update crawl_job set deadline = now()"); err != nil {
		t.Fatal(err)
	}
	saved, _ := submitCaptureResult(t, f.runner)
	if _, _, err := db.CreateJob(ctx, mustLink(t, "waiting.example"), 0, time.Minute); err != nil {
		t.Fatal(err)
	}

	// Hold both Pod listing and cleanup open until the jobs are finished.
	listing, cleanup := make(chan struct{}, 1), make(chan struct{}, 1)
	release := make(chan struct{})
	unavailable := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		entered := cleanup
		if filepath.Base(req.URL.Path) == "pods" {
			entered = listing
		}
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-req.Context().Done():
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer unavailable.Close()
	f.runner.Kube.Config.API = unavailable.URL
	s := service.New(
		ctx,
		f.runner.Config,
		db,
		&objects{data: make(map[uuid.UUID][]byte)},
		f.runner,
		noop.NewTracerProvider().Tracer("test"),
	)
	defer s.Stop()
	defer close(release)
	for _, entered := range []chan struct{}{listing, cleanup} {
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("expected Kubernetes listing and cleanup requests")
		}
	}
	done := terminal(t, &fixture{db: db}, f.job.ID)
	if done.Status != "failed" || done.Error == nil || done.Error.Error.Message != "capture timed out" {
		t.Fatalf("job waiting for capacity: %+v", done)
	}
	a, err := db.Attempt(ctx, done.ID)
	if err != nil || !a.Reserved || !a.Deadline.IsZero() {
		t.Fatalf("lost the pending reservation before cleanup: %v", err)
	}
	if done := terminal(t, &fixture{db: db}, saved.JobID); done.Status != "succeeded" {
		t.Fatalf("processing saved result during outage: %+v", done)
	}
}

func captureResult(l link.Link) capture.Result {
	return capture.Result{
		Startups: []capture.BrowserStartup{{Chromium: 0.2, Devtools: 0.05}},
		Exchange: archive.Exchange{
			SeedURL: l.URL(true),
			PageID:  uuid.New().String(),
			Title:   "recovered",
			Main: archive.Response{
				URL:        l.URL(true),
				Method:     "GET",
				Status:     200,
				StatusText: "OK",
				Headers:    map[string]string{"content-type": "text/html"},
				Body:       []byte("<p>recovered</p>"),
				Time:       time.Now(),
			},
		},
	}
}

func TestBrowserStartupMetrics(t *testing.T) {
	db, c := database(t)
	c.HTTPSOnly = false
	reg := prometheus.NewRegistry()
	h := (&remote.Runner{Config: c, DB: db}).Handler(reg)
	a := gatewayAttempt(t, db)
	result := captureResult(mustLink(t, a.Link))
	submit := func(want int) {
		t.Helper()
		data, err := json.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		w := serveCapture(t, h, "PUT", "/v1/result", a.Token, bytes.NewReader(data))
		if w.Code != want {
			t.Fatalf("upload status %d, want %d: %s", w.Code, want, w.Body)
		}
	}
	first := result.Startups[0]
	result.Startups = nil
	submit(http.StatusBadRequest)
	checkMetrics(t, reg,
		`capture_browser_startup_seconds_count{phase="chromium"} 0`,
		`capture_browser_startup_seconds_count{phase="devtools"} 0`)
	result.Startups = []capture.BrowserStartup{first, {Chromium: .3, Devtools: .075}}
	submit(http.StatusNoContent)
	submit(http.StatusUnauthorized)
	checkMetrics(t, reg,
		`capture_browser_startup_seconds_count{phase="chromium"} 2`,
		`capture_browser_startup_seconds_sum{phase="chromium"} 0.5`,
		`capture_browser_startup_seconds_count{phase="devtools"} 2`,
		`capture_browser_startup_seconds_sum{phase="devtools"} 0.125`)
	saved, err := db.AttemptWithResult(t.Context(), a.JobID)
	if err != nil || len(saved.Result) == 0 || bytes.Contains(saved.Result, []byte(`"startups"`)) {
		t.Fatalf("expected a stored result without startup data: %v", err)
	}
}

func submitCaptureResult(t *testing.T, r *remote.Runner) (store.Attempt, link.Link) {
	t.Helper()
	a := gatewayAttempt(t, r.DB)
	l := mustLink(t, a.Link)
	b, err := json.Marshal(captureResult(l))
	if err != nil {
		t.Fatal(err)
	}

	w := serveCapture(t, r.Handler(prometheus.NewRegistry()), "PUT", "/v1/result", a.Token, bytes.NewReader(b))
	if w.Code != http.StatusNoContent {
		t.Fatalf("submit result: %d %s", w.Code, w.Body)
	}

	a, err = r.DB.AttemptWithResult(t.Context(), a.JobID)
	if err != nil || !a.Revoked || len(a.Result) == 0 {
		t.Fatalf("accepted result: revoked=%v bytes=%d err=%v", a.Revoked, len(a.Result), err)
	}
	return a, l
}

func TestPersistedCaptureResultRecovery(t *testing.T) {
	db, c := database(t)
	r := &remote.Runner{
		Config: c,
		DB:     db,
	}
	a, l := submitCaptureResult(t, r)

	metadata, err := db.Attempt(t.Context(), a.JobID)
	if err != nil || metadata.AttemptID != a.AttemptID || !metadata.Revoked || metadata.Result != nil {
		t.Fatalf("cleanup metadata: attempt=%s revoked=%v bytes=%d err=%v",
			metadata.AttemptID, metadata.Revoked, len(metadata.Result), err)
	}

	// After a restart, webshotd can process the saved result without the Pod or a valid token.
	got, err := r.Capture(capture.WithJob(t.Context(), a.JobID), l)
	if err != nil || len(got.WACZ) == 0 {
		t.Fatalf("recovered result: %v", err)
	}

	for _, tc := range []struct {
		code, detail, message string
	}{
		{"timeout", "private endpoint", "capture timed out"},
		{"memory_limit", "private container ID", "capture exceeded RAM limit"},
		{"size_limit", "private path", "capture size limit exceeded"},
		{"browser_disconnected", "private websocket", "browser disconnected during capture"},
		{"navigation_failed", "navigation: net::ERR_NAME_NOT_RESOLVED", "navigation: net::ERR_NAME_NOT_RESOLVED"},
		{"navigation_failed", "navigation: HTTP 503", "navigation: HTTP 503"},
		{"navigation_failed", "navigation: https://user:password@private.internal/?token=secret", "page navigation failed"},
		{"crawler_failed", "private diagnostic", "capture failed"},
	} {
		b, err := json.Marshal(capture.Result{ErrorCode: tc.code, Error: tc.detail})
		if err != nil {
			t.Fatal(err)
		}

		if _, err := db.Shared.Exec(
			t.Context(),
			"update capture_attempt set result=$2 where job_id=$1",
			a.JobID,
			b,
		); err != nil {
			t.Fatal(err)
		}

		_, err = r.Capture(capture.WithJob(t.Context(), a.JobID), l)
		code, message := capture.PublicFailure(err)
		if err == nil || code != tc.code || message != tc.message {
			t.Fatalf("recovered failure %q: %q %q, %v", tc.code, code, message, err)
		}
	}
}

func TestLateCaptureResult(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, _ := database(t)
	a := gatewayAttempt(t, db)
	if _, err := db.Shared.Exec(ctx, "update capture_attempt set deadline = now()"); err != nil {
		t.Fatal(err)
	}
	// The protocol handler may already have authorized a slow request.
	n, err := sharedstate.New(db.Shared).SubmitCaptureResult(ctx, sharedstate.SubmitCaptureResultParams{
		AttemptID: a.AttemptID,
		Result:    []byte("late"),
	})
	if err != nil || n != 0 {
		t.Fatalf("late result: %v %v", n, err)
	}
}

func acquireAttemptLock(t *testing.T, db *store.Store, id uuid.UUID) *store.AttemptLock {
	t.Helper()
	for until := time.Now().Add(5 * time.Second); time.Now().Before(until); {
		lock, err := db.LockAttempt(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if lock != nil {
			return lock
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("could not acquire the attempt lock")
	return nil
}

func TestAttemptWritesAfterDisconnect(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, c := database(t)
	a, _ := submitCaptureResult(t, &remote.Runner{Config: c, DB: db})
	gate := gateDatabase(t, &c.PG.SharedDSN)

	// A disconnect can precede the very first monitor ping.
	first := acquireAttemptLock(t, openTestStore(t, c), a.JobID)
	defer first.Unlock()
	gate.Disconnect()
	second := acquireAttemptLock(t, openTestStore(t, c), a.JobID)
	defer second.Unlock()
	if _, err := first.Finish(ctx, nil, "crawler_failed", "capture failed"); err == nil {
		t.Fatal("session that lost the attempt lock finished the job")
	}

	if _, err := second.Finish(ctx, nil, "crawler_failed", "capture failed"); err != nil {
		t.Fatal(err)
	}
	if err := second.Revoke(ctx); err != nil {
		t.Fatal(err)
	}

	// The Pod can stop after webshotd loses its PostgreSQL session.
	gate.Disconnect()
	third := acquireAttemptLock(t, db, a.JobID)
	defer third.Unlock()
	if err := second.Release(ctx); err == nil {
		t.Fatal("session that lost the attempt lock released the reservation")
	}
	saved, err := db.AttemptWithResult(ctx, a.JobID)
	if err != nil || !saved.Reserved || !bytes.Equal(saved.Result, a.Result) {
		t.Fatalf("accepted result lost: reserved=%v bytes=%d err=%v", saved.Reserved, len(saved.Result), err)
	}
}

type blockedUpload struct {
	*objects
	started, canceled chan struct{}
	lateSuccess       bool
}

func (o *blockedUpload) Put(ctx context.Context, id uuid.UUID, data []byte) error {
	if o.lateSuccess {
		if err := o.objects.Put(ctx, id, data); err != nil {
			return err
		}
	}
	close(o.started)
	<-ctx.Done()
	close(o.canceled)
	if o.lateSuccess {
		return nil
	}
	return ctx.Err()
}

func TestJobDeadlineCancelsUpload(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, c := database(t)
	runner := &remote.Runner{Config: c, DB: db}
	a, _ := submitCaptureResult(t, runner)
	// Simulate resuming with only a second of the original job budget left.
	if _, err := db.Shared.Exec(ctx, "update crawl_job set deadline = now() + interval '1 second'"); err != nil {
		t.Fatal(err)
	}
	upload := &blockedUpload{
		objects:  &objects{data: make(map[uuid.UUID][]byte)},
		started:  make(chan struct{}),
		canceled: make(chan struct{}),
	}
	s := service.New(
		ctx,
		c,
		db,
		upload,
		testCrawler{captureFunc: runner.Capture, db: db},
		noop.NewTracerProvider().Tracer("test"),
	)
	defer s.Stop()
	done := terminal(t, &fixture{db: db}, a.JobID)
	select {
	case <-upload.canceled:
	default:
		t.Fatal("the persisted job deadline did not interrupt the upload")
	}
	if done.Status != "failed" || done.Error == nil || done.Error.Error.Message != "capture timed out" {
		t.Fatalf("upload deadline: %+v", done)
	}
	s.Stop()
	checkMetrics(t, s.Registry, `capture_jobs_timed_out_total{stage="running"} 1`,
		"capture_results_unfinished 0", "capture_oldest_result_age_seconds 0", "capture_results_processing 0")
}

func TestCaptureLosesAttemptLock(t *testing.T) {
	t.Run("upload canceled", func(t *testing.T) {
		testCaptureLosesAttemptLock(t, false)
	})
	t.Run("late upload success", func(t *testing.T) {
		testCaptureLosesAttemptLock(t, true)
	})
}

func testCaptureLosesAttemptLock(t *testing.T, lateSuccess bool) {
	t.Parallel()
	ctx := t.Context()
	db, c := database(t)
	recovery := &remote.Runner{Config: c, DB: db}
	a, _ := submitCaptureResult(t, recovery)

	gate := gateDatabase(t, &c.PG.SharedDSN)
	writer := openTestStore(t, c)
	runner := &remote.Runner{Config: c, DB: writer}
	upload := &blockedUpload{
		objects:     &objects{data: make(map[uuid.UUID][]byte)},
		started:     make(chan struct{}),
		canceled:    make(chan struct{}),
		lateSuccess: lateSuccess,
	}
	s := service.New(
		ctx,
		c,
		writer,
		upload,
		testCrawler{captureFunc: runner.Capture, db: writer},
		noop.NewTracerProvider().Tracer("test"),
	)
	t.Cleanup(s.Stop)
	select {
	case <-upload.started:
	case <-time.After(5 * time.Second):
		t.Fatal("upload did not start")
	}
	checkMetrics(t, s.Registry, "capture_results_processing 1")
	sample := sampleResults(t, s.Registry)
	if sample.unfinished != 1 || sample.waits != 1 || sample.waitSum <= 0 || sample.oldest < sample.waitSum {
		t.Fatalf("metrics during archive upload: %+v", sample)
	}

	// Keep the new lock holder idle until the first webshotd replica stops.
	gate.Disconnect()
	lock := acquireAttemptLock(t, db, a.JobID)
	select {
	case <-upload.canceled:
	case <-time.After(5 * time.Second):
		t.Error("lost lock did not cancel the upload")
	}
	s.Stop()
	lock.Unlock()

	job, err := db.Job(ctx, a.JobID)
	if err != nil || job.Status != "running" {
		t.Fatalf("first webshotd replica finished the job after losing its lock: %+v %v", job, err)
	}
	saved, err := db.AttemptWithResult(ctx, a.JobID)
	if err != nil || !saved.Reserved || !bytes.Equal(saved.Result, a.Result) {
		t.Fatalf("accepted result lost: reserved=%v bytes=%d err=%v", saved.Reserved, len(saved.Result), err)
	}
	if lateSuccess && upload.count() != 1 {
		t.Fatal("first webshotd replica deleted the archive after losing its lock")
	}

	next := service.New(
		ctx,
		recovery.Config,
		db,
		upload.objects,
		testCrawler{captureFunc: recovery.Capture, db: db},
		noop.NewTracerProvider().Tracer("test"),
	)
	t.Cleanup(next.Stop)
	done := terminal(t, &fixture{db: db}, a.JobID)
	if done.Result == nil || done.Result.ID != a.JobID || upload.count() != 1 {
		t.Fatalf("recovered capture: %+v", done)
	}
	checkMetrics(t, next.Registry, "capture_results_unfinished 0", "capture_result_wait_seconds_count 1")
	for until := time.Now().Add(5 * time.Second); time.Now().Before(until); {
		saved, err = db.AttemptWithResult(ctx, a.JobID)
		if err != nil || !saved.Reserved {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil || saved.Reserved || len(saved.Result) != 0 {
		t.Fatalf("recovered job still reserved: reserved=%v bytes=%d err=%v", saved.Reserved, len(saved.Result), err)
	}
}

func TestReservationWaitsForTerminationEvidence(t *testing.T) {
	db, c := database(t)
	a := gatewayAttempt(t, db)

	if _, err := db.Shared.Exec(
		t.Context(),
		"update capture_attempt set pod_uid='original' where job_id=$1",
		a.JobID,
	); err != nil {
		t.Fatal(err)
	}

	var phase atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(
		w http.ResponseWriter,
		r *http.Request,
	) {
		if r.Method == "GET" {
			switch phase.Load() {
			case 0:
				http.NotFound(w, r)
			case 1:
				_, _ = w.Write(
					[]byte(
						`{"metadata":{"uid":"replacement"},"status":{"phase":"Succeeded","containerStatuses":[{"state":{"terminated":{"exitCode":0,"containerID":"containerd://original","finishedAt":"2026-01-01T00:00:00Z","reason":"Completed"}}}]}}`,
					),
				)
			case 2:
				_, _ = w.Write([]byte(`{"metadata":{"uid":"original"},"status":{"phase":"Running"}}`))
			case 9:
				_, _ = w.Write([]byte(`{"metadata":{"uid":"original"},"status":{"phase":"Pending"}}`))
			case 4:
				_, _ = w.Write([]byte(`{"metadata":{"uid":"original"},"status":{"phase":"Failed","containerStatuses":[{"state":{"terminated":{"exitCode":137,"containerID":"containerd://original","finishedAt":"2026-01-01T00:00:00Z","reason":"ContainerStatusUnknown"}}}]}}`))
			case 3:
				_, _ = w.Write(
					[]byte(
						`{"metadata":{"uid":"original"},"status":{"phase":"Succeeded","containerStatuses":[{"state":{"terminated":{"exitCode":0,"containerID":"containerd://original","finishedAt":"2026-01-01T00:00:00Z","reason":"Completed"}}}]}}`,
					),
				)
			case 5, 6, 7, 8:
				reasons := map[int32][2]string{
					5: {"", "OOMKilled"},
					6: {"DeadlineExceeded", "Error"},
					7: {"Evicted", "Error"},
					8: {"", "Error"},
				}
				reason := reasons[phase.Load()]
				_, _ = fmt.Fprintf(w,
					`{"metadata":{"uid":"original"},"status":{"phase":"Failed","reason":%q,"message":"private node details","containerStatuses":[{"state":{"terminated":{"exitCode":137,"containerID":"containerd://private","finishedAt":"2026-01-01T00:00:00Z","reason":%q,"message":"private runtime details"}}}]}}`,
					reason[0], reason[1],
				)
			}

			return
		}

		if r.Method == "PATCH" {
			_, _ = w.Write([]byte(`{}`))
			return
		}

		w.WriteHeader(200)
	}))
	defer api.Close()

	token := filepath.Join(t.TempDir(), "token")

	if err := os.WriteFile(token, []byte("webshotd-test"), 0600); err != nil {
		t.Fatal(err)
	}

	r := &remote.Runner{
		Config: c,
		DB:     db,
		Kube: &kube.Client{
			HTTP: api.Client(),
			Config: capture.Config{
				API:       api.URL,
				Namespace: "captures",
				TokenFile: token,
			},
		},
	}

	if stopped, err := r.Cleanup(t.Context(), a.JobID); err != nil || stopped {
		t.Fatalf(
			"missing object released reservation: %v %v",
			stopped,
			err,
		)
	}

	// Keep the reservation if Pod creation might have succeeded, even without a recorded UID.
	if _, err := db.Shared.Exec(
		t.Context(),
		"update capture_attempt set pod_uid=null,creation_requested=true where job_id=$1",
		a.JobID,
	); err != nil {
		t.Fatal(err)
	}

	if stopped, err := r.Cleanup(t.Context(), a.JobID); err != nil || stopped {
		t.Fatalf(
			"ambiguous creation released reservation: %v %v",
			stopped,
			err,
		)
	}

	if _, err := db.Shared.Exec(
		t.Context(),
		"update capture_attempt set pod_uid='original' where job_id=$1",
		a.JobID,
	); err != nil {
		t.Fatal(err)
	}

	phase.Store(1)

	if _, err := r.Cleanup(t.Context(), a.JobID); err == nil {
		t.Fatal("replacement Pod accepted as termination evidence")
	}

	phase.Store(2)

	if stopped, err := r.Cleanup(t.Context(), a.JobID); err != nil || stopped {
		t.Fatalf(
			"delete request released the reservation for a running Pod: %v %v",
			stopped,
			err,
		)
	}

	phase.Store(4)

	if stopped, err := r.Cleanup(t.Context(), a.JobID); err != nil || stopped {
		t.Fatalf(
			"unknown runtime status released reservation: %v %v",
			stopped,
			err,
		)
	}

	l, err := link.Parse(a.Link)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		phase   int32
		message string
	}{
		{5, "capture exceeded RAM limit"},
		{6, "capture timed out"},
		{7, "capture Pod was evicted"},
		{8, "capture Pod exited without submitting a result"},
	} {
		phase.Store(tc.phase)
		_, err := r.Capture(capture.WithJob(t.Context(), a.JobID), l)
		_, message := capture.PublicFailure(err)
		if err == nil || message != tc.message {
			t.Fatalf("terminated capture phase %d: %q, %v", tc.phase, message, err)
		}
	}

	phase.Store(3)

	if stopped, err := r.Cleanup(t.Context(), a.JobID); err != nil || !stopped {
		t.Fatalf("confirmed termination: %v %v", stopped, err)
	}

	phase.Store(0)

	if stopped, err := r.Cleanup(context.Background(), a.JobID); err != nil || !stopped {
		t.Fatalf("lost termination evidence stored in PostgreSQL: %v %v", stopped, err)
	}

	queued, _, err := db.CreateJob(t.Context(), mustLink(t, "test-target/queued"), 0, c.Crawler.JobTimeout())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Stage(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Shared.Exec(t.Context(), "update capture_attempt set pod_uid='original' where job_id=$1", queued.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.Revoke(t.Context(), queued.ID); err != nil {
		t.Fatal(err)
	}
	phase.Store(9)
	if stopped, err := r.Cleanup(t.Context(), queued.ID); err != nil || !stopped {
		t.Fatalf("could not clean up a Pod canceled before webshotd set its deadline: %v %v", stopped, err)
	}
}
