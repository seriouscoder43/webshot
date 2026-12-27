# Observability

Open the Grafana URL from [`proj:devUp`](workflows.md). In Explore, use Tempo
for traces, Prometheus for metrics and Loki for logs. Development allows
anonymous Grafana admin access and stores telemetry only for the life of
the `lgtm` Pod.

## Reading a capture trace

Find a sampled `webshotd` trace using the HTTP log's `trace_id` or the job
UUID in `webshot.job.id`. The job continues its submission trace after the
request ends, even if another replica finishes it.

| Span | What it measures |
| --- | --- |
| `capture.job` | Job creation through final status, including queue time, browser runs and any S3 upload |
| `capture.wait` | Job creation until the job enters `running` |
| `capture.browser` | Reading and validating results, checking Pod status if needed and building the WACZ in `webshotd` |

For browser startup timings, use the [phase histograms](#browser-startup).
Capture Pod logs contain browser diagnostics. No spans are exported by
`captured`. In `webshotd`, PostgreSQL connection
waits and queries, S3 uploads and deletes, purges and cleanup are also traced.

Match spans to JSON logs by `trace_id` and `span_id`. HTTP spans use route
templates. Completion logs include method, route, status and duration.
HTTP spans record 4xx responses without marking them as server errors.
Failed spans record status and error type. Spans omit raw errors, request
bodies, captured URLs, SQL text and arguments, and credentials.

## Capture metrics

The collector scrapes each local `webshotd` Pod at `/service/monitor` every
15 seconds. The NetworkPolicy restricts the `admin` port to collector Pods.

Use `max` across replicas for the shared gauges. Each replica reads the same
PostgreSQL state.

| Shared gauge | What it counts |
| --- | --- |
| `capture_queue_pending` | Pending jobs, including those waiting for a Pod to start |
| `capture_reservations` | Reserved attempts, including those awaiting Pod cleanup |
| `capture_termination_unconfirmed` | Reserved attempts for finished jobs without confirmed Pod termination |
| `capture_results_unfinished` | Saved results on running jobs, including those being processed |
| `capture_oldest_result_age_seconds` | Age of the oldest such result, zero when none remain |

| Gauge per replica | What it measures |
| --- | --- |
| `capture_pending_pod_limit` | One pending Pod shared across replicas, or zero while this replica pauses new Pod requests |
| `capture_requests_in_flight` | Attempts with an active request on this replica, including queued uploads |
| `capture_result_uploads_waiting` | Authorized submissions waiting for an upload slot |
| `capture_result_uploads_in_flight` | Authorized submissions being decoded, validated or saved |
| `capture_result_upload_bytes_in_flight` | Encoded bytes read so far across these submissions, including partial bodies |
| `capture_results_processing` | Saved results being processed through final job status |

| Counter per replica | What it counts |
| --- | --- |
| `capture_scheduling_pauses_total` | Times the replica reduced the pending Pod limit to zero |
| `capture_jobs_created_total` | New jobs |
| `capture_jobs_finished_total` | All jobs that succeeded or failed, including scheduling failures and queue timeouts |
| `capture_jobs_timed_out_total` | Capture timeouts by previous job stage, `pending` or `running` |
| `capture_requests_total` | Authorized capture requests by `operation` and `admission` |
| `api_requests_rejected_total` | API 429s by `limit`, one of `public`, `admin` or `capture_queue` |
| `capture_captures_total` | Jobs finished after entering `running`, including failures and reused captures |
| `capture_duration_ms_sum` | Total milliseconds from start to finish, excluding queue time |
| `errors_total` | Operation failures by `component` and `op` |

Use `capture_jobs_finished_total` for the failure rate across all finished jobs.
For mean execution time, divide the rate of `capture_duration_ms_sum` by the
rate of `capture_captures_total`. Both exclude jobs that never ran.

The `result` label on completion and duration counters matches API `status`
and, when a job span exists, its `webshot.job.outcome` attribute.
For `errors_total`, match `component` and
`op` to `component` and `operation` in logs. `component="crawler", op="run"`
includes database, S3 and browser failures.

### Browser startup

`capture_browser_startup_seconds` measures two consecutive phases. The
capture Pod submits the durations with its result. The `webshotd` replica
that accepts the result observes each completed startup once, including
both launches on an HTTP retry. Navigation failures still count. A browser
that never reached navigation or whose result was rejected contributes
no observations.

| Phase | Interval |
| --- | --- |
| `chromium` | Launching Chromium through validation of its loopback DevTools endpoint |
| `devtools` | Connecting to DevTools and preparing the page and interception before navigation |

Estimate p95 in seconds across replicas with

```promql
histogram_quantile(0.95, sum by (phase, le) (rate(capture_browser_startup_seconds_bucket[5m])))
```

### Diagnosing congestion

Each replica allows one active request per capture attempt. The
`capture_requests_total` counter records `admitted` when the attempt gets
its slot and `rejected` when another request holds it. Rejections include
HTTP 429 and concurrent duplicate result submissions (HTTP 409). The
operations are `assignment`, `policy` and `result`. For public and admin API
requests, check `api_requests_rejected_total` separately.

```promql
sum by (operation) (increase(capture_requests_total{admission="rejected"}[5m]))
```

When both upload slots are occupied, other attempts wait before sending
their result bodies. The `capture_result_upload_wait_seconds` histogram
records only requests that queued, including canceled and expired waits.
Its count captures short bursts between scrapes. Compare upload bytes with
`process_resident_memory_bytes` on the same replica. Decoding, database writes
and archive creation use additional memory.

After submission, the shared count of unfinished results includes those in
archive creation or publication. Subtract the sum of `capture_results_processing`
across replicas to estimate how many are waiting. Finished jobs drop out
before Pod cleanup. The `capture_result_wait_seconds` histogram records the
time from the database write to each processing start, including recovery
on another replica. Use the oldest age to spot results still waiting.

When uploads queue on a replica or at least ten saved results remain unfinished
across replicas, `capture_pending_pod_limit` drops from one to zero.
The limit stays at one while a Pod waits for a node. Check
`capture_scheduling_pauses_total` for pauses between scrapes. If
`capture_queue_pending` grows during a pause, check for pending job
timeouts. Jobs keep their original deadlines while waiting for capacity.

Compare successful jobs per second and the 95th percentile of the wait
over the same interval.

```promql
sum(rate(capture_jobs_finished_total{result="succeeded"}[5m]))
```

```promql
histogram_quantile(0.95, sum by (le) (rate(capture_result_wait_seconds_bucket[5m])))
```

The [capture load test](workflows.md#capture-load-test) exercises both
submission and processing on a local database.

## Collection and export

The OpenTelemetry Collector runs on each node as the `otel-collector`
DaemonSet. It tags signals with namespace, Pod, Deployment and node.
It reads `webshot` and `webshot-capture` logs from read-only `/var/log/pods`
mounts as root with all capabilities dropped. Its `webshot-observability`
namespace uses `privileged` Pod Security.

| OTLP/HTTP setting | URL |
| --- | --- |
| `daemon.tracing.endpoint` | Full collector URL for `webshotd` protobuf spans, including `/v1/traces`. HTTPS uses the OS trust store. |
| `observability.otlpEndpoint` | Backend base URL. The collector appends `/v1/traces`, `/v1/metrics` and `/v1/logs`. |

Production deploys only the collector. Deployment fails if the backend URL
in `deploy/values/instance.yaml` is empty or a placeholder. Both URLs require
HTTP or HTTPS without credentials, queries or fragments. Neither setting
supports authentication headers.

`daemon.tracing.sample_ratio` controls new root traces. Incoming W3C sampling
decisions (`traceparent`, `tracestate`) are honored by `webshotd`. No baggage
is propagated and no client trace headers are sent to captured sites. Setting
`daemon.tracing.enabled` to `false` suppresses all spans but keeps trace IDs in logs.

The exporter logs failures, drops new spans when its queue fills and has
five seconds to flush on shutdown.
The collector drops telemetry after exhausting retries. Captures continue.
