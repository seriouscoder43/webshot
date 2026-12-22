# Development and verification

Run project tasks from the repository root.

```sh
devenv tasks run proj:check     # Check Go formatting, run vet and test with -race
devenv tasks run proj:devUp     # Build, deploy and print local URLs
devenv tasks run proj:devTest   # Run the full suite against the deployment
```

## Local deployment

`proj:devUp` builds native images and starts a hardware-accelerated
QEMU guest with single-node k3s and a registry. It checks readiness on every
run, pushes images, runs `helmfile -e dev sync` and starts port forwarding.

Open the public `webshotd` URL for capture and replay. The first start needs
free loopback ports for the public API, admin API, SeaweedFS S3 and
[Grafana](observability.md). Subsequent runs reuse the forwards for the same
Kubernetes context and wait for them to reconnect after rollouts.

If forwarding times out, inspect the logs in `build/dev/webshotd-forward/`.
To restart just the forwards, run `devenv tasks run proj:devForwardStop` from
the environment that started them, then `devenv tasks run proj:devForward`.

The VM uses dedicated SSH keys and pinned host keys, with no shared host
directories, agent forwarding or host Docker access. SSH tunnels expose the
Kubernetes API and registry on loopback. Startup adds the dev context to
`~/.kube/config` and preserves the current selection. Stop the VM before
applying changes to its ports, CPU, memory or disk size.

Local volumes survive Pod rollouts.

| Task | Effect |
| --- | --- |
| `proj:devForward` / `proj:devForwardStop` | Start or stop the service forwards independently |
| `proj:devVMBuild` / `proj:devVM` | Build or start the VM |
| `proj:devVMStop` | Stop forwards and the VM |
| `proj:devDown` | Stop forwards and delete the cluster and its volumes, keeping registry layers |
| `proj:devRegistryDown` | Stop the registry and keep its data |
| `proj:devRegistryDelete` | Stop the registry and delete its data |
| `proj:devVMDelete` | Stop the VM and delete its disk and keys, including all cluster and registry data |

## Checks and tests

After [OpenAPI changes](contracts.md), run `proj:generate` to regenerate Go types.

`proj:devTest` and `proj:devTestFailFast` run unit, PostgreSQL, browser, WACZ,
replay and S3 recovery tests with a timeout. They stop forwards
before testing and restore them afterward. Rerun `proj:devUp` after image
changes because tests use the existing deployment.

Run `go run ./cmd/proj check` or `go run ./cmd/proj test -mode dev`
directly.

- `go test ./deploy` uses Helm to check dev and production manifests offline.
- `-tags integration` starts a local PostgreSQL process for database tests.
- `-tags integration,browserintegration` adds browser tests. Run
  `proj:devForwardStop` first and `proj:devForward` afterward. The fixtures
  need free loopback ports for the APIs and S3.

Pass browser flags after `-args`. Use `-browser-url` and `-browser-admin` to
change API ports. The S3 port is fixed. Use `-browser-context`,
`-browser-kubeconfig` and `-browser-config` to override the dev context,
kubeconfig and generated host configuration.

### Capture load test

CI checks that uploads wait for capacity, other attempts can still get
assignments and policy decisions, and expired requests release their slots.
It runs three Linux workloads in separate processes for independent peak
memory readings. The first sends three waves of twelve near-limit results.
The second queues 36 jobs in PostgreSQL and lets `webshotd` decide when to
start each one. Both use production settings. The dev workload sends eight
larger results at once.

```sh
go test -count=1 -tags integration,loadtest -run '^TestCaptureLoad$' -v ./integration
go test -count=1 -tags integration,loadtest -run '^TestCaptureLoad$' -v ./integration \
  -args -load-queued 36
go test -count=1 -tags integration,loadtest -run '^TestCaptureLoad$' -v ./integration \
  -args -load-profile dev -load-waves 1 -load-concurrency 8
```

Each wave starts once the preceding uploads return, while archive creation
can continue. The queued workload simulates immediate Pod startup and capture
so the dispatcher controls the arrival rate. It samples the upload queue and
unfinished results about every 100 ms and reports scheduling pauses.
The test drives the capture HTTP client and listener, PostgreSQL, WACZ creation,
the S3 client and job finalization. It supplies synthetic captures with 80
resources, simulates Pod lifecycle and sends archives to a local HTTP receiver.
It omits browser execution, Kubernetes scheduling and remote storage latency.

The test uses the chart's CPU limit for Go parallelism and compares peak
process RSS with the `webshotd` memory limit. RSS includes the shared input
and local HTTP endpoints. PostgreSQL runs separately. The test runs without a
Pod memory cap and can exceed the configured limit.

The check fails on unexpected rejections, missed job deadlines, failed or
stranded jobs, missing uploads, leftover reservations or excess memory. Throughput and
[result wait times](observability.md#diagnosing-congestion) are diagnostic.
Compare them on similar hardware.

For 96 captures, append `-args -load-waves 12 -load-concurrency 8` to the
first command or use `-load-queued 96` in the second.

## Helm releases

Preview manifests with `helmfile -e dev template`. After pushing images,
redeploy with `helmfile -e dev sync`. Helmfile
installs Cilium in dev and CI and cert-manager when `certManager.install`
is enabled. It waits for readiness and Job completion. Failures stop the sync.

1. `foundation` creates namespaces, policies, Services and certificates. Dev
   and CI also get PostgreSQL, SeaweedFS, nginx fixtures and Grafana. The
   [OpenTelemetry Collector](observability.md#collection-and-export) depends on this release.
2. `initialization` runs migrations. In dev and CI it also creates databases
   and configures S3 and CORS. Unchanged inputs preserve completed Jobs.
3. `daemon` deploys `webshotd`, `egressd` and the isolation verifier. Each
   revision waits for [node verification](architecture.md#node-verification-and-deployment).

| Task | Purpose |
| --- | --- |
| `proj:devStatus` / `proj:prodStatus` | Inspect releases |
| `proj:devLogs` / `proj:prodLogs` | Read `webshotd` and `egressd` logs |
| `proj:devDbMigrate` / `proj:prodDbMigrate` | Sync `initialization` and its prerequisites |
| `proj:prodUp` | Run `helmfile -e prod sync` with the [production settings](selfhost.md) |

## Images and cleanup

`proj:devBuild` and `proj:prodBuild` use Nix to build
native OCI archives. Nix keeps the latest successful image bundle and VM
through the garbage collection roots `build/images/bundle` and
`build/dev/vm/runner`. The `-inputs` links retain their build dependencies.

Dev and CI push with Skopeo when an image or its
digest record is missing. A digest mismatch or failed push stops the task.
Once all images match, the task atomically replaces `build/dev/images.yaml`.

Preview obsolete Webshot images with `proj:devCleanPreview`. Run `proj:devClean`
to remove unused node images and registry manifests. Cleanup
protects Helm, Pod and runtime references and the current build, including
partial pushes. It stops the registry for garbage collection and restarts it.
Avoid concurrent builds, Helmfile syncs and registry writes.

## Hosted CI and dependency scans

GitHub Actions runs `proj:ci`.
`proj:ciUp` uses kind and a registry on the runner's rootful Docker
daemon. CI runs vet, scans and the full suite, then
exports native image bundles for [production publishing](selfhost.md).

`proj:vulncheck` fails on findings. `proj:ciVulncheck` reports them as warnings.
Both require network access and fail on scan or configuration errors.
They check reachable Go code with govulncheck, pinned npm packages against
OSV and image runtime dependencies against NVD.

Resolve ambiguous NVD vendors in product mappings.
For exceptions, specify the package version, CVEs, reason, public evidence
and expiry. Stale mappings, expired exceptions and CVEs that no longer
match fail the scan.
