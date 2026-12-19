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

	"github.com/seriouscoder43/webshot/internal/archive"
	"github.com/seriouscoder43/webshot/internal/capture"
	"github.com/seriouscoder43/webshot/internal/kube"
	"github.com/seriouscoder43/webshot/internal/link"
	"github.com/seriouscoder43/webshot/internal/remote"
	"github.com/seriouscoder43/webshot/internal/service"
	"github.com/seriouscoder43/webshot/internal/store"
	"go.opentelemetry.io/otel/trace/noop"
)

func TestCaptureWaitsForKubeletBeforeStarting(t *testing.T) {
	db, c := database(t)
	job, _, err := db.CreateJob(t.Context(), "example.com", 0)
	if err != nil {
		t.Fatal(err)
	}
	if id, err := db.Stage(t.Context()); err != nil || id != job.ID {
		t.Fatalf("stage: %v %v", id, err)
	}

	var mu sync.Mutex
	var pod kube.Pod
	var secretToken string
	var secretWrites int
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case req.Method == "GET" && filepath.Base(req.URL.Path) == "pods":
			var pods []kube.Pod
			if pod.Metadata.UID != "" {
				pods = append(pods, pod)
			}
			_ = json.MarshalWrite(w, map[string][]kube.Pod{"items": pods})
		case req.Method == "POST" && filepath.Base(req.URL.Path) == "pods":
			if err := json.UnmarshalRead(req.Body, &pod); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			pod.Metadata.UID = "scheduled-pod"
			pod.Status.Phase = "Pending"
			_ = json.MarshalWrite(w, pod)
		case req.Method == "GET" && filepath.Base(filepath.Dir(req.URL.Path)) == "pods" && pod.Metadata.UID != "":
			_ = json.MarshalWrite(w, pod)
		case req.Method == "POST" && filepath.Base(req.URL.Path) == "secrets":
			var secret struct {
				StringData map[string]string `json:"stringData"`
			}
			if err := json.UnmarshalRead(req.Body, &secret); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			secretToken = secret.StringData["token"]
			secretWrites++
			w.WriteHeader(http.StatusCreated)
		case req.Method == "GET" && filepath.Base(filepath.Dir(req.URL.Path)) == "secrets" && secretToken != "":
			_ = json.MarshalWrite(w, map[string]map[string][]byte{"data": {"token": []byte(secretToken)}})
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(api.Close)

	dir := t.TempDir()
	tokenPath, caPath := filepath.Join(dir, "token"), filepath.Join(dir, "ca.crt")
	ca, _ := gatewayCertificate(t)
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Certificate[0]}), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tokenPath, []byte("webshotd-test"), 0600); err != nil {
		t.Fatal(err)
	}
	runner := &remote.Runner{
		Config: c,
		DB:     db,
		Kube: &kube.Client{
			HTTP: api.Client(),
			Config: capture.Config{
				API:         api.URL,
				Namespace:   "captures",
				TokenFile:   tokenPath,
				ProtocolURL: "https://127.0.0.1:8443",
				ProtocolCA:  caPath,
				EgressCA:    caPath,
			},
		},
	}
	step := func() {
		t.Helper()
		active, err := db.Active(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if ready, err := runner.Reconcile(t.Context(), active); err != nil || len(ready) != 0 {
			t.Fatalf("reconcile: %v %v", ready, err)
		}
	}
	step() // Request a capture Pod while the node is full.
	step() // It is still unscheduled.

	before, err := db.Attempt(t.Context(), job.ID)
	if err != nil || before.PodUID != "scheduled-pod" || !before.Deadline.IsZero() {
		t.Fatalf("unscheduled Pod: %v %v", before.PodUID, err)
	}
	if acquired := db.Shared.Stat().AcquiredConns(); acquired != 0 {
		t.Fatalf("unscheduled Pod held %d database connections", acquired)
	}

	mu.Lock()
	writesWhileWaiting := secretWrites
	startedAt := time.Now().UTC().Truncate(time.Second)
	pod.Spec.NodeName = "capture-node"
	pod.Status.StartTime = &startedAt
	mu.Unlock()
	if writesWhileWaiting != 0 {
		t.Fatal("webshotd issued the attempt Secret before Pod start")
	}
	step() // The kubelet reports Pod start and webshotd creates the attempt Secret.
	step() // A retry must reuse the deadline and Secret.

	after, err := db.Attempt(t.Context(), job.ID)
	want := startedAt.Add(c.Crawler.RunTimeout + c.Crawler.Overhead)
	if err != nil || !after.Deadline.Equal(want) {
		t.Fatalf("deadline = %s, want %s: %v", after.Deadline, want, err)
	}
	mu.Lock()
	granted := secretWrites == 1 && secretToken == after.Token
	mu.Unlock()
	if !granted {
		t.Fatal("expected one Secret containing the scheduled attempt's token")
	}
	if job, err := db.Job(t.Context(), job.ID); err != nil || job.Status != "running" {
		t.Fatalf("scheduled job: %v %v", job, err)
	}
}

func submitCaptureResult(t *testing.T, r *remote.Runner) (store.Attempt, link.Link) {
	t.Helper()
	a := gatewayAttempt(t, r.DB)
	l, err := link.Parse(a.Link)
	if err != nil {
		t.Fatal(err)
	}

	result := capture.Result{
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
	b, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPut, "/v1/result", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+a.Token)
	w := httptest.NewRecorder()
	r.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("submit result: %d %s", w.Code, w.Body)
	}

	a, err = r.DB.Attempt(t.Context(), a.ID)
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

	// After a restart, webshotd can process the saved result without the Pod or a valid token.
	got, err := r.Capture(capture.WithJob(t.Context(), a.ID), l)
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
			a.ID,
			b,
		); err != nil {
			t.Fatal(err)
		}

		_, err = r.Capture(capture.WithJob(t.Context(), a.ID), l)
		code, message := capture.PublicFailure(err)
		if err == nil || code != tc.code || message != tc.message {
			t.Fatalf("recovered failure %q: %q %q, %v", tc.code, code, message, err)
		}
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
	first := acquireAttemptLock(t, openTestStore(t, c), a.ID)
	defer first.Unlock()
	gate.Disconnect()
	second := acquireAttemptLock(t, openTestStore(t, c), a.ID)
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
	third := acquireAttemptLock(t, db, a.ID)
	defer third.Unlock()
	if err := second.Release(ctx); err == nil {
		t.Fatal("session that lost the attempt lock released the reservation")
	}
	saved, err := db.Attempt(ctx, a.ID)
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

	// Keep the new lock holder idle until the first webshotd replica stops.
	gate.Disconnect()
	lock := acquireAttemptLock(t, db, a.ID)
	select {
	case <-upload.canceled:
	case <-time.After(5 * time.Second):
		t.Error("lost lock did not cancel the upload")
	}
	s.Stop()
	lock.Unlock()

	job, err := db.Job(ctx, a.ID)
	if err != nil || job.Status != "running" {
		t.Fatalf("first webshotd replica finished the job after losing its lock: %+v %v", job, err)
	}
	saved, err := db.Attempt(ctx, a.ID)
	if err != nil || !saved.Reserved || !bytes.Equal(saved.Result, a.Result) {
		t.Fatalf("accepted result lost: reserved=%v bytes=%d err=%v", saved.Reserved, len(saved.Result), err)
	}
	if lateSuccess && upload.count() != 1 {
		t.Fatal("first webshotd replica deleted the WACZ after losing its lock")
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
	done := terminal(t, &fixture{db: db}, a.ID)
	next.Stop()
	if done.Result == nil || done.Result.ID != a.ID || upload.count() != 1 {
		t.Fatalf("recovered capture: %+v", done)
	}
	saved, err = db.Attempt(ctx, a.ID)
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
		a.ID,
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

	if stopped, err := r.Cleanup(t.Context(), a.ID); err != nil || stopped {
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
		a.ID,
	); err != nil {
		t.Fatal(err)
	}

	if stopped, err := r.Cleanup(t.Context(), a.ID); err != nil || stopped {
		t.Fatalf(
			"ambiguous creation released reservation: %v %v",
			stopped,
			err,
		)
	}

	if _, err := db.Shared.Exec(
		t.Context(),
		"update capture_attempt set pod_uid='original' where job_id=$1",
		a.ID,
	); err != nil {
		t.Fatal(err)
	}

	phase.Store(1)

	if _, err := r.Cleanup(t.Context(), a.ID); err == nil {
		t.Fatal("replacement Pod accepted as termination evidence")
	}

	phase.Store(2)

	if stopped, err := r.Cleanup(t.Context(), a.ID); err != nil || stopped {
		t.Fatalf(
			"delete request released the reservation for a running Pod: %v %v",
			stopped,
			err,
		)
	}

	phase.Store(4)

	if stopped, err := r.Cleanup(t.Context(), a.ID); err != nil || stopped {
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
		_, err := r.Capture(capture.WithJob(t.Context(), a.ID), l)
		_, message := capture.PublicFailure(err)
		if err == nil || message != tc.message {
			t.Fatalf("terminated capture phase %d: %q, %v", tc.phase, message, err)
		}
	}

	phase.Store(3)

	if stopped, err := r.Cleanup(t.Context(), a.ID); err != nil || !stopped {
		t.Fatalf("confirmed termination: %v %v", stopped, err)
	}

	phase.Store(0)

	if stopped, err := r.Cleanup(context.Background(), a.ID); err != nil || !stopped {
		t.Fatalf("lost termination evidence stored in PostgreSQL: %v %v", stopped, err)
	}

	queued, _, err := db.CreateJob(t.Context(), "test-target/queued", 0)
	if err != nil {
		t.Fatal(err)
	}
	if id, err := db.Stage(t.Context()); err != nil || id != queued.ID {
		t.Fatalf("record an attempt for the pending job: %v %v", id, err)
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
