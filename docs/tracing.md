# Tracing

`webshotd` exports OpenTelemetry spans using OTLP/HTTP with protobuf encoding.
The [shared Helm values](../deploy/values/common.yaml) enable tracing with
`daemon.tracing.enabled` and send spans to the `otel-collector` Service in
`webshot-observability`. Set `daemon.tracing.endpoint` to the collector's
full traces URL, including `/v1/traces`.

The collector must be reachable over HTTP or HTTPS. HTTPS uses the OS trust
store. The URL cannot contain credentials, query strings or fragments.
The exporter has no settings for authentication headers or custom CAs.

The service name is `webshotd`. `daemon.tracing.sample_ratio` applies to
new root traces, while valid incoming W3C `traceparent`/`tracestate` sampling
decisions are preserved. A disabled exporter records no spans, including requests
with sampled remote parents. Trace IDs are still available for log correlation.

## Reading a capture trace

HTTP spans cover routing, request limits, handlers and error responses. Span
names use route templates so requests with different UUIDs share a name.
A new capture job continues its submission trace, even if another `webshotd`
replica finishes it. Ending the HTTP request does not cancel the job.

| Span | What it measures |
| --- | --- |
| `capture.job` | Time since job creation, including the queue, browser runs, processing the attempt result, any S3 upload and recording the final status |
| `capture.wait` | Time from job creation until the job starts running |
| `capture.browser` | Time `webshotd` spends reading and checking the attempt result and, on success, building the WACZ. If the result is missing, this can include checking the Pod's status. |

`captured` does not export spans for Chromium startup or response collection.
To investigate a slow browser run, check the capture Pod's logs.
`webshotd` also traces purges, periodic cleanup, PostgreSQL connection waits
and queries, and S3 uploads and deletes. The S3 credential writer logs renewal
failures and the expiry times of issued credentials.

Spans include job UUIDs to correlate background work. They exclude request
bodies, captured URLs, SQL text and arguments, credentials and raw error
messages. `webshotd` accepts trace headers on incoming requests. Requests to captured websites carry no
trace headers from the submitting client. No baggage is propagated.

The JSON logger adds `trace_id` and `span_id` to context-aware log calls.
HTTP completion logs include method, route template, status and duration. Job and
request errors carry their active trace context. Error details remain in
logs. Failed spans record error status and type. HTTP client errors retain
their status attribute without being classified as server errors.

The [exporter](../internal/telemetry/tracing.go) batches spans and drops new
spans when its queue fills. `webshotd` logs export failures and continues
processing capture jobs. On [shutdown](../internal/daemon/daemon.go), it
waits for background work to finish and sets a deadline for flushing traces.

Trace export needs only the collector's HTTP endpoint. `webshotd` uses its
Kubernetes client to manage capture Pods. The collector forwards traces to
the [telemetry backend](observability.md#production) configured by
`observability.otlpEndpoint`.
