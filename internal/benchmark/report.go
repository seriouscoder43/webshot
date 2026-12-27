package benchmark

import (
	"bytes"
	_ "embed"
	"encoding/csv"
	"fmt"
	"html/template"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

//go:embed report.html
var reportHTML string

type report struct {
	ID, Revision, Context, Page string
	Started                     time.Time
	Dirty                       bool
	CPUs, MemoryMiB, Budget     int
	Failure                     string
	Workloads                   []summary
}

func analyze(run *Run) report {
	r := report{
		ID: run.ID, Revision: run.Revision, Context: run.Context, Page: run.Page,
		Started: run.Started, Dirty: run.Dirty, CPUs: run.VMCPUs, MemoryMiB: run.VMMemoryMiB,
		Budget: run.BudgetSeconds, Failure: run.Failure,
	}
	for _, w := range run.Workloads {
		r.Workloads = append(r.Workloads, summarize(w, r.Budget))
	}
	return r
}

// Report regenerates the outputs from persisted observations alone.
func Report(dir string, run, baseline *Run, out io.Writer) error {
	current := analyze(run)
	var previous *report
	if baseline != nil {
		b := analyze(baseline)
		// Comparisons need only the statistics.
		for i := range b.Workloads {
			w := &b.Workloads[i]
			w.Captures, w.Timeline = nil, nil
			for _, svc := range w.Services {
				svc.Points = nil
			}
		}
		previous = &b
	}

	tmpl, err := template.New("report").Parse(reportHTML)
	if err != nil {
		return err
	}
	var html bytes.Buffer
	if err := tmpl.Execute(&html, struct{ Current, Baseline *report }{&current, previous}); err != nil {
		return err
	}
	path := filepath.Join(dir, "report.html")
	if err := os.WriteFile(path, html.Bytes(), 0600); err != nil {
		return err
	}
	if err := export(dir, current, run); err != nil {
		return err
	}
	for _, w := range current.Workloads {
		fmt.Fprintf(out, "%s   %d/%d on time   %d rejected   %d timed out   %.3f captures/s",
			w.Name, w.Outcomes["On time"], w.Count, w.Outcomes["Rejected"], w.Outcomes["Run timeout"]+w.Outcomes["Queue timeout"], w.Throughput)
		if w.Total.N > 0 {
			fmt.Fprintf(out, "   p95 %.2fs", w.Total.P95)
		}
		fmt.Fprintln(out)
		for _, svc := range w.Services {
			if svc.Group == "" && svc.CPU.N > 0 && svc.RAM.N > 0 {
				fmt.Fprintf(out, "  %-18s peaks   %.3f cores   %.1f MiB\n", svc.Name, svc.CPU.Max, svc.RAM.Max)
			}
		}
		for _, warning := range w.Warnings {
			fmt.Fprintln(out, "  Incomplete measurements —", warning)
		}
		if w.ProbeActivity {
			fmt.Fprintln(out, "  Isolation probes ran during this workload and may have delayed captures.")
		}
	}
	fmt.Fprintln(out, "Report", path)
	return nil
}

func num(x float64) string {
	return strconv.FormatFloat(x, 'f', 6, 64)
}

func export(dir string, r report, raw *Run) error {
	var jobData, resourceData, startupData bytes.Buffer
	jobs, resources, startup := csv.NewWriter(&jobData), csv.NewWriter(&resourceData), csv.NewWriter(&startupData)
	startup.Write([]string{"workload", "phase", "count", "mean_ms", "estimated_p50_ms", "estimated_p95_ms"})
	jobs.Write([]string{"workload", "request", "job_id", "url", "client_sent_utc", "http_status", "post_ms", "outcome", "problem",
		"created_utc", "started_utc", "finished_utc", "queue_s", "running_s", "total_s"})
	resources.Write([]string{"workload", "time_utc", "offset_s", "queued", "running", "service", "job_id", "instances", "cpu_cores", "cpu_limit_cores", "throttled_s", "ram_mib", "ram_limit_mib"})
	for wi, w := range r.Workloads {
		observations := raw.Workloads[wi]
		for _, p := range w.Startup {
			row := []string{w.Name, p.Phase, strconv.FormatUint(p.N, 10)}
			for _, value := range []*float64{p.MeanMS, p.P50MS, p.P95MS} {
				field := ""
				if value != nil {
					field = num(*value)
				}
				row = append(row, field)
			}
			startup.Write(row)
		}
		writePoint := func(i int, name, job string, p *point) {
			m := w.Timeline[i]
			cpu, throttle, cores, ram := "", "", "", ""
			if p.CPU != nil {
				cpu, throttle = num(*p.CPU), num(p.Throttled)
			}
			if p.CPULimit > 0 {
				cores = num(p.CPULimit)
			}
			if p.RAMLimit > 0 {
				ram = num(p.RAMLimit)
			}
			resources.Write([]string{w.Name, observations.Frames[i].At.Format(time.RFC3339Nano), num(m.T),
				strconv.Itoa(m.Queued), strconv.Itoa(m.Running), name, job, strconv.Itoa(p.Instances), cpu, cores, throttle, num(p.RAM), ram})
		}
		for i, c := range w.Captures {
			q := observations.Jobs[i]
			var sent, post, created, started, finished, queue, running, total string
			if !q.Sent.IsZero() {
				sent, post = q.Sent.UTC().Format(time.RFC3339Nano), num(c.PostMS)
			}
			if q.Job != nil {
				created = q.Job.CreatedAt.UTC().Format(time.RFC3339Nano)
			}
			if c.Started {
				started = q.Job.StartedAt.UTC().Format(time.RFC3339Nano)
			}
			if c.Finished {
				finished = q.Job.FinishedAt.UTC().Format(time.RFC3339Nano)
				queue, total = num(c.Queue), num(c.Total)
				if c.Started {
					running = num(c.Running)
				}
			}
			jobs.Write([]string{w.Name, strconv.Itoa(c.Number), c.ID, q.Link, sent,
				strconv.Itoa(c.HTTP), post, c.Outcome, c.Problem, created, started, finished, queue, running, total})
		}
		for i := range w.Timeline {
			for _, svc := range w.Services {
				if p := svc.Points[i]; p != nil {
					writePoint(i, svc.Name, "", p)
				}
			}
			for _, j := range w.Captures {
				if p := j.Points[i]; p != nil {
					writePoint(i, "captured", j.ID, p)
				}
			}
		}
	}
	jobs.Flush()
	resources.Flush()
	startup.Flush()
	if err := startup.Error(); err != nil {
		return err
	}
	if err := jobs.Error(); err != nil {
		return err
	}
	if err := resources.Error(); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "jobs.csv"), jobData.Bytes(), 0600); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "startup.csv"), startupData.Bytes(), 0600); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "resources.csv"), resourceData.Bytes(), 0600)
}
