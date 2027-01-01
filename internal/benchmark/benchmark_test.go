package benchmark

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/seriouscoder43/webshot/internal/api"
)

const idleMetrics = `# TYPE capture_queue_pending gauge
capture_queue_pending 0
# TYPE capture_reservations gauge
capture_reservations 0
# TYPE capture_results_unfinished gauge
capture_results_unfinished 0
`

func TestCapturesIdle(t *testing.T) {
	for _, name := range []string{"capture_queue_pending", "capture_reservations", "capture_results_unfinished"} {
		busy := strings.Replace(idleMetrics, name+" 0", name+"\t1e3", 1)
		if idle, err := capturesIdle(strings.NewReader(busy)); err != nil || idle {
			t.Errorf("busy %s: idle=%v, err=%v", name, idle, err)
		}
		missing := strings.Replace(idleMetrics, name+" 0\n", "", 1)
		if idle, err := capturesIdle(strings.NewReader(missing)); idle || err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("missing %s: idle=%v, err=%v", name, idle, err)
		}
	}
	zeros := strings.ReplaceAll(idleMetrics, " 0\n", "\t0.0\n")
	if idle, err := capturesIdle(strings.NewReader(zeros)); err != nil || !idle {
		t.Errorf("zero gauges: idle=%v, err=%v", idle, err)
	}
}

func TestInvalidIdleMetrics(t *testing.T) {
	const pending = "capture_queue_pending 0"
	for _, tc := range []struct{ old, replacement string }{
		{"# TYPE capture_queue_pending gauge\n", ""},
		{"gauge", "counter"},
		{pending, pending + "\n" + pending},
		{pending, `capture_queue_pending{queue="other"} 0`},
		{pending, "capture_queue_pending -1"},
		{pending, "capture_queue_pending 0.5"},
		{pending, "capture_queue_pending NaN"},
		{pending, "capture_queue_pending +Inf"},
		{pending, "capture_queue_pending -Inf"},
		{pending, "capture_queue_pending 18446744073709551616"},
	} {
		metrics := strings.Replace(idleMetrics, tc.old, tc.replacement, 1)
		idle, err := capturesIdle(strings.NewReader(metrics))
		if idle || err == nil || !strings.Contains(err.Error(), "invalid capture_queue_pending") {
			t.Errorf("replacing %q with %q: idle=%v, err=%v", tc.old, tc.replacement, idle, err)
		}
	}
	busy := strings.Replace(idleMetrics, pending, "capture_queue_pending 1", 1)
	if _, err := capturesIdle(strings.NewReader(busy + "capture_reservations 0\n")); err == nil || !strings.Contains(err.Error(), "invalid capture_reservations") {
		t.Errorf("invalid gauge after busy queue: %v", err)
	}
}

func TestExercise(t *testing.T) {
	id := uuid.New()
	created := time.Now().UTC()
	started, finished := created.Add(time.Second), created.Add(3*time.Second)
	link := Page + "?benchmark=test-burst-1"
	before, after := exampleStartup(.4), exampleStartup(.4, .05)
	busy := strings.Replace(idleMetrics, "capture_reservations 0", "capture_reservations 1", 1)
	scrapes := []string{idleMetrics + before, busy + before, idleMetrics + after}
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		j := api.CaptureJob{Uuid: id, CreatedAt: created, Status: api.Pending, Link: link}
		switch r.Method + " " + r.URL.Path {
		case "GET /health/ready":
			rw.WriteHeader(204)
		case "GET /service/monitor":
			io.WriteString(rw, scrapes[0])
			scrapes = scrapes[1:]
		case "POST /v1/capture":
			var body api.CreateCaptureJSONRequestBody
			if err := json.UnmarshalRead(r.Body, &body); err != nil {
				t.Error(err)
			}
			switch body.Link {
			case link:
				rw.WriteHeader(202)
				json.MarshalWrite(rw, j)
			case Page + "?benchmark=test-burst-2":
				rw.WriteHeader(429)
				io.WriteString(rw, `{"error":{"message":"capture queue is full"}}`)
			default:
				t.Errorf("unexpected link %q", body.Link)
			}
		case "GET /v1/capture/jobs/" + id.String():
			j.Status, j.StartedAt, j.FinishedAt = api.Succeeded, &started, &finished
			j.Result = &api.UuidWithTimeLink{Uuid: id, Link: link, CreatedAt: finished}
			json.MarshalWrite(rw, j)
		default:
			t.Errorf("unexpected %s", r.URL)
			rw.WriteHeader(404)
		}
	}))
	defer server.Close()
	client := Client{HTTP: server.Client(), Public: server.URL, Admin: server.URL}
	if err := client.Ready(t.Context()); err != nil {
		t.Fatal(err)
	}
	w := Workload{Count: 2, Name: "burst"}
	var err error
	if w.StartupBefore, err = client.WaitIdle(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := client.Exercise(t.Context(), "test", time.Minute, &w); err != nil {
		t.Fatal(err)
	}
	s := summarize(w, 60)
	if w.StartupBefore != before || w.StartupAfter != after || len(s.Startup) != 2 || s.Startup[0].N != 1 {
		t.Fatalf("missing workload snapshots or incorrect startup statistics: %+v", s.Startup)
	}
	if s.Outcomes["On time"] != 1 || s.Outcomes["Rejected"] != 1 || s.Running.Mean != 2 || s.Queue.Mean != 1 || s.Captures[1].Problem != "capture queue is full" {
		t.Fatalf("results %+v", s.Captures)
	}
}

func TestExerciseErrors(t *testing.T) {
	for _, test := range []struct {
		status        int
		metrics, want string
	}{
		{429, idleMetrics, "missing rejection reason"},
		{500, idleMetrics, "HTTP 500"},
		{202, idleMetrics, "unexpected job"},
		{429, "# TYPE capture_queue_pending gauge\ncapture_queue_pending 0\n", "missing dev metrics"},
		{429, "# TYPE capture_queue_pending gauge\ncapture_queue_pending invalid\n", "parse dev metrics"},
		{429, idleMetrics + "other invalid\n", "parse dev metrics"},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "POST" {
				w.WriteHeader(test.status)
				io.WriteString(w, "{}")
			} else {
				io.WriteString(w, test.metrics)
			}
		}))
		client := Client{HTTP: server.Client(), Public: server.URL, Admin: server.URL}
		err := client.Exercise(t.Context(), "test", time.Second, &Workload{Count: 1})
		server.Close()
		if err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("want %q, got %v", test.want, err)
		}
	}
}

func TestStreams(t *testing.T) {
	var w Workload
	const event = `{"type":"ADDED","object":{"metadata":{"namespace":"webshot-capture","name":"pod","labels":{"webshot-job":"job"}},"status":{"containerStatuses":[{"name":"captured","image":"sha256:abc","containerID":"containerd://abc","state":{"running":{}}}]}}}`
	events := event + strings.ReplaceAll(event, "webshot-capture", "unrelated")
	if err := w.ReadPods(strings.NewReader(events)); !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	if c := w.Containers["abc"]; c.Job != "job" || c.Pod != "pod" || c.Image != "sha256:abc" {
		t.Fatalf("%+v", c)
	}
	frame := []byte(`{"At":"2026-01-01T00:00:00Z","Containers":{"abc":{"Memory":5},"ignored":{}}}`)
	ready := make(chan struct{})
	if err := w.ReadSamples(bytes.NewReader(bytes.Repeat(frame, 2)), ready); err == nil || !strings.Contains(err.Error(), "invalid sampler frame") {
		t.Fatalf("duplicate sample accepted: %v", err)
	}
	select {
	case <-ready:
	default:
		t.Fatal("missing startup signal")
	}
	if err := w.Filter(); err == nil || len(w.Frames[0].Containers) != 1 || w.Frames[0].Containers["abc"].Memory != 5 {
		t.Fatalf("missing service or wrong container mapping, %v", err)
	}
}
