package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/seriouscoder43/webshot/internal/benchmark"
)

func TestBenchmarkOptions(t *testing.T) {
	opts := benchmarkOptions{Burst: 3, BurstInterval: "3ms", Steady: 2, SteadyInterval: "1.5s"}
	w, err := opts.workloads()
	if err != nil || len(w) != 2 || w[0].Count != 3 || w[0].IntervalNanos != int64(3*time.Millisecond) || w[1].Count != 2 || w[1].IntervalNanos != int64(1500*time.Millisecond) {
		t.Fatalf("unexpected workloads %v, %v", w, err)
	}
	for _, input := range []string{`{"burst":0}`, `{"steady":-1}`, `{"burstInterval":"-1s"}`, `{"steadyInterval":"0s"}`, `{"burstInterval":"abc"}`, `{"steadyInterval":3}`, `{"badKey":true}`} {
		if err := benchmarkCommand(t.Context(), t.TempDir(), []string{"--input", input}); err == nil {
			t.Errorf("accepted %q", input)
		}
	}
}

func TestOfflineBenchmark(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "build/benchmark")
	for _, id := range []string{"before", "after"} {
		run := benchmark.Run{ID: id, BudgetSeconds: 75, Workloads: []benchmark.Workload{{Name: "burst", Count: 1}}}
		if err := writeJSON(filepath.Join(dir, id, "run.json"), run); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"..", ".", "../other", "before/after", "missing"} {
		if _, err := loadBenchmark(dir, id); err == nil {
			t.Errorf("accepted run %q", id)
		}
	}
	if err := benchmarkCommand(t.Context(), root, []string{"--run", "after", "--burst", "5"}); err == nil {
		t.Fatal("saved runs must retain the measured workload")
	}
	if err := benchmarkCommand(t.Context(), root, []string{"--run", "after", "--baseline", "before"}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"report.html", "jobs.csv", "resources.csv", "startup.csv"} {
		if _, err := os.Stat(filepath.Join(dir, "after", name)); err != nil {
			t.Error(err)
		}
	}
}
