# Observability

Every environment runs an OpenTelemetry Collector DaemonSet in the
`otel-collector` release and `webshot-observability` namespace. Each node's
[collector](../deploy/observability/collector-values.yaml.gotmpl) forwards
logs, metrics and traces to `observability.otlpEndpoint` over OTLP/HTTP.

- Traces. `webshotd` sends spans to the collector Service configured in
  `daemon.tracing.endpoint`. See [tracing](tracing.md).
- Metrics. The collector scrapes `/service/monitor` on the `admin` port of each
  `webshotd` Pod on its node. The `webshotd` NetworkPolicy admits traffic on
  that port only from collector Pods.
- Logs. The collector tails `/var/log/pods` for the `webshot` and
  `webshot-capture` namespaces. It parses `webshotd` JSON log lines into
  records with level, time, message and trace context.

The collector attaches the namespace, Pod, Deployment and node to each
signal. It reads Pod logs as root through read-only hostPath mounts, with
all Linux capabilities dropped. Its namespace uses the `privileged` Pod
Security level. If the backend remains unreachable after retries, the collector drops
telemetry. Captures continue.

## Capture metrics

Each `webshotd` replica reads the same counts from PostgreSQL on each scrape.
Summing these gauges across replicas counts the same work multiple times.

| Gauge | What it counts |
| --- | --- |
| `capture_queue_pending` | Pending jobs, including those waiting for a Pod to start |
| `capture_reservations` | Attempts with `reserved` set, including finished jobs awaiting Pod cleanup |
| `capture_termination_unconfirmed` | Reserved attempts for finished jobs without confirmed Pod termination |

Each replica also reports its own counters. `capture_jobs_created_total` counts
new jobs. `capture_captures_total` counts jobs that the replica finishes after
they start running, including failures and jobs that reuse a stored capture.
`capture_duration_ms_sum` adds the time from job start to finish in milliseconds.
The [job span](tracing.md#reading-a-capture-trace) also includes the queue wait.

The `result` label on the completion and duration counters corresponds to
`status` in the API and `webshot.job.outcome` in traces. For `errors_total`,
`component` and `op` correspond to `component` and `operation` in logs.
`component="crawler", op="run"` covers the whole job processing step. Check
the error details for database and S3 failures as well as browser errors.

## Development

The dev environment also runs `grafana/otel-lgtm` (Grafana with Prometheus,
Loki and Tempo) as the `lgtm` Deployment in `webshot-observability`, and points
the collector at it. Its data uses an `emptyDir` and disappears with the Pod.
`proj:devUp` prints the local Grafana URL. Grafana allows anonymous admin
access. Explore lists Tempo for traces, Prometheus for metrics such as
`capture_captures_total`, and Loki for logs.

The [`lgtm` Deployment](../deploy/charts/foundation/templates/dev-lgtm.yaml)
sets `GOMEMLIMIT` so Grafana and Tempo collect garbage before they crowd out
the Pod's file cache. The collector, `lgtm` and capture Pods share the
[development VM's resources](../deploy/cluster/vm.json).

## Production

Production deploys only the collector. Set `observability.otlpEndpoint` in
`deploy/values/instance.yaml` to the OTLP/HTTP base URL of your telemetry
backend. See the [instance example](../deploy/values/instance.example.yaml).

The collector appends `/v1/traces`, `/v1/metrics` and `/v1/logs`. The endpoint is
required. Deployment fails while it is empty or a placeholder. Credentials in the
URL are rejected, and authentication headers are not currently exposed.
The [production values](../deploy/values/prod.yaml) set
`daemon.tracing.sample_ratio` for new root traces.
