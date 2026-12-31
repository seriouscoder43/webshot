//go:build integration && loadtest && linux

package integration

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/seriouscoder43/webshot/internal/archive"
	"github.com/seriouscoder43/webshot/internal/capture"
	"github.com/seriouscoder43/webshot/internal/config"
	"github.com/seriouscoder43/webshot/internal/remote"
	"github.com/seriouscoder43/webshot/internal/service"
	"github.com/seriouscoder43/webshot/internal/storage"
	"github.com/seriouscoder43/webshot/internal/store"
	"github.com/seriouscoder43/webshot/internal/testsupport"
	"go.opentelemetry.io/otel/trace/noop"
	"go.yaml.in/yaml/v3"
	"golang.org/x/sys/unix"
)

var (
	loadProfile     = flag.String("load-profile", "prod", "capture settings to exercise (prod or dev)")
	loadConcurrency = flag.Int("load-concurrency", 12, "simultaneous uploads per wave")
	loadWaves       = flag.Int("load-waves", 3, "waves of uploads without waiting for archive creation")
	loadQueued      = flag.Int("load-queued", 0, "queue this many jobs for dispatch instead of sending upload waves")
)

// Read the same capture limits and webshotd resource budget as the deployment.
func loadLimits(t *testing.T, c *config.Config) (cpu, memoryMiB int) {
	t.Helper()
	if *loadProfile != "prod" && *loadProfile != "dev" {
		t.Fatal("expected -load-profile prod or dev")
	}
	var values struct {
		Capture struct {
			Size          int64 `yaml:"sizeMiB"`
			Timeout       int64 `yaml:"timeoutSeconds"`
			Overhead      int64 `yaml:"overheadSeconds"`
			AllowlistOnly bool  `yaml:"allowlistOnly"`
			HTTPSOnly     bool  `yaml:"httpsOnly"`
		}
	}
	args := []string{"template", "load", "../deploy/charts/daemon", "--show-only", "templates/webshotd.yaml",
		"--skip-schema-validation", "--set", "s3Credentials.existingSecret=load"}
	for _, name := range []string{"common", *loadProfile} {
		path := "../deploy/values/" + name + ".yaml"
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := yaml.Unmarshal(b, &values); err != nil {
			t.Fatal(err)
		}
		args = append(args, "-f", path)
	}
	c.Crawler.SizeLimitBytes = values.Capture.Size << 20
	c.Crawler.RunTimeout = time.Duration(values.Capture.Timeout) * time.Second
	c.Crawler.Overhead = time.Duration(values.Capture.Overhead) * time.Second
	c.AllowlistOnly = values.Capture.AllowlistOnly
	c.HTTPSOnly = values.Capture.HTTPSOnly

	manifest, err := exec.CommandContext(t.Context(), "helm", args...).Output()
	if err != nil {
		t.Fatal(err)
	}
	query := exec.CommandContext(t.Context(), "yq", "-er",
		`.spec.template.spec.containers[] | select(.name == "webshotd") | .resources.limits | .cpu + " " + .memory`)
	query.Stdin = bytes.NewReader(manifest)
	limits, err := query.Output()
	if err != nil {
		t.Fatal(err)
	}
	var memoryGiB int
	if _, err := fmt.Sscanf(string(limits), "%d %dGi", &cpu, &memoryGiB); err != nil || cpu <= 0 || memoryGiB <= 0 {
		t.Fatalf("expected whole CPUs and GiB for webshotd, got %q", limits)
	}
	return cpu, memoryGiB * 1024
}

// Share the large payload across clients. Vary the final URL so every job
// builds and publishes a distinct archive even though the seed is the same.
func loadPayload(t *testing.T, limit int64) func(uuid.UUID) io.Reader {
	t.Helper()
	result := captureResult(mustLink(t, "test-target"))
	result.Exchange.Main.URL += "?id=" + uuid.Nil().String()
	const resources = 80
	const archiveOverhead = 128 << 10
	if limit <= archiveOverhead {
		t.Fatal("capture size limit leaves no room for resources")
	}
	random := rand.NewChaCha8([32]byte{})
	for i := range resources {
		// Leave room for headers and the archive index.
		b := make([]byte, (limit-archiveOverhead)/resources)
		_, _ = random.Read(b)
		result.Exchange.Resources = append(result.Exchange.Resources, archive.Response{
			URL:          fmt.Sprintf("https://test-target/image/%d", i),
			Method:       "GET",
			Status:       200,
			StatusText:   "OK",
			ResourceType: "Image",
			Headers:      map[string]string{"content-type": "image/png"},
			Body:         b,
			Time:         result.Exchange.Main.Time,
		})
	}
	data, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	head, tail, found := bytes.Cut(data, []byte(uuid.Nil().String()))
	if !found {
		t.Fatal("missing final URL in capture result")
	}
	return func(id uuid.UUID) io.Reader {
		return io.MultiReader(bytes.NewReader(head), strings.NewReader(id.String()), bytes.NewReader(tail))
	}
}

func receiveArchives(t *testing.T, c *config.Config) *atomic.Int64 {
	t.Helper()
	var stored atomic.Int64
	s3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		n, err := io.Copy(io.Discard, req.Body)
		if req.Method != "PUT" || n == 0 || err != nil {
			http.Error(w, "invalid archive upload", http.StatusBadRequest)
			return
		}
		stored.Add(1)
	}))
	t.Cleanup(s3.Close)
	c.S3.Endpoint = s3.URL
	c.S3.CredentialsFile = filepath.Join(c.StateDir, "credentials.json")
	if err := testsupport.WriteS3Credentials(c.S3.CredentialsFile, "test", "secret", "token", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	return &stored
}

func submitResult(ctx context.Context, url string, a store.Attempt, body io.Reader) error {
	client, err := capture.NewClient(url, a.Token)
	if err != nil {
		return err
	}
	client.HTTP.Transport = validatingTransport{client.HTTP.Transport, captureAPI}
	defer client.HTTP.CloseIdleConnections()
	ctx, cancel := context.WithDeadline(ctx, a.Deadline)
	defer cancel()
	resp, err := client.Request(ctx, http.MethodPut, "/v1/result", body)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("unexpected result status: %d", resp.StatusCode)
	}
	return nil
}

func submitWave(t *testing.T, db *store.Store, budget time.Duration, submit func(store.Attempt)) {
	t.Helper()
	attempts := make([]store.Attempt, *loadConcurrency)
	for i := range attempts {
		attempts[i] = runningAttempt(t, db, budget)
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, a := range attempts {
		wg.Go(func() {
			<-start
			submit(a)
		})
	}
	close(start)
	wg.Wait()
}

// Simulate instant Pod startup and capture. Only the dispatcher can start
// jobs, so any time waiting in PostgreSQL counts against their deadlines.
type queuedCrawler struct {
	resultCrawler
	start func(store.Attempt)
}

func (c queuedCrawler) Reconcile(ctx context.Context, live []store.Reservation) ([]uuid.UUID, error) {
	for _, a := range live {
		if a.Status != "pending" {
			continue
		}
		if err := startTestAttempt(ctx, c.DB, a.JobID, time.Now().Add(c.Config.Crawler.JobTimeout())); err != nil {
			return nil, err
		}
		attempt, err := c.DB.Attempt(ctx, a.JobID)
		if err != nil {
			return nil, err
		}
		c.start(attempt)
	}
	return nil, nil
}

// Run this test in its own process. Linux reports peak RSS for the process
// lifetime, including the shared fixture and the local HTTP receivers.
func TestCaptureLoad(t *testing.T) {
	if *loadConcurrency < 1 || *loadWaves < 1 || *loadQueued < 0 {
		t.Fatal("expected positive upload concurrency and wave count and nonnegative queued job count")
	}
	db, c := database(t)
	cpu, memoryMiB := loadLimits(t, &c)
	previous := runtime.GOMAXPROCS(cpu)
	defer runtime.GOMAXPROCS(previous)
	if err := db.AddPrefix(t.Context(), mustLink(t, "test-target"), true); err != nil {
		t.Fatal(err)
	}
	payload := loadPayload(t, c.Crawler.SizeLimitBytes)
	stored := receiveArchives(t, &c)

	r := &remote.Runner{Config: c, DB: db}
	tracer := noop.NewTracerProvider().Tracer("load")
	reg := prometheus.NewRegistry()
	server := httptest.NewServer(r.Handler(reg))
	defer server.Close()

	var rejected atomic.Int64
	submit := func(a store.Attempt) {
		if err := submitResult(t.Context(), server.URL, a, payload(a.JobID)); err != nil {
			rejected.Add(1)
			t.Errorf("result submission: %v", err)
		}
	}
	var uploads sync.WaitGroup
	defer uploads.Wait()
	var crawler service.Crawler = resultCrawler{r}
	total := *loadConcurrency * *loadWaves
	started := time.Now()
	if *loadQueued > 0 {
		total = *loadQueued
		for range total {
			if _, _, err := db.CreateJob(t.Context(), mustLink(t, "test-target"), 0, c.Crawler.JobTimeout()); err != nil {
				t.Fatal(err)
			}
		}
		crawler = queuedCrawler{resultCrawler{r}, func(a store.Attempt) {
			uploads.Go(func() { submit(a) })
		}}
	}
	s := service.New(t.Context(), c, db, storage.New(c, tracer), crawler, tracer)
	defer s.Stop()
	metrics := prometheus.Gatherers{s.Registry, reg}
	var peakUnfinished, oldest, peakWaiting float64
	observe := func() {
		sample := sampleResults(t, metrics)
		peakUnfinished = max(peakUnfinished, sample.unfinished)
		oldest = max(oldest, sample.oldest)
		peakWaiting = max(peakWaiting, sample.waiting)
	}
	if *loadQueued == 0 {
		for range *loadWaves {
			submitWave(t, db, c.Crawler.JobTimeout(), submit)
			observe()
		}
	}
	until := time.Now().Add(c.Crawler.JobTimeout() + 5*time.Second)
	for {
		ok, failed := db.FinishedJobs()
		target := total - int(rejected.Load())
		if int(ok+failed) >= target {
			break
		}
		if time.Now().After(until) {
			t.Fatalf("jobs stranded after deadline: %d of %d finished", ok+failed, target)
		}
		if *loadQueued > 0 {
			observe()
			time.Sleep(100 * time.Millisecond)
		} else {
			time.Sleep(10 * time.Millisecond)
		}
	}
	elapsed := time.Since(started)
	ok, failed := db.FinishedJobs()
	pendingTimeouts, runningTimeouts := db.TimedOutJobs()
	sample := sampleResults(t, metrics)
	// A commit can recover after the deadline and still succeed.
	var late int
	if err := db.Shared.QueryRow(t.Context(),
		"select count(*) from crawl_job where status = 'succeeded' and finished_at > deadline",
	).Scan(&late); err != nil {
		t.Fatal(err)
	}
	t.Logf("%s, GOMAXPROCS=%d, %d MiB capture limit, %s job deadline",
		*loadProfile, cpu, c.Crawler.SizeLimitBytes>>20, c.Crawler.JobTimeout())
	if *loadQueued > 0 {
		t.Logf("%d queued jobs, %.0f scheduling pauses, sampled peak %.0f uploads waiting for capacity", total, sample.pauses, peakWaiting)
	} else {
		t.Logf("%d x %d uploads, sampled at wave boundaries", *loadWaves, *loadConcurrency)
	}
	onTime := int(ok) - late
	t.Logf("%d/%d succeeded on time in %.2fs (%.2f/s), %d rejected, %d failed, %d timeouts, %d late",
		onTime, total, elapsed.Seconds(), float64(onTime)/elapsed.Seconds(), rejected.Load(), failed, pendingTimeouts+runningTimeouts, late)
	t.Logf("sampled peak %.0f unfinished results and %.3fs oldest age, mean wait for processing %.3fs",
		peakUnfinished, oldest, sample.waitSum/float64(max(1, sample.waits)))
	t.Logf("%d submissions queued, mean wait among queued submissions %.3fs",
		sample.queued, sample.uploadWaitSum/float64(max(1, sample.queued)))
	if onTime != total || int(stored.Load()) != total || int(sample.waits) != total {
		t.Errorf("expected %d successful captures, got %d on time, %d archive uploads and %d observed waits", total, onTime, stored.Load(), sample.waits)
	}
	// A rejected submission leaves its Pod responsible for ending the attempt.
	// Only check cleanup for jobs that received a result in this fixture.
	if rejected.Load() == 0 {
		for {
			active, err := db.Active(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if len(active) == 0 {
				break
			}
			if time.Now().After(until) {
				t.Fatalf("%d capture reservations left after cleanup", len(active))
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
	checkMetrics(t, metrics, "capture_results_unfinished 0", "capture_results_processing 0",
		"capture_requests_in_flight 0", "capture_result_uploads_waiting 0",
		"capture_result_uploads_in_flight 0", "capture_result_upload_bytes_in_flight 0")
	var usage unix.Rusage
	if err := unix.Getrusage(unix.RUSAGE_SELF, &usage); err != nil {
		t.Fatal(err)
	}
	t.Logf("peak RSS %.1f/%d MiB", float64(usage.Maxrss)/1024, memoryMiB)
	if usage.Maxrss > int64(memoryMiB)*1024 {
		t.Error("peak RSS exceeded the webshotd memory limit")
	}
}
