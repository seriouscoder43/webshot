package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/seriouscoder43/webshot/internal/benchmark"
	"go.yaml.in/yaml/v3"
)

type benchmarkOptions struct {
	Burst          int    `json:"burst"`
	Steady         int    `json:"steady"`
	BurstInterval  string `json:"burstInterval"`
	SteadyInterval string `json:"steadyInterval"`
	Baseline       string `json:"baseline"`
}

func (o benchmarkOptions) workloads() ([]benchmark.Workload, error) {
	burst, err := time.ParseDuration(o.BurstInterval)
	if err != nil {
		return nil, err
	}
	steady, err := time.ParseDuration(o.SteadyInterval)
	if err != nil {
		return nil, err
	}
	if o.Burst < 1 || o.Steady < 1 || burst < 0 || steady <= 0 {
		return nil, fmt.Errorf("counts and steady interval must be positive, burst interval must be nonnegative")
	}
	return []benchmark.Workload{
		{Name: "burst", Count: o.Burst, IntervalNanos: burst.Nanoseconds()},
		{Name: "steady", Count: o.Steady, IntervalNanos: steady.Nanoseconds()},
	}, nil
}

func loadBenchmark(dir, id string) (*benchmark.Run, error) {
	if id == "." || !filepath.IsLocal(id) || filepath.Base(id) != id {
		return nil, fmt.Errorf("invalid benchmark ID %q", id)
	}
	var run benchmark.Run
	if err := readJSON(filepath.Join(dir, id, "run.json"), &run); err != nil {
		return nil, err
	}
	if run.ID != id || len(run.Workloads) == 0 || run.BudgetSeconds <= 0 {
		return nil, fmt.Errorf("invalid run data for %q", id)
	}
	for _, w := range run.Workloads {
		if w.Count < 1 || w.Name == "" || w.IntervalNanos < 0 || len(w.Jobs) > w.Count {
			return nil, fmt.Errorf("invalid workload in %q", id)
		}
	}
	return &run, nil
}

func benchmarkCommand(ctx context.Context, root string, args []string) error {
	var opts benchmarkOptions
	flags := flag.NewFlagSet("benchmark", flag.ContinueOnError)
	runID := flags.String("run", "", "regenerate a saved run offline")
	flags.StringVar(&opts.Baseline, "baseline", "", "compare against this saved run ID")
	flags.IntVar(&opts.Burst, "burst", 30, "burst requests")
	flags.IntVar(&opts.Steady, "steady", 60, "steady requests")
	flags.StringVar(&opts.BurstInterval, "burst-interval", "3ms", "time between burst requests")
	flags.StringVar(&opts.SteadyInterval, "steady-interval", "1.5s", "time between steady requests")
	flags.Func("input", "devenv task inputs", func(s string) error {
		return json.Unmarshal([]byte(s), &opts, json.RejectUnknownMembers(true))
	})
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected benchmark arguments %v", flags.Args())
	}
	if *runID != "" {
		var invalid string
		flags.Visit(func(f *flag.Flag) {
			if f.Name != "run" && f.Name != "baseline" {
				invalid = f.Name
			}
		})
		if invalid != "" {
			return fmt.Errorf("--%s cannot change a saved run", invalid)
		}
	}
	dir := filepath.Join(root, "build/benchmark")
	var baseline *benchmark.Run
	var err error
	if opts.Baseline != "" {
		baseline, err = loadBenchmark(dir, opts.Baseline)
		if err != nil {
			return err
		}
	}
	if *runID != "" {
		run, err := loadBenchmark(dir, *runID)
		if err != nil {
			return err
		}
		return benchmark.Report(filepath.Join(dir, run.ID), run, baseline, os.Stdout)
	}
	work, err := opts.workloads()
	if err != nil {
		return err
	}
	lock, err := lockFile(ctx, filepath.Join(dir, "run.lock"))
	if err != nil {
		return err
	}
	defer lock.Close()
	vm, err := newVM(root)
	if err != nil {
		return err
	}
	run := &benchmark.Run{Page: benchmark.Page, VMCPUs: vm.settings.Cores, VMMemoryMiB: vm.settings.MemoryMiB}
	if run.Context, err = modeContext(root, "dev"); err != nil {
		return err
	}
	if err = devSettings(ctx, root, run); err != nil {
		return err
	}
	head, err := output(ctx, root, "git", "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	run.Revision = strings.TrimSpace(string(head))
	status, err := output(ctx, root, "git", "status", "--porcelain")
	if err != nil {
		return err
	}
	run.Dirty = len(status) > 0

	client := benchmark.Client{
		Public: "http://127.0.0.1:18080", Admin: "http://127.0.0.1:18081",
		HTTP: &http.Client{
			Timeout: 65 * time.Second, Transport: &http.Transport{},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	defer client.HTTP.CloseIdleConnections()
	if err := client.Ready(ctx); err != nil {
		return fmt.Errorf("dev deployment not ready: %w", err)
	}
	bundle := filepath.Join(dir, "sampler")
	if err := execute(ctx, root, "nix-build", "deploy/build.nix", "-A", "benchmarkSampler", "--out-link", bundle); err != nil {
		return err
	}
	sampler := filepath.Join(bundle, "bin/benchmark-sampler")
	run.Started = time.Now().UTC()
	dest, err := os.MkdirTemp(dir, run.Started.Format("20060102-150405-"))
	if err != nil {
		return err
	}
	run.ID = filepath.Base(dest)
	fmt.Printf("Benchmark %s  ·  %s\n", run.ID, dest)
	for _, w := range work {
		fmt.Printf("Running %s, %d requests at %s intervals\n", w.Name, w.Count, time.Duration(w.IntervalNanos))
		err = measureWorkload(ctx, client, vm, sampler, run, &w)
		run.Workloads = append(run.Workloads, w)
		if err != nil {
			run.Failure = err.Error()
		}
		if saveErr := writeJSON(filepath.Join(dest, "run.json"), run); saveErr != nil {
			return errors.Join(err, saveErr)
		}
		if err != nil {
			break
		}
	}
	return errors.Join(err, benchmark.Report(dest, run, baseline, os.Stdout))
}

// Read the deployed deadline and isolation generation together.
func devSettings(ctx context.Context, root string, run *benchmark.Run) error {
	data, err := output(ctx, root, "kubectl", "--context", run.Context, "--request-timeout=10s", "-n", "webshot", "get", "configmap", "webshot-config", "-o", "json")
	if err != nil {
		return err
	}
	var cm struct {
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal(data, &cm); err != nil {
		return err
	}
	var capture struct {
		Generation string
	}
	if err := yaml.Unmarshal([]byte(cm.Data["capture.yaml"]), &capture); err != nil {
		return err
	}
	var config struct {
		Crawler struct {
			Run      int `yaml:"run_timeout_sec"`
			Overhead int `yaml:"job_overhead_timeout_sec"`
		}
	}
	if err := yaml.Unmarshal([]byte(cm.Data["webshot.yaml"]), &config); err != nil {
		return err
	}
	c := config.Crawler
	if c.Run <= 0 || c.Overhead <= 0 || capture.Generation == "" {
		return fmt.Errorf("missing dev capture deadline or isolation generation")
	}
	run.BudgetSeconds = c.Run + c.Overhead
	run.Generation = capture.Generation
	return nil
}

// Use the pinned guest SSH connection. Verify the complete transfer before
// executing the temporary Linux binary. It exits when the host closes stdout.
const sampleGuest = `set -eu
cd /var/lib/webshot-dev
program=$(mktemp ./benchmark.XXXXXXXX)
trap 'rm -f -- "$program"' EXIT
cat > "$program"
printf '%s  %s\n' "$1" "$program" | sha256sum --check --status
chmod 700 "$program"
"$program"`

func measureWorkload(ctx context.Context, client benchmark.Client, vm *devVM, binary string, run *benchmark.Run, w *benchmark.Workload) (err error) {
	idle, stop := context.WithTimeout(ctx, time.Duration(run.BudgetSeconds)*time.Second+20*time.Second)
	err = client.WaitIdle(idle)
	stop()
	if err != nil {
		return err
	}
	hash, err := hashFile(binary)
	if err != nil {
		return err
	}
	file, err := os.Open(binary)
	if err != nil {
		return err
	}
	defer file.Close()
	ctx, cancel := context.WithCancelCause(ctx)
	var wg sync.WaitGroup
	defer func() {
		if ctx.Err() != nil {
			err = context.Cause(ctx)
		}
		cancel(nil)
		wg.Wait()
		err = errors.Join(err, w.Filter())
	}()
	stream := func(name string, cmd *exec.Cmd, read func(io.Reader) error) {
		wg.Go(func() {
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			cmd.Stdout = nil
			out, err := cmd.StdoutPipe()
			if err == nil {
				if err = cmd.Start(); err == nil {
					err = read(out)
					out.Close()
					if !errors.Is(err, io.EOF) {
						cancel(fmt.Errorf("%s: %w", name, err))
					}
					err = errors.Join(err, cmd.Wait())
				}
			}
			cancel(fmt.Errorf("%s stopped: %w\n%s", name, err, &stderr))
		})
	}
	watch := command(ctx, vm.root, "kubectl", "--context", run.Context, "get", "pods", "-A", "--watch", "--output-watch-events", "-o", "json")
	stream("Pod watch", watch, w.ReadPods)
	ssh := command(ctx, vm.root, append([]string{"ssh"}, append(vm.sshArgs(), "root@127.0.0.1", shellQuote("bash", "-c", sampleGuest, "benchmark", hash))...)...)
	ssh.Stdin = file
	ready := make(chan struct{})
	stream("sampler", ssh, func(in io.Reader) error { return w.ReadSamples(in, ready) })
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-time.After(30 * time.Second):
		return fmt.Errorf("sampler did not start")
	case <-ready:
	}
	if err := pause(ctx, benchmark.Idle); err != nil {
		return err
	}
	// The API can remain ready while the verifier renews the node label.
	// Jobs submitted during that interval cannot start.
	if err := execute(ctx, vm.root, "kubectl", "--context", run.Context, "wait", "node", "-l", "webshot.io/capture-node=true",
		`--for=jsonpath={.metadata.labels.webshot\.io/capture-isolation}=`+run.Generation, "--timeout=2m"); err != nil {
		return err
	}
	if err := client.Exercise(ctx, run.ID, time.Duration(run.BudgetSeconds)*time.Second, w); err != nil {
		return err
	}
	return pause(ctx, benchmark.Idle)
}
