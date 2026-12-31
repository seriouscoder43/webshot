# Observability

Open the Grafana URL printed by [the local deployment](workflows.md).
In Explore, use Tempo for traces, Loki for logs and Prometheus for
metrics. Treat anyone who can reach local Grafana as an administrator.
Save any data you need before replacing its Pod.

## Investigate a capture

Search Tempo for the job UUID in `webshot.job.id` or the `trace_id`
from the `webshotd` request log. A sampled trace follows the job beyond
the initial HTTP response, even when another `webshotd` replica finishes it.

Compare time spent in the queue with time spent processing the result
and uploading the archive. For Chromium activity, check startup metrics
and the logs from `captured`. Diagnostics can contain page content and URLs.

## Monitor the deployment

Watch how many jobs finish, fail or time out. When the queue grows,
check whether capture nodes are eligible and whether uploads or saved
results are waiting for processing. A finished job can still have a Pod
awaiting cleanup. Investigate unconfirmed terminations before releasing
capacity.

In [production](selfhost.md), the OpenTelemetry Collector forwards
traces, metrics and logs to the operator's backend. Captures can
continue during an export failure, so gaps in telemetry can also
indicate a collection problem.
