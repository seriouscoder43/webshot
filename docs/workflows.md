# Development and verification

The devenv shell keeps Go module downloads, installed commands, build/test caches,
temporary files and `go env -w` settings under `build/.go/`.
[devenv.nix](../devenv.nix) sets `CGO_ENABLED` and `GOTOOLCHAIN` for the
shell, its tasks and every Go build in the Nix sandbox. They use the pinned
Go toolchain with cgo disabled. Sandbox builds have separate caches and
temporary directories. The shell adds `build/.go/bin` to PATH.
gopls, Go telemetry and other tools use the
repository's XDG directories under `build/cache/` and `build/config/`. Temporary
files from Go subprocesses and tests use `build/.go/tmp/`. These paths are absolute,
so commands run from nested directories use the same locations. The `.go` directory
is hidden so `go test ./...` and `go vet ./...` exclude downloaded dependency source
and temporary packages. Existing caches outside the repo are not moved or reused.
Nix-managed Go and other pinned packages remain in the Nix store. Enter a fresh
shell to pick up these settings.

Enter `devenv shell` once, then use ordinary commands. Do not repeatedly evaluate
devenv while editing. Nix pins Go, Chromium, assets and OCI images. Helm and
Helmfile deploy Kubernetes resources. Production deployment does not need Nix.
The longer workflows live in `cmd/proj/`, invoked with `go run ./cmd/proj` by
devenv tasks. Nix retains task dependencies and short build steps. The Go utility
manages the VM, SSH, kubeconfig, port forwarding and cluster setup. It also
pushes and removes images and runs tests. It invokes the pinned tools directly.
Local development requires Linux amd64 or arm64 with read/write access to
`/dev/kvm`, or macOS arm64, where QEMU uses Hypervisor.framework. Images and the
guest are Linux on every host, so a Mac also needs an aarch64-linux Nix builder,
such as nix-darwin's `nix.linux-builder`. Chromium runs in the images. The devenv
shell has no browser. Run devenv as your ordinary user.

A Nix-built QEMU guest runs a single-node k3s cluster and the image registry
without Docker. Local tasks never connect to a host Docker daemon. Cilium needs privileges in the
kernel's initial user namespace, so rootless container nodes cannot run it.
The guest has its own Nix store image and no shared host directories. Dedicated
SSH keys stay under `build/dev/vm/`. The VM launcher pins host keys before the
first connection and forwards neither an SSH agent nor your home directory.

`devenv tasks run proj:devUp` builds images and the guest, starts the VM, starts
k3s inside it, then runs `helmfile -e dev sync`. Task dependencies declare the
order of builds, cluster and registry setup, image pushes and Helm releases.
The [development values](../deploy/values/dev.yaml) select the VM's Kubernetes
context. Host clusters and their data are left intact. The first k3s start
creates the cluster. [Startup](../cmd/proj/cluster.go) waits for the Kubernetes
API. k3s runs without flannel, its network policy controller, Traefik,
ServiceLB, metrics-server and the Helm controller. k3s stores cluster state in
SQLite. Cilium provides networking and enforces network policies.
After a guest reboot, existing Cilium and cert-manager webhook Pods must also
be ready before Helm proceeds.
Every `proj:devUp` checks cluster readiness even when k3s is running.
`proj:devDown` deletes the cluster and its volumes explicitly.

Cluster commands run over SSH inside the guest. No host Docker context is
changed. SSH tunnels expose the guest API and registry on the host's loopback
interface. The VM's context is added to `~/.kube/config`, preserving other
contexts and the selected context. Unset an inherited `KUBECONFIG` before
starting dev.

[vm.json](../deploy/cluster/vm.json) declares `sshPort`, `apiPort` and
`registryPort`, along with the guest CPU count, memory and disk size.
The guest returns freed memory through a free-page-reporting balloon.
On Linux hosts the disk bypasses the host page cache, so blocks are not
cached on both sides. macOS cannot bypass it. The disk persists under
`build/dev/vm/`. Each start recreates `build/dev/vm/runtime/` for QEMU's
temporary data, including the guest's Nix store image, and a stop removes it. `proj:devVMStop`
stops forwards and shuts down the guest while preserving data. `proj:devVMDelete`
also deletes its disk and dedicated keys. A changed VM definition requires an
explicit stop before the next start. The disk is never deleted automatically.
There is no software-emulation or host-Docker fallback. A disk created before the
k3s guest keeps its unused Docker data under `/var/lib/docker`. Run
`proj:devVMDelete` to start from an empty disk when its data is no longer needed.

Hosted CI uses the separate `proj:ciUp` stack and Helmfile `ci` environment.
Docker and kind use the GitHub Actions runner's rootful Docker daemon and
the default Docker context. The amd64/arm64 jobs do not require KVM.
Their browser fixtures receive the declared CI context explicitly.

GitHub Actions installs devenv from the nixpkgs revision in `devenv.lock`.
All runs use the public Nix and devenv caches. Pushes to `seriouscoder43/webshot`
by actors other than Dependabot also use the project Cachix cache with the
`CACHIX_CACHE_NAME` and `CACHIX_AUTH_TOKEN` secrets.

## Helm releases and node verification

1. Helmfile installs Cilium in development and hosted CI. It installs
   cert-manager when `certManager.install` is enabled.
2. `foundation` creates namespaces, policies, Pod admission rules, RBAC,
   Services, configuration and Certificates. In development it also deploys
   PostgreSQL, SeaweedFS, nginx fixtures and Grafana LGTM.
3. `initialization` runs the database migration Job. In development it also
   creates the databases and runs a Job to configure the S3 bucket and CORS.
4. `daemon` deploys `webshotd`, `egressd`, the production HTTPRoute and
   `isolation-verifier`. A read-only Job waits for verification on each
   Helm release revision.

The [OpenTelemetry Collector](observability.md) in `webshot-observability`
depends on `foundation`. Helmfile waits for readiness and Job completion.
An error stops the sync. Initialization Job names depend on their inputs.
Syncing again with unchanged inputs leaves completed Jobs in place.

The [isolation verifier](../internal/isolation/controller.go) periodically
checks designated nodes. Pod admission and capture Pod scheduling require the current
[verification generation](architecture.md#node-verification-and-deployment).
On startup the verifier clears the eligibility labels and waits for every
designated node to pass before restoring them. It checks newly designated
nodes individually. It repeats checks when verification expires or after
a reboot, loss of readiness or profile installation failure.

The [`webshot-probe` quota](../deploy/charts/foundation/templates/quota.yaml)
limits concurrent probes. Each probe waits for resources on its target node.
Probes check seccomp restrictions, rejection of the compatibility ABI,
PID limits, blocked network destinations and
forced termination of a process tree that ignores SIGTERM.

The development k3s node and CI kind node have the label
`webshot.io/capture-node=true`. The `webshot-profile` DaemonSet runs
`prepare-node` to install the seccomp profile under its digest in the
kubelet seccomp directory. Existing development clusters with the former read-only profile mount
must be deliberately recreated. Preserve any needed data first. No task deletes
an existing cluster to make this migration pass.

Configuration lives in `deploy/values/common.yaml`, `dev.yaml` and `prod.yaml`.
Helm uses the `capture` values for Pod resource limits and the configuration
of `webshotd` and `egressd`. It renders the `webshotd` ConfigMap from `daemon`
and `capture`. Waiting for resources on a busy VM counts toward the
[capture job deadline](architecture.md#limits-and-failures).
Database credentials come from mounted Secret files. The S3 credential writer
or a mounted Secret supplies the rotating S3 credential file. Development
uses `s3-credential-fixture` as the writer. cert-manager creates and renews
the `egressd` CA and development fixture certificates. See
[self-hosting](selfhost.md) for production prerequisites and maintenance.

## Project tasks

| Task | Purpose |
| --- | --- |
| `proj:devBuild` / `proj:prodBuild` | Build image archives with Nix and keep them as garbage collection roots |
| `proj:devUp` / `proj:prodUp` | Deploy the selected environment |
| `proj:devVMBuild` / `proj:devVM` | Build or start the development VM |
| `proj:devVMStop` / `proj:devVMDelete` | Stop the VM or delete its data |
| `proj:devDown` | Delete the development cluster and its volumes |
| `proj:devStatus` / `proj:prodStatus` and corresponding `Logs` tasks | Inspect releases |
| `proj:devDbMigrate` / `proj:prodDbMigrate` | Sync `initialization` and its prerequisites |
| `proj:check` | Check formatting, run vet and test with the race detector |
| `proj:generate` | Generate Go types from the OpenAPI schemas |
| `proj:vulncheck` | Scan dependencies and fail on findings |
| `proj:devTest` | Run unit, database, browser, WACZ, replay and S3 recovery tests |

## Dependency scans

`proj:ci` uses `proj:ciVulncheck`, which reports vulnerability findings as
warnings. Scan and configuration errors fail either task. Both tasks run every
scan and need network access. govulncheck checks reachable code in the Go
modules, including the pinned Go standard library. The npm tarballs pinned in
`devenv.yaml` are queried by name and version against the OSV API. The image
scan checks the runtime closure of every image's contents, built as the
`imageContents` output and rooted at `build/vulncheck/contents`. It leaves out
our static binaries, which govulncheck covers, so it never waits for a Go build.

The scan maps each runtime derivation of a fresh evaluation to its pname,
version and the CVEs named by its patches, from the environment or structured
attributes. The scanner first looks for the CPE vendor from nixpkgs in
`imageIdentifiers`, then checks `deploy/security/nvd-products.yaml`. If
neither provides a mapping, it looks for a single NVD vendor of a product
with the package's name. NVD names with
several vendors fail until they are mapped, and so do stale mappings. Rejected
records are left out. The report groups CVE matches by the version information NVD supplies.
A criterion can match the package version or range, omit the version and
range (`*` or `-`), or use a version that the scanner cannot compare to the
package version, such as a date or a distribution revision. Lines show the CVSS base
score, the bound that cannot be compared and NVD's CVE tags, such as `disputed`.

NVD throttles its feed downloads, so the task fetches the combined records
from the latest `fkie-cad/nvd-json-data-feeds` release. It verifies the size
and SHA-256 digest of the uncompressed records against the release metadata
and keeps the compressed file under `build/cache/nvd/<release>/`, removing
earlier releases.
Reviewed findings live in `deploy/security/vulncheck-exceptions.yaml`. Each entry
names the package version and CVEs, states why they do not apply, links public
evidence and expires. Expired entries and CVEs that no longer match fail.

## Local deployment and tests

To redeploy after pushing images, run `helmfile -e dev sync`. Inspect manifests
with `helmfile -e dev template`. Helm can also render the local charts
offline using common, dev/prod and image values.
`go test ./deploy` checks both environments and rejects invalid configuration
without contacting a cluster. Helm must be on PATH.

`proj:devUp` [forwards](../cmd/proj/forward.go) the public API, admin API,
SeaweedFS S3 and Grafana to the host's loopback interface. It prints the URLs
when the forwards are ready. Open the public `webshotd` URL in your browser.
Replay fetches WACZ files through the S3 forward. The forwards reconnect after Pod
rollouts. Repeated starts reuse them and wait for them to reconnect if needed.
Startup fails if any host port is occupied. `proj:devDown` stops them
before deleting the cluster. Use `proj:devForward` to start them after a direct
Helmfile sync and `proj:devForwardStop` to stop them without deleting the cluster.
Forward logs live in `build/dev/webshotd-forward/`.

The `proj:devTest` tasks stop these forwards and restore them when tests finish.
For direct Go browser tests, run `proj:devForwardStop` first. The fixtures require
free ports for the [public and admin APIs](../integration/browser_test.go)
and [SeaweedFS S3](../integration/browser_fixture_test.go).
The fixtures generate temporary host configuration and credentials, and clean up
on test failure. The replay test runs `replayprobe` in the chart's `replay-probe` Pod with a
unique name and per-test arguments. It preserves the Pod's isolation controls.
Development data lives on local PVCs and survives Pod rollouts. Deleting the
development cluster deletes that data.

Run `check` for formatting, vet and unit tests. Run `test` for the full suite
after `proj:devUp` succeeds. The [test commands](../cmd/proj/tasks.go)
enable cgo for the race detector and set the browser suite's timeout.

```sh
go run ./cmd/proj check
go run ./cmd/proj test -mode dev
```

For direct `go test` runs, enable cgo for `-race`. Use `-tags integration`
for database tests or `-tags integration,browserintegration` to include
browser tests. Browser tests require a running deployment. Tests do not build
images, create clusters or redeploy releases.

The browser suite accepts `-browser-context`, `-browser-url`, `-browser-admin`
and `-browser-config` through Go's `-args`. The `-browser-kubeconfig` flag selects
an explicit kubeconfig for an isolated test cluster. Empty context/config
flags select the declared context and generated configuration. URL flags
select loopback HTTP ports. Object access uses the fixture's fixed S3 port.
PostgreSQL tests own their host database process.
`proj:devTest` and `proj:devTestFailFast` invoke Go directly. `proj:ci` first
prepares its hosted stack through task dependencies, then invokes Go.

## Building and pushing images

OCI image definitions and native `outputs.images` live in `devenv.nix`.
`outputs.imageBundle` groups the image archives and their source metadata. Image and VM
build tasks invoke `nix-build deploy/build.nix`, using the inputs pinned by
`devenv.lock`. These outputs are evaluated only when their build tasks run.
Entering a shell or running vet does not evaluate their derivations. Build tasks
do not nest another devenv session. `build/images/bundle` roots the latest successful
bundle, and `build/images/paths.json` links to its archive mapping. The guest is
rooted by `build/dev/vm/runner`. Each build also roots its build inputs that are
in the store as `<link>-inputs`, so a collection keeps the toolchains a changed
build needs. Links are not named `result`, because collectors such as `nh clean`
remove those roots. A failed build
leaves the previous bundle rooted. There are no free-space checks.

Builds produce native images for the host architecture, including a static
compatibility-ABI test executable in the capture image. CI runs the complete native
stack on amd64 and arm64 and exports production image archives for each target. Mixed
production clusters use OCI indexes assembled by `go run ./cmd/proj publish-images` from
matching native bundles. See the [production guide](selfhost.md) for its arguments.

The dev guest runs the registry on its loopback interface with data under
`/var/lib/docker-registry`. k3s pulls images from it over HTTP. For hosted
CI, [compose.yaml](../deploy/registry/compose.yaml) declares the pinned registry,
persistent volume and kind network. [kind](../deploy/cluster/kind.yaml)
mounts the registry's `certs.d` configuration into the CI node. The
containerd directory name encodes the port without colons in Docker volume
arguments.

The image tasks use Skopeo with explicit registry settings and a pinned trust
policy. For each build, they record the digest returned by the registry. They
reuse an image only if its registry digest matches the recorded digest. If
either the image or the record is missing, Skopeo pushes the image from the
bundle. An unexpected digest or a failed login, registry request or push stops
the task. The task replaces Helm values atomically once all images succeed.

Host pushes and node pulls use the same
[registry address](../deploy/registry/registries.conf). In CI the node routes
that address to the registry container. The registry shares unchanged layers
between builds.

`proj:devDown` deletes only the selected cluster. Registry layers remain cached.
`proj:devRegistryDown` stops the guest registry while preserving its data.
`proj:devRegistryDelete` explicitly removes that data too.

Preview obsolete project images with `proj:devClean`. Use `proj:devCleanApply`
to remove them. Cleanup retains current Helm image values, Pod/runtime references,
and images published for the current build, including a partially published build.
It removes only this repo's node images and registry manifests. Registry garbage
collection runs with the registry stopped, and service is restored afterward.
A shared lock prevents image pushes during cleanup. Avoid concurrent builds,
Helmfile syncs or direct registry writes. Kubelet also collects unused node images
using the thresholds and age declared in `deploy/cluster/vm.nix` for development
or `deploy/cluster/kind.yaml` for hosted CI.
There is no global Docker pruning or deletion of other projects' volumes.

To remove old Nix image archives, pass only known superseded paths to `nix-store --delete`,
preserving the current `build/images/bundle` closure. Avoid global garbage
collection. Production deployment uses Helmfile directly and does not require the
local registry, image bundle or development tasks.
