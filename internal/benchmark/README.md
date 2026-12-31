# Benchmark local captures

Run `devenv tasks run proj:devBenchmark` from the repository root. This
deploys the current checkout first. To measure a running dev deployment
with its existing images and forwards, use `--mode single`.

```sh
devenv tasks run --mode single proj:devBenchmark
```

Use `--input name=value` to customize the workloads. Set request counts
with `burst` and `steady`, and the spacing between requests with
`burstInterval` and `steadyInterval`. `proj` prints the schedule at the
start of each workload. See `benchmarkCommand` in `cmd/proj/benchmark.go`
for the defaults.

Keep other capture traffic off the VM. Each request uses a distinct URL
for the test page and successful jobs store real archives.

Each workload waits for the queue and reservations to clear and checks
node eligibility. Submissions follow the schedule independently of
previous response times. HTTP 429 responses, failed jobs and timeouts
count as outcomes. Collection errors fail the task.

## Read and compare reports

Open `build/benchmark/<run-id>/report.html`. Select a service to compare
CPU and RAM with the number of queued and running jobs. Select a request
under `Captures` to see its own `captured` container including Chromium.
Throughput counts on-time successes per second from the first job's
creation to the last finish.

Use run directory names as IDs. The first command compares a new run to
a baseline. The second regenerates a saved report offline from `run.json`.
Omit `--baseline` to regenerate a single run.

```sh
devenv tasks run proj:devBenchmark --input baseline=BASELINE_ID
go run ./cmd/proj benchmark --run RUN_ID --baseline BASELINE_ID
```

Compare shows absolute and percentage changes. Check the revision,
workload, VM settings, observed images and warnings before interpreting
differences. The report also writes three CSV files.

| File | Use |
| --- | --- |
| `jobs.csv` | Compare client submission latency with queue, execution and total times from the guest |
| `resources.csv` | Filter for an empty `job_id` for service totals or a job UUID for one capture |
| `startup.csv` | Compare Chromium launch and DevTools setup in milliseconds per workload |

## Measurement limits

`proj` sends a temporary copy of `benchmark-sampler` to the VM over SSH.
`benchmark-sampler` reads container cgroups during each workload and
while the VM is idle before and after it. `sampler.Interval` controls
sample spacing and `benchmark.Idle` sets the idle sampling period.

CPU is in cores and RAM is in MiB including cache. Service peaks use
concurrent samples during the job window. Brief spikes and the final
fraction of a container's CPU time can fall between samples. The separate
container peak uses the highest individual `memory.peak` reading,
including idle time.

Startup statistics use the difference between histograms at the two
idle checks. Counts and sums give the mean. The median and p95 are
estimates within histogram buckets. When `webshotd` accepts a result from
`captured`, it counts each Chromium launch that reached navigation,
including launches for HTTP retries.

Missing metrics, a `webshotd` restart or counter resets invalidate startup
measurements. Check warnings for sampling gaps and isolation probes
that competed with captures.
