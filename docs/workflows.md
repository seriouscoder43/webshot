# Development and verification

The devenv shell keeps Go module downloads, installed commands, build/test caches,
temporary files and `go env -w` settings under `build/.go/`. `devenv.nix` defines
the shared Go settings once (`CGO_ENABLED=0`, `GOTOOLCHAIN=local`) for the shell, its
tasks and every Go build in the Nix sandbox, so only the Nix-pinned Go runs. Cache
directories stay per context; sandbox builds use their own temporary directory. It adds `build/.go/bin` to PATH. Repo-local XDG cache/config directories
under `build/cache/` and `build/config/` also keep gopls caches and Go telemetry
under `build/`; other tools in the shell use those XDG directories too. Temporary
files from Go subprocesses and tests use `build/.go/tmp/`. These paths are absolute,
so commands run from nested directories use the same locations. The `.go` directory
is hidden so `go test ./...` and `go vet ./...` exclude downloaded dependency source
and temporary packages. Existing caches outside the repo are not moved or reused.
Nix-managed Go and other pinned packages remain in the Nix store. Enter a fresh
shell to pick up these settings.

Enter `devenv shell` once, then use ordinary commands. Do not repeatedly evaluate
devenv while editing. Nix pins Go, Chromium, assets and OCI images. Helm and
Helmfile deploy Kubernetes resources; production deployment does not need Nix.
The longer workflows live in `cmd/proj/`, invoked with `go run ./cmd/proj` by
devenv tasks. Nix retains task dependencies and short build steps. The Go utility
owns VM lifecycle, SSH, kubeconfig, forwarding, cluster preparation, publication,
image cleanup and test orchestration. It invokes the pinned tools directly.
Local development requires Linux amd64 or arm64 with read/write access to
`/dev/kvm`, or macOS arm64, where QEMU uses Hypervisor.framework. Images and the
guest are Linux on every host, so a Mac also needs an aarch64-linux Nix builder,
such as nix-darwin's `nix.linux-builder`. The devenv shell has no browser; Chromium
exists only in the images. Run devenv as your ordinary user. A Nix-built QEMU guest runs a
single-node k3s cluster and the image registry as guest services, without Docker;
local tasks never connect to a host Docker daemon. Cilium needs privileges in the
kernel's initial user namespace, so rootless container nodes cannot run it.
The guest has its own Nix store image and no shared host directories. Dedicated
SSH keys stay under `build/dev/vm/`; host keys are pinned before first connection,
and neither an SSH agent nor your home directory is forwarded.

`devenv tasks run proj:devUp` builds images and the guest, starts the VM, starts
k3s inside it, then runs `helmfile -e dev sync`. Task dependencies declare the
build, cluster, registry, publication and rollout order. `deploy/values/dev.yaml`
declares the explicit `webshot-dev` context. Host clusters and their data are left
intact. The first k3s start creates the cluster; startup waits up to two minutes
for its API. k3s runs without flannel, its network policy controller, Traefik,
ServiceLB, metrics-server and the Helm controller; Cilium provides networking and
policy, and its datastore is SQLite.
After a guest reboot, existing Cilium and cert-manager webhook Pods must also
be ready before Helm proceeds.
Cluster startup runs on every `devUp`; a running k3s service alone does not prove
the cluster is ready. `proj:devDown` deletes the cluster and its volumes explicitly.

Cluster commands run over SSH inside the guest. No host Docker context is
changed. SSH tunnels expose the guest API on `127.0.0.1:16443` and registry on
`127.0.0.1:5001`; the guest SSH port is `127.0.0.1:22022`. The VM's context is
added to `~/.kube/config`, preserving other contexts and the selected context.
Unset an inherited `KUBECONFIG` before starting dev.

`deploy/cluster/vm.json` declares the ports, four guest cores, 6 GiB RAM and a
64 GiB virtual disk. The guest returns freed memory through a free-page-reporting
balloon. On Linux hosts the disk bypasses the host page cache, so blocks are not
cached on both sides; macOS cannot bypass it. The disk persists under
`build/dev/vm/`. Each start recreates `build/dev/vm/runtime/` for the runner's
temporary data, including the guest's Nix store image, and a stop removes it. `proj:devVMStop`
stops forwards and shuts down the guest while preserving data. `proj:devVMDelete`
also deletes its disk and dedicated keys. A changed VM definition requires an
explicit stop before the next start; it never deletes the disk automatically.
There is no software-emulation or host-Docker fallback. A disk created before the
k3s guest keeps its unused Docker data under `/var/lib/docker`; run
`proj:devVMDelete` to start from an empty disk when its data is no longer needed.

Hosted CI uses the separate `proj:ciUp` stack and Helmfile `ci` environment.
Its Docker/kind commands use the disposable runner's rootful daemon and require
the ordinary default Docker context. The amd64/arm64 jobs do not require KVM.
Their browser fixtures receive the declared CI context explicitly.

GitHub Actions installs devenv from the nixpkgs revision in `devenv.lock`.
All runs use the public Nix and devenv caches. Pushes to `seriouscoder43/webshot`
by actors other than Dependabot also use the project Cachix cache with the
`CACHIX_CACHE_NAME` and `CACHIX_AUTH_TOKEN` secrets.

Helmfile orders these releases:

1. Cilium (dev and hosted CI), then cert-manager when `certManager.install` is true.
2. Foundation: namespaces, policies, admission, RBAC, Services, configuration,
   Certificates, and dev PostgreSQL, SeaweedFS, nginx fixtures and Grafana LGTM.
3. Initialization: bounded database creation/migration and dev bucket/CORS Jobs.
4. Daemon: daemons, production route and mandatory isolation verification.
5. OpenTelemetry Collector in `webshot-observability`, after Foundation. See
   [observability](observability.md).

Each release waits for readiness and Jobs. An error stops the apply. Initialization
Jobs are named by their inputs and remain completed across repeated applies.
The persistent verifier observes designated capture nodes every 15 seconds, and a
read-only gate Job waits on every daemon revision. The admission policy and worker
node selector require the current security/image generation, so a failed upgrade
cannot authorize captures with old verification labels. On startup the verifier
removes eligibility before probing, then grants it only after all designated nodes
pass. Newly added nodes are prepared and verified automatically. Checks expire
after ten minutes and repeat after a reboot, readiness loss or installer failure.
Probes use a separate namespace and one-Pod quota. When the verifier removes
capture eligibility, the scheduler waits for a slot on the designated node.
They test seccomp restrictions, compatibility ABI rejection, PID bounds, network
denials and forced termination of a SIGTERM-ignoring process tree.

The dev k3s node and the CI kind node are labelled `webshot.io/capture-node=true`. The profile installer
writes the content-hashed shared profile directly into the node's kubelet seccomp
directory. Existing development clusters with the former read-only profile mount
must be deliberately recreated; preserve any needed data first. No task deletes
an existing cluster to make this migration pass.

Configuration lives in `deploy/values/common.yaml`, `dev.yaml` and `prod.yaml`.
Capture limits and policy are defined once and used for daemon settings and
per-pod requests and limits. When dev is busy, capture pods wait for the guest's
available capacity. Helm renders the daemon YAML ConfigMap from `daemon` and
`capture` values.
Database credentials use mounted Secret files. S3 credentials use a rotating
file supplied by a helper or a mounted Secret. cert-manager owns
internal certificate creation and renewal. See [self-hosting](selfhost.md) for
production prerequisites and maintenance procedures.

Existing task names remain:

- `proj:devBuild` / `proj:prodBuild`: build and root OCI archives with Nix.
- `proj:devUp` / `proj:prodUp`: apply the selected stack.
- `proj:devVMBuild` / `proj:devVM`: build and start the local guest.
- `proj:devVMStop` / `proj:devVMDelete`: stop the guest or delete its data.
- `proj:devDown`: delete the local cluster, including its development volumes.
- `proj:devStatus` / `proj:prodStatus`, and corresponding `Logs`: inspect releases.
- `proj:devDbMigrate` / `proj:prodDbMigrate`: sync initialization and prerequisites.
- `proj:check`: formatting, vet and race tests; `proj:generate`: generated API DTOs.
- `proj:vulncheck`: scan dependencies and fail on findings.
- `proj:devTest`: unit, database, browser, WACZ, replay and S3 recovery tests.

`proj:ci` uses `proj:ciVulncheck`, which reports vulnerability findings as
warnings. Scan and configuration errors fail either task. Both tasks run every
scan and need network access. govulncheck checks reachable code in both Go
modules, including the pinned Go standard library. The npm tarballs pinned in
`devenv.yaml` are queried by name and version against the OSV API. The image
scan checks the runtime closure of every image's contents, built as the
`imageContents` output and rooted at `build/vulncheck/contents`. It leaves out
our static binaries, which govulncheck covers, so it never waits for a Go build.

The scan maps each runtime derivation of a fresh evaluation to its pname,
version and the CVEs named by its patches, from the environment or structured
attributes. Its NVD product comes from nixpkgs' CPE vendor, collected by the
`imageIdentifiers` output; else from `deploy/security/nvd-products.yaml`; else
from the only NVD vendor of a product with the package's name. NVD names with
several vendors fail until they are mapped, and so do stale mappings. Rejected
records are left out. The report covers CVEs whose range or exact version
includes the package version, CVEs with no affected versions (`*` or `-`), and
CVEs with a bound that cannot be compared with the package version, such as a
date or a distribution revision of the same release. Lines show the CVSS base
score, the bound that cannot be compared and NVD's CVE tags, such as `disputed`.

NVD throttles its own feed downloads to a few KB/s, so the task fetches the
same records, every year in one file, from the latest
`fkie-cad/nvd-json-data-feeds` release. It verifies the size and sha256 of the
uncompressed records against the release metadata and keeps the compressed
file under `build/cache/nvd/<release>/`, removing earlier releases.
Reviewed findings live in `deploy/security/vulncheck-exceptions.yaml`; each
names the package version and CVEs, states why they do not apply, links public
evidence and expires. Expired entries and CVEs that no longer match fail.

For a deployment-only reapply after image publication, run `helmfile -e dev
sync`. Inspect manifests with `helmfile -e dev template`. The three local charts
can also be rendered offline using Helm with common, dev/prod and image values.
`go test ./deploy` checks both environments and rejects invalid configuration
without contacting a cluster. Helm must be on PATH.

`proj:devUp` starts managed port-forwards bound to `127.0.0.1`:
public port `18080`, admin port `18081`, archive port `8333` and Grafana port `13000`.
It prints the URLs when the forwards are ready. Visit `http://127.0.0.1:18080`.
Replay fetches archives through port `8333`. The forwards reconnect after Pod
rollouts. Repeated starts reuse them and wait for them to reconnect if needed.
Startup fails if any host port is occupied. `proj:devDown` stops them
before deleting the cluster. Use `proj:devForward` to start them after a direct
Helmfile sync and `proj:devForwardStop` to stop them without deleting the cluster.
Forward logs live in `build/dev/webshotd-forward/`.

The `proj:devTest` tasks stop these forwards and restore them when tests finish.
For direct Go browser tests, run `proj:devForwardStop` first. Fixtures own public port
`8080`, admin port `8081` and S3 port `8333`, and reject occupied ports.
The fixtures generate temporary host configuration and credentials, and clean up
on test failure. The replay test uses the chart's declared Pod with a unique name
and per-test arguments; it preserves the declared isolation controls.
Development data uses local PVCs and survives daemon/data-service rollouts;
deleting the development cluster deletes that data.

All tests run through Go:

```sh
CGO_ENABLED=1 go test -race ./...
CGO_ENABLED=1 go test -race -tags integration ./...
CGO_ENABLED=1 go test -count=1 -race -tags integration,browserintegration ./... -timeout 15m
```

Browser-tagged runs require `proj:devUp` to have succeeded. Tests do not build
images, create clusters or redeploy releases. The browser suite accepts
`-browser-context`, `-browser-url`, `-browser-admin` and `-browser-config` through
Go's `-args`; `-browser-kubeconfig` selects an explicit kubeconfig for an isolated
test cluster. Empty context/config flags explicitly select the declared context
and generated configuration. URL flags select loopback HTTP ports. Object access
retains the declared S3 port 8333. PostgreSQL tests own their host database process.
`proj:devTest` and `proj:devTestFailFast` invoke Go directly; `proj:ci` first
prepares its hosted stack through task dependencies, then invokes Go.

OCI definitions and native `outputs.images` live in `devenv.nix`.
`outputs.imageBundle` groups the archives and their source metadata. Image and VM
build tasks invoke `nix-build deploy/build.nix`, using the inputs pinned by
`devenv.lock`. These outputs are evaluated only when their build tasks run;
entering a shell or running vet does not evaluate their derivations. Build tasks
do not nest another devenv session. `build/images/bundle` roots the latest successful
bundle, and `build/images/paths.json` links to its archive mapping. The guest is
rooted by `build/dev/vm/runner`. Each build also roots its build inputs that are
in the store as `<link>-inputs`, so a collection keeps the toolchains a changed
build needs. Links are not named `result`, because collectors such as `nh clean`
remove those roots. A failed build
leaves the previous bundle rooted. There are no free-space checks.

Builds produce native images for the host architecture, including a static
compatibility-ABI test executable in the capture image. CI runs the complete native
stack on amd64 and arm64 and exports production archives for each target. Mixed
production clusters use OCI indexes assembled by `go run ./cmd/proj publish-images` from
matching native bundles; see the production guide for its arguments.

The dev guest runs the registry as a service on `127.0.0.1:5001` with data under
`/var/lib/docker-registry`; k3s pulls `localhost:5001` from it over HTTP.
For hosted CI, `deploy/registry/compose.yaml` declares the pinned registry,
persistent volume and kind network. The registry's `certs.d/localhost_5001_`
directory is mounted into the CI node by kind. This containerd port namespace
avoids colons in Docker volume arguments. Publish tasks use Skopeo directly and record the
registry's destination digests. Its registry settings and pinned default trust
policy are selected explicitly, independently of host container-tool configuration.
Recorded build-specific publications are inspected and reused only when their digests
match. Unrecorded or missing publications are copied from the declared archive;
an unexpected digest fails. Authentication, registry and publication errors stop
the task.
Helm values are replaced atomically after every image succeeds. Host publication
and node pulls use `localhost:5001`; in CI the node routes that endpoint to the
registry container. The registry shares unchanged layers between builds.

`proj:devDown` deletes only the selected cluster. Registry layers remain cached.
`proj:devRegistryDown` stops the guest registry while preserving its data;
`proj:devRegistryDelete` explicitly removes that data too.

Preview obsolete project images with `proj:devClean`; use `proj:devCleanApply`
to remove them. Cleanup retains current Helm image values, Pod/runtime references,
and images published for the current build, including a partially published build.
It removes only this repo's node images and registry manifests. Registry garbage
collection runs with the registry stopped, and service is restored afterward.
A shared lock excludes publication during cleanup. Run cleanup with no concurrent
build/apply or direct registry writer. Kubelet also collects unused node images
using the thresholds and age declared in `deploy/cluster/vm.nix` (hosted CI:
`deploy/cluster/kind.yaml`).
There is no global Docker pruning or deletion of other projects' volumes.

To remove old Nix archives, pass only known superseded paths to `nix-store --delete`,
preserving the current `build/images/bundle` closure. Avoid global garbage
collection. Production deployment uses Helmfile directly and does not require the
local registry, image bundle or development tasks.
