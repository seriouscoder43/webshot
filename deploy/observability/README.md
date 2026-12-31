# Collect and interpret Webshot telemetry

## Configure export

The `otel-collector` DaemonSet runs the OpenTelemetry Collector on each
node. It receives traces, scrapes each local `webshotd` Pod on the admin
endpoint `/service/monitor` and reads Pod logs. The `scrape_interval`
setting in `collector-values.yaml.gotmpl` controls how often it fetches
metrics. Production requires an external OTLP/HTTP backend.

| Setting | Destination |
| --- | --- |
| `daemon.tracing.endpoint` | Full OpenTelemetry Collector URL for protobuf spans from `webshotd`, including `/v1/traces` |
| `observability.otlpEndpoint` | Backend base URL to which the OpenTelemetry Collector appends `/v1/traces`, `/v1/metrics` and `/v1/logs` |

Use HTTP or HTTPS URLs without credentials, queries or fragments.
Neither setting accepts authentication headers. Replace the backend
placeholder in `deploy/values/instance.yaml` before deploying.

The OpenTelemetry Collector tags signals with namespace, Pod, Deployment
and node. It reads logs for `webshot` and `webshot-capture` through
read-only `/var/log/pods` mounts as root with all capabilities dropped.
Its `webshot-observability` namespace uses privileged Pod Security.

`daemon.tracing.sample_ratio` controls new root traces. `webshotd` honors
incoming W3C sampling decisions. It propagates no baggage and sends no
client trace headers to captured sites. Setting `daemon.tracing.enabled`
to `false` suppresses spans and keeps trace IDs in logs. In `webshotd`,
the span exporter drops new spans when its queue fills. At shutdown it
tries to flush queued spans before the deadline. The OpenTelemetry
Collector drops telemetry when retries run out.

## Follow one job

Search for the job UUID in `webshot.job.id` or use the submission log's
`trace_id`. Match spans to JSON logs by `trace_id` and `span_id`.

| Span | Interval |
| --- | --- |
| `capture.job` | Creation through finalization, including the queue and any S3 upload |
| `capture.wait` | Creation until the job enters `running` |
| `capture.browser` | Reading and validating results, checking Pod status if needed and building the archive in `webshotd` |

`capture.browser` measures work in `webshotd`. For time inside Chromium,
use startup metrics and logs from `captured`, which exports no spans.
For a job that never entered `running`, check the timeout counters and
API status.

HTTP spans use route templates and record 4xx responses without marking
them as server errors. Completion logs include method, route, status and
duration. Spans omit raw errors, request bodies, captured URLs, SQL text,
arguments and credentials. Restrict access to detailed logs.

## Measure outcomes

Use `capture_jobs_created_total` for new jobs and
`capture_jobs_finished_total` for all completions, including jobs that
failed before starting. The `result` label matches the API status and
`webshot.job.outcome` on job spans. Break down
`capture_jobs_timed_out_total` by `stage` to distinguish timeouts while
pending from those while running.

Sum the rates across `webshotd` replicas to get successful jobs per second.

```promql
sum(rate(capture_jobs_finished_total{result="succeeded"}[5m]))
```

Mean execution time in milliseconds excludes queue time and jobs that
never started. It includes failures after startup and reused captures.

```promql
sum(rate(capture_duration_ms_sum[5m])) / sum(rate(capture_captures_total[5m]))
```

For `errors_total`, match `component` and `op` to `component` and
`operation` in logs. The pair `crawler` and `run` covers database and
S3 failures as well as browser failures.

## Diagnose congestion

Use `max` across `webshotd` replicas for shared gauges. Each replica reads
the same PostgreSQL state.

| Shared gauge | What to check |
| --- | --- |
| `capture_queue_pending` | Jobs waiting in the queue or for a Pod to start |
| `capture_reservations` | Attempts still reserved, including Pod cleanup |
| `capture_termination_unconfirmed` | Reserved attempts for finished jobs without confirmed Pod termination |
| `capture_results_unfinished` | Saved results on running jobs, including those being processed |
| `capture_oldest_result_age_seconds` | Age of the oldest unfinished result, zero when none remain |

Scheduling. `capture_pending_pod_limit` shows how many pending Pods
each `webshotd` replica allows across the deployment. Zero means that
replica has paused new Pod requests because uploads are queued locally
or saved results have built up across replicas. Check
`capture_scheduling_pauses_total` for pauses between scrapes. Jobs retain
their deadlines during a pause.

Request admission. Each `webshotd` replica rejects overlapping
requests for the same attempt. `capture_requests_in_flight` includes
queued uploads. `capture_requests_total` records admission by operation.
Rejections include concurrent duplicate results (409) and other busy
attempts (429).

```promql
sum by (operation) (increase(capture_requests_total{admission="rejected"}[5m]))
```

For API 429s, inspect `api_requests_rejected_total` by `limit`
(`public`, `admin` or `capture_queue`).

Upload capacity. Compare `capture_result_uploads_waiting` with
`capture_result_uploads_in_flight` on the same replica. The
`capture_result_upload_wait_seconds` histogram includes only queued
requests, including canceled and expired waits. Its count catches bursts
between scrapes. Compare `capture_result_upload_bytes_in_flight` with
`process_resident_memory_bytes`. Decoding, database writes and archive
creation need memory beyond the encoded bytes read so far.

Result processing. Subtract the sum of `capture_results_processing`
from the shared unfinished count to estimate the backlog. The wait
histogram measures time from saving a result to each processing start,
including recovery on another replica. Compare p95 wait in seconds with
throughput over the same interval. Check the oldest result age for work
that has yet to start.

```promql
histogram_quantile(0.95, sum by (le) (rate(capture_result_wait_seconds_bucket[5m])))
```

## Measure browser startup

`capture_browser_startup_seconds` separates Chromium launch through
DevTools endpoint validation (`chromium`) from connecting and preparing
the page and interception (`devtools`). Certificate setup precedes both.

The `webshotd` replica accepting the result records each launch that reached
navigation, including launches for HTTP retries. Navigation failure
still counts. Rejected results and launches that failed before navigation
contribute no observations.

Estimate p95 in seconds across replicas for each phase.

```promql
histogram_quantile(0.95, sum by (phase, le) (rate(capture_browser_startup_seconds_bucket[5m])))
```
