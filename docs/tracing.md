# Tracing

`webshotd` exports OpenTelemetry spans using OTLP/HTTP with protobuf encoding.
Configure the collector's full traces URL under `daemon` in `deploy/values/`:

```yaml
daemon:
  tracing:
    enabled: true
    endpoint: http://otel-collector:4318/v1/traces
    sample_ratio: 1.0
```

Tracing export is disabled by default. To receive spans, provide a reachable
collector; there is no alternate exporter. The endpoint includes the path and accepts HTTP
or HTTPS using the system trust store. URL credentials, query strings and
fragments are rejected. Authentication headers and custom trust configuration
are not currently exposed. Configuration uses YAML, not new environment variables.

The service name is `webshotd`. Sampling is parent-based: the ratio applies to
new root traces, while valid incoming W3C `traceparent`/`tracestate` sampling
decisions are preserved. A disabled exporter records no spans, including requests
with sampled remote parents. Trace IDs are still available for log correlation.

HTTP spans cover routing, admission, handlers and error responses. Names use route
templates, including for requests containing UUIDs. An accepted capture continues
the submission trace using the service's cancellation lifetime, so finishing or
canceling the HTTP request does not cancel the capture. The job span covers queue
wait, browser execution, PostgreSQL queries, object upload and terminal state
persistence. Purges and periodic cleanup are traced too. Browser attempts include
startup, collection and archive construction. PostgreSQL pool waits and named
SQL operations and S3 uploads and deletes have separate client spans. The S3
credential writer logs renewal failures and issued expiration times.

Spans exclude request bodies, captured URLs, SQL text/arguments, credentials and
raw error messages. Job IDs are included to correlate asynchronous work. Trace
headers are consumed at the service's HTTP boundary; they are not injected into
requests sent to captured websites. No baggage is propagated.

The existing JSON logger adds `trace_id` and `span_id` to context-aware log calls.
HTTP completion logs include method, route template, status and duration. Job,
request errors carry their active trace context. Error details remain in
logs; failed spans record error status and type. HTTP 4xx responses retain their
status attribute without being classified as server errors.

Export uses a bounded asynchronous queue (2048 spans, batches of up to 512), a
one-second batch interval and a five-second export timeout. A full queue can drop
spans rather than block requests. Collector failures are reported through the
structured logger; tracing is best-effort and does not stop captures. Shutdown
waits for service work and then allows up to five seconds to flush tracing.

In Kubernetes, the Helm values enable export to the deployed collector Service,
which routes traces to the configured backend; no Kubernetes API client is needed
in `webshotd`. See [observability](observability.md).
The NixOS module exposes the same settings through `services.webshot.tracing`:
`enable`, `endpoint`, and `sampleRatio`.
