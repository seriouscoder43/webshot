# Self-hosting Webshot

Deploy Webshot with Helm and Helmfile using published images. The operator
provides a Kubernetes cluster, two PostgreSQL databases, an S3-compatible
archive bucket, a public Gateway and a backend for
[telemetry](observability.md).

## Prepare the deployment

Use a cluster with Cilium network enforcement, admission policies and
resource quotas. Prepare and designate Linux capture nodes for the IPv4
capture runtime. Only nodes that pass the checks run by `verify-isolation`
can host [capture Pods](architecture.md).

Start from the example instance values. Supply the cluster context, image
digests, public hostname, endpoints and Secret names. Choose whether to
use an existing cert-manager installation or have Helmfile install it.
Keep credentials out of Helm values.

Route Gateway traffic only to the `public` port of `webshotd` for the
public API and replay. Keep the admin API, capture protocol and `egressd`
private. ReplayWeb.page needs direct read access to the archives and
permission to fetch them across origins.

## Deploy and verify

Review the rendered manifests before syncing.

```sh
helmfile -e prod template
```

On the first installation, let Helmfile create the namespaces. Provision
the Secrets, run migrations and grant the runtime roles access to the new
tables before starting `webshotd` and `egressd`. Then sync the full
deployment.

```sh
helmfile -e prod sync
```

Wait for migrations and node verification to succeed. Choose a page
allowed by the capture policy. Capture it and confirm that the page and
its resources load on replay.

## Maintain the deployment

Schedule a maintenance window for changes to capture images or isolation
policy and for incompatible [API or schema changes](contracts.md). Stop
new submissions, drain jobs and confirm that capture Pods have stopped.
Resume submissions only after verification succeeds.
