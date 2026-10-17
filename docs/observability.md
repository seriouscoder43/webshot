# Observability

Every environment runs an OpenTelemetry Collector DaemonSet (`otel-collector`
release, namespace `webshot-observability`). It gathers three signals on each node
and forwards them over OTLP/HTTP to `observability.otlpEndpoint`:

- Traces: `webshotd` exports spans to the node-local collector Service
  `otel-collector.webshot-observability.svc:4318`. See [tracing](tracing.md).
- Metrics: the collector scrapes `/service/monitor` on the `webshotd` admin port
  8081 every 15 seconds, only for Pods on its own node. The `webshotd`
  NetworkPolicy admits port 8081 from collector Pods and nothing else.
- Logs: the collector tails `/var/log/pods` for the `webshot` and
  `webshot-capture` namespaces. JSON lines from `webshotd` become structured
  records with level, time, message and trace context, so a log record links to
  its trace.

Kubernetes metadata (namespace, Pod, Deployment, node) is attached to every
signal. The collector reads Pod logs as root without capabilities through
read-only hostPath mounts, so its namespace uses the `privileged` Pod Security
level. It exports nowhere else: an unreachable endpoint drops telemetry after
retries but never affects captures.

## Development

The dev environment also runs `grafana/otel-lgtm` (Grafana with Prometheus,
Loki and Tempo) as the `lgtm` Deployment in `webshot-observability`, and points
the collector at it. Its data uses an `emptyDir` and disappears with the Pod.
`proj:devUp` forwards Grafana to `http://127.0.0.1:13000` (anonymous admin).
Explore lists Tempo for traces, Prometheus for metrics such as
`capture_captures_total`, and Loki for logs. Dev samples every trace.

The viewer requests 768 MiB and is limited to 1.5 GiB and two CPUs. Its Go
components run with `GOMEMLIMIT=300MiB` each, so Grafana and Tempo collect
garbage before they crowd out the Pod's file cache. The collector is limited to
384 MiB and one CPU. Both share the 6 GiB development VM with capture Pods.

## Production

Production deploys only the collector. Set the OTLP/HTTP base URL of your
telemetry backend in `deploy/values/instance.yaml`:

```yaml
observability:
  otlpEndpoint: https://otlp.example
```

The collector appends `/v1/traces`, `/v1/metrics` and `/v1/logs`. The endpoint is
required; deployment fails while it is empty or a placeholder. Credentials in the
URL are rejected, and authentication headers are not currently exposed.
Production samples 10% of new root traces (`daemon.tracing.sample_ratio`).
