package benchmark

import (
	"bytes"
	"encoding/csv"
	"encoding/json/v2"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/seriouscoder43/webshot/internal/api"
	"github.com/seriouscoder43/webshot/internal/benchmark/sampler"
)

func TestNearestRank(t *testing.T) {
	var values []float64
	for i := 20; i > 0; i-- {
		values = append(values, float64(i))
	}
	if got := stats(values); got != (distribution{N: 20, Mean: 10.5, P50: 10, P95: 19, Max: 20}) {
		t.Fatal(got)
	}
	if stats(nil).N != 0 || stats([]float64{2}).P95 != 2 {
		t.Fatal("empty or single sample")
	}
}

func exampleWorkload() Workload {
	start := time.Unix(100, 0).UTC()
	running, end := start.Add(sampler.Interval), start.Add(2*sampler.Interval)
	job := api.CaptureJob{Uuid: uuid.New(), CreatedAt: start, StartedAt: &running, FinishedAt: &end, Status: api.Succeeded}
	w := Workload{Name: "burst", Count: 1, IntervalNanos: 3e6,
		StartupBefore: exampleStartup(), StartupAfter: exampleStartup(.05),
		Jobs: []Request{{Sent: start, LatencyNanos: 2e6, Status: 202, Job: &job}},
		Containers: map[string]Container{
			"a": {Pod: "first", Name: "captured", Job: job.Uuid.String()},
			"b": {Pod: "second", Name: "captured", Job: job.Uuid.String()},
			"c": {Pod: "storage", Name: "postgres"},
			"d": {Pod: "telemetry", Name: "lgtm"},
		},
	}
	for i := -1; i <= 3; i++ {
		f := sampler.Frame{At: start.Add(time.Duration(i) * sampler.Interval), ElapsedNanos: sampler.Interval.Nanoseconds(),
			Containers: map[string]sampler.Counters{
				"c": {Memory: 10 * mib}, "d": {Memory: 20 * mib},
			},
		}
		if i < 0 {
			f.ElapsedNanos = 0
		}
		if i == 1 || i == 2 {
			f.Containers["a"] = sampler.Counters{CPUUsec: 250000, Memory: uint64(190-90*i) * mib, Peak: 130 * mib, Cores: 1, MemoryLimit: 200 * mib, ThrottledUsec: 10000}
			f.Containers["b"] = sampler.Counters{CPUUsec: uint64(i-1) * 250000, Memory: uint64(70*i-60) * mib, Peak: 90 * mib, Cores: 1, MemoryLimit: 200 * mib}
		}
		w.Frames = append(w.Frames, f)
	}
	return w
}

func serviceByName(t *testing.T, s summary, name string) *service {
	t.Helper()
	for _, svc := range s.Services {
		if svc.Name == name {
			return svc
		}
	}
	t.Fatalf("no %q", name)
	return nil
}

func TestAlignedObservations(t *testing.T) {
	s := summarize(exampleWorkload(), 1)
	if len(s.Warnings) != 0 || s.Throughput != 2 || s.Post.P50 != 2 || s.Queue.P50 != .25 || s.Running.P95 != .25 || s.Total.Max != .5 {
		t.Fatalf("unexpected timing statistics, warnings %v", s.Warnings)
	}
	svc := serviceByName(t, s, "captured")
	if svc.CPU.Max != 1 || svc.CPU.Mean != 1 || svc.CoreSeconds != .5 || svc.Throttled != .01 || *svc.CPUPct != 50 {
		t.Fatalf("CPU totals %+v", svc)
	}
	if svc.RAM.Max != 110 || svc.RAMAt != .25 || svc.KernelPeak != 130 || *svc.RAMPct != 27.5 || svc.RAMAfter.Mean != 0 || svc.CPUAfter.N != 1 {
		t.Fatalf("RAM totals %+v", svc)
	}
	if serviceByName(t, s, mainGroup).RAM.Max != 120 || serviceByName(t, s, supportGroup).RAM.Max != 20 {
		t.Fatal("incorrect group totals")
	}
	if s.Timeline[1].Queued != 1 || s.Timeline[2].Running != 1 || s.Timeline[3].Running != 0 || s.Captures[0].Points[2].RAM != 110 {
		t.Fatal("wrong job attribution")
	}
}

func TestIncompleteSamples(t *testing.T) {
	w := exampleWorkload()
	w.Frames[3].Containers["a"] = sampler.Counters{CPUUsec: 1}
	w.Frames[4].ElapsedNanos = int64(time.Second)
	w.Containers["changed"] = w.Containers["c"]
	delete(w.Frames[3].Containers, "c")
	w.Frames[4].Containers["changed"] = sampler.Counters{}
	delete(w.Frames[4].Containers, "c")
	s := summarize(w, 1)
	if serviceByName(t, s, "captured").Points[3].CPU != nil || serviceByName(t, s, mainGroup).Points[3] != nil {
		t.Fatal("counter reset or missing service treated as a valid sample")
	}
	for _, want := range []string{"reset counters", "restarted", "missing samples", "Missing sampler intervals"} {
		if !strings.Contains(strings.Join(s.Warnings, " "), want) {
			t.Errorf("missing %q in %v", want, s.Warnings)
		}
	}
}

func TestIsolationProbeIsSupportTraffic(t *testing.T) {
	w := exampleWorkload()
	w.Containers["probe"] = Container{Namespace: "webshot-probe", Pod: "check", Name: "captured"}
	w.Frames[2].Containers["probe"] = sampler.Counters{Memory: 40 * mib}
	s := summarize(w, 1)
	if !s.ProbeActivity || len(s.Warnings) != 0 || serviceByName(t, s, supportGroup).RAM.Max != 60 || serviceByName(t, s, "captured").RAM.Max != 110 {
		t.Fatal("isolation probe counted as a browser job")
	}
}

func TestOutcomes(t *testing.T) {
	w := exampleWorkload()
	original := *w.Jobs[0].Job
	for _, tc := range []struct {
		status  api.CaptureJobStatus
		problem string
		started bool
		want    string
	}{
		{api.Failed, "capture timed out", false, "Queue timeout"},
		{api.Failed, "capture timed out", true, "Run timeout"},
		{api.Failed, "capture failed", true, "Failed"},
		{api.Succeeded, "", true, "Late"},
	} {
		j := original
		j.Status = tc.status
		if !tc.started {
			j.StartedAt = nil
		}
		w.Jobs[0] = Request{Job: &j, Problem: tc.problem}
		s := summarize(w, 0)
		if s.Outcomes[tc.want] != 1 || s.Throughput != 0 || (!tc.started && s.Captures[0].Queue != .5) {
			t.Errorf("%s: %+v", tc.want, s.Captures[0])
		}
	}
}

func TestReportOffline(t *testing.T) {
	run := Run{ID: "first", BudgetSeconds: 1, Workloads: []Workload{exampleWorkload()}}
	dir := t.TempDir()
	data, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	var saved Run
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	saved.ID = "second"
	saved.Workloads[0].Jobs[0].Problem = "</script><script>unexpected()"
	read := func(name string) []byte {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	render := func() []byte {
		if err := Report(dir, &saved, &run, io.Discard); err != nil {
			t.Fatal(err)
		}
		return read("report.html")
	}
	html := render()
	if !bytes.Equal(html, render()) || bytes.Contains(html, []byte("</script><script>")) || !bytes.Contains(html, []byte(`"ID":"first"`)) {
		t.Fatal("unsafe, missing or unstable report content")
	}
	for _, name := range []string{"jobs.csv", "resources.csv", "startup.csv"} {
		rows, err := csv.NewReader(bytes.NewReader(read(name))).ReadAll()
		if err != nil || len(rows) < 2 {
			t.Fatalf("%s: %v", name, err)
		}
	}
	for _, phase := range []string{"chromium", "devtools"} {
		if !bytes.Contains(read("startup.csv"), []byte("burst,"+phase+",1,50.000000,50.000000,95.000000")) ||
			bytes.Count(html, []byte(`"Phase":"`+phase+`"`)) != 2 {
			t.Fatalf("missing %s measurements in saved report or baseline", phase)
		}
	}
	saved.Workloads = []Workload{{Name: "burst", Count: 1}}
	saved.Failure = "sampler stopped"
	if err := Report(dir, &saved, nil, io.Discard); err != nil {
		t.Fatal(err)
	}
}
