# Observability

Open the Grafana URL from [`proj:devUp`](workflows.md). In Explore, use Tempo
for traces, Prometheus for metrics and Loki for logs. Development allows
anonymous Grafana admin access and stores telemetry only for the life of
the [`lgtm` Pod](../deploy/charts/foundation/templates/dev-lgtm.yaml).

## Reading a capture trace

Find a sampled `webshotd` trace using the HTTP log's `trace_id` or the job
UUID in `webshot.job.id`. The job continues its submission trace after the
request ends, even if another replica finishes it.

| Span | What it measures |
| --- | --- |
| `capture.job` | Job creation through final status, including queue time, browser runs and any S3 upload |
| `capture.wait` | Job creation until the job enters `running` |
| `capture.browser` | Reading and validating results, checking Pod status if needed and building the WACZ in `webshotd` |

For Chromium startup and response collection, check capture Pod logs.
`captured` exports no spans. `webshotd` also traces PostgreSQL connection
waits and queries, S3 uploads and deletes, purges and cleanup.

Match spans to JSON logs by `trace_id` and `span_id`. HTTP spans use route
templates. Completion logs include method, route, status and duration.
HTTP spans record 4xx responses without marking them as server errors.
Failed spans record status and error type. Spans omit raw errors, request
bodies, captured URLs, SQL text and arguments, and credentials.

## Capture metrics

The collector scrapes each local `webshotd` Pod at `/service/monitor` every
15 seconds. The [NetworkPolicy](../deploy/charts/foundation/templates/network.yaml)
restricts the `admin` port to collector Pods.

**Do not sum gauges across replicas.** Each reads the same PostgreSQL counts.

| Shared gauge | What it counts |
| --- | --- |
| `capture_queue_pending` | Pending jobs, including those waiting for a Pod to start |
| `capture_reservations` | Reserved attempts, including those awaiting Pod cleanup |
| `capture_termination_unconfirmed` | Reserved attempts for finished jobs without confirmed Pod termination |

| Counter per replica | What it counts |
| --- | --- |
| `capture_jobs_created_total` | New jobs |
| `capture_jobs_finished_total` | All jobs that succeeded or failed, including scheduling failures and queue timeouts |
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

## Collection and export

The [OpenTelemetry Collector](../deploy/observability/collector-values.yaml.gotmpl)
runs on each node as the `otel-collector` DaemonSet. It tags signals with
namespace, Pod, Deployment and node.
It reads `webshot` and `webshot-capture` logs from read-only `/var/log/pods`
mounts as root with all capabilities dropped. Its `webshot-observability`
namespace uses `privileged` Pod Security.

| OTLP/HTTP setting | URL |
| --- | --- |
| [`daemon.tracing.endpoint`](../deploy/values/common.yaml) | Full collector URL for `webshotd` protobuf spans, including `/v1/traces`. HTTPS uses the OS trust store. |
| [`observability.otlpEndpoint`](../deploy/values/instance.example.yaml) | Backend base URL. The collector appends `/v1/traces`, `/v1/metrics` and `/v1/logs`. |

Production deploys only the collector. Deployment fails if the backend URL
in `deploy/values/instance.yaml` is empty or a placeholder. Both URLs require
HTTP or HTTPS without credentials, queries or fragments. Neither setting
supports authentication headers.

`daemon.tracing.sample_ratio` controls new root traces. `webshotd` honors incoming
W3C sampling decisions (`traceparent`, `tracestate`). It propagates no baggage
and sends no client trace headers to captured sites. Setting
`daemon.tracing.enabled` to `false` suppresses all spans but keeps trace IDs in logs.

The [exporter](../internal/telemetry/tracing.go) logs failures, drops new
spans when its queue fills and has five seconds to flush on shutdown.
The collector drops telemetry after exhausting retries. Captures continue.
