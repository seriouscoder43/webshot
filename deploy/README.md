# Deploy and maintain Webshot

Run Helmfile from the repository root with the production context set in
`deploy/values/instance.yaml`. Deploying published images requires Helm
and Helmfile. Building images from source also requires Nix.

## Publish production images

Use immutable OCI indexes covering Linux amd64 and arm64. To publish
your own, unpack both native image bundles from the same CI revision.
Authenticate to the registry and run the following command with the
pinned Go toolchain, Skopeo and Crane.

```sh
go run ./cmd/proj publish-images ./images-amd64 ./images-arm64 registry.example/webshot ./images.yaml
```

The command validates the native archives before publishing. It checks
both platforms in each published index before replacing the output file.
Copy the resulting `images` mapping into the instance values.

## First installation

1. Prepare and label capture nodes as described in `deploy/cluster/README.md`.
   Configure the public Gateway and bucket access using
   `deploy/gateway/README.md`.
2. Fill in the instance values and provision both databases using
   `deploy/values/README.md`. Arrange ownership of any existing resources
   before installing the charts. Helmfile does not adopt them.
3. Review the rendered manifests. Install `foundation` to create the
   namespaces, admission and network policies, Services and certificates.

   ```sh
   helmfile -e prod template
   helmfile -e prod -l name=foundation sync --include-needs
   ```

4. Provision the credential Secrets in `webshot`. Run the migration Job
   before granting access to the new tables.

   ```sh
   helmfile -e prod -l name=initialization sync --include-needs
   ```

5. Grant the runtime roles access, including the column permissions for
   `egressd` described in `deploy/values/README.md`. Sync the remaining
   releases and check their status.

   ```sh
   helmfile -e prod sync
   helmfile -e prod status
   ```

6. Wait for node verification and readiness. Check `capture.httpsOnly`
   and `capture.allowlistOnly` in the effective values. If an allowlist
   is required, use the private admin API to allow a test page and its
   resources. Capture the page and verify replay before opening submissions.

Helmfile installs `foundation`, `initialization` and `daemon` in that order
in the `webshot-infra` release namespace. The `daemon` release starts
`webshotd`, `egressd` and `verify-isolation`. Each revision waits for
`verify-isolation` to confirm that all designated nodes passed. A failed
verification Job stops the sync.

The `otel-collector` release depends on `foundation`. The OpenTelemetry
Collector exports to the backend configured in the instance values.

In dev and CI, Helmfile also installs Cilium. The `foundation` release
includes PostgreSQL, SeaweedFS, nginx fixtures and Grafana. The
`initialization` release creates the databases and configures the bucket
and replay CORS. After manually renewing fixture certificates, restart
the `fixtures` Deployment so nginx loads them.

## Maintenance

Schedule downtime for changes to capture images, isolation policy, kubelet
settings or the inspection CA key or trust root. Use the same procedure
for incompatible schema or configuration changes.

1. Stop accepting `POST /v1/capture`. Let outstanding jobs finish or fail
   them, then confirm Pod termination. Drain before removing a deployment
   as well.
2. Scale down `webshotd` and `egressd` before making the change. Kubernetes
   updates them separately.
3. Review the values and run `helmfile -e prod sync`. Confirm readiness
   and node verification before resuming submissions. After replacing the
   CA, check that the new certificate has reached `webshotd` and `egressd`.

If migration fails, inspect the logs of the failed `webshot-migrate-<hash>`
Job in `webshot`. Repair the cause, delete the failed Job and rerun the
sync. Completed initialization Jobs with unchanged inputs stay complete.
Migrations have no automatic rollback.

Inside devenv, use `proj:devStatus` or `proj:prodStatus` to inspect releases
and `proj:devLogs` or `proj:prodLogs` to read logs from `webshotd` and
`egressd`. To sync `initialization` and its prerequisites, run
`proj:devDbMigrate` or `proj:prodDbMigrate`. `proj:prodUp` runs the full
production sync.

## Unconfirmed Pod termination

Alert on `capture_termination_unconfirmed` and check `capture_reservations`.
A job can finish while Chromium is still running. An unreachable node, a
missing Pod or an ambiguous create request can leave an attempt reserved.

Identify the attempt in PostgreSQL and match its Pod UID and node.
Recover the kubelet or fence the node. Before manually releasing the
reservation, prove that the processes cannot run and record the evidence.
Never force-delete a finalizer to recover capacity on an unreachable node.
