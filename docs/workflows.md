# Development and verification

Enter `devenv shell` once, then use ordinary commands. Do not repeatedly evaluate
devenv while editing. Nix pins Go, Chromium, assets and OCI images. Helm and
Helmfile deploy Kubernetes resources; production deployment does not need Nix.
Linux amd64 or arm64 and the rootful Docker daemon at `/run/docker.sock` are required for
the kind development cluster.

`devenv tasks run proj:devUp` builds images, prepares kind, then runs
`helmfile -e dev sync`. Task dependencies declare the build, kind, Compose,
publication and rollout order. `deploy/values/dev.yaml` declares the explicit
context. The registry-enabled cluster is `webshot-registry`; existing clusters
and their data are left intact. Startup creates the selected cluster when absent,
starts its stopped node containers, and waits up to two minutes for its API.
Cluster startup runs on every `devUp`; an existing container alone does not prove
the cluster is ready. Delete an older cluster explicitly when you no
longer need its data.

Development commands clear inherited `DOCKER_HOST` and `DOCKER_CONTEXT` overrides
and use the ordinary default Docker context. That context must refer to the
rootful daemon. No Docker context is changed, and no socket proxy is installed.
`proj:devDocker` rejects a different active context or a rootless daemon.

Helmfile orders these releases:

1. Cilium (dev only), then cert-manager when `certManager.install` is true.
2. Foundation: namespaces, policies, admission, RBAC, Services, configuration,
   Certificates, and dev PostgreSQL, SeaweedFS and nginx fixtures.
3. Initialization: bounded database creation/migration and dev bucket/CORS Jobs.
4. Daemon: daemons, production route and mandatory isolation verification.

Each release waits for readiness and Jobs. An error stops the apply. Initialization
Jobs are named by their inputs and remain completed across repeated applies.
The persistent verifier observes designated capture nodes every 15 seconds, and a
read-only gate Job waits on every daemon revision. The admission policy and worker
node selector require the current security/image generation, so a failed upgrade
cannot authorize captures with old verification labels. On startup the verifier
removes eligibility before probing, then grants it only after all designated nodes
pass. Newly added nodes are prepared and verified automatically. Checks expire
after ten minutes and repeat after a reboot, readiness loss or installer failure.
Probes use a separate namespace and one-Pod quota, preserving capture capacity.
They test seccomp restrictions, compatibility ABI rejection, PID bounds, network
denials and forced termination of a SIGTERM-ignoring process tree.

The kind node is labelled `webshot.io/capture-node=true`. The profile installer
writes the content-hashed shared profile directly into the node's kubelet seccomp
directory. Existing development clusters with the former read-only profile mount
must be deliberately recreated; preserve any needed data first. No task deletes
an existing cluster to make this migration pass.

Configuration lives in `deploy/values/common.yaml`, `dev.yaml` and `prod.yaml`.
Capture limits and policy are defined once and used for daemon settings, quotas
and probes. Helm renders the TOML ConfigMap. Credentials are mounted Secret files;
production values contain Secret names, never passwords. cert-manager owns
internal certificate creation and renewal. See [self-hosting](selfhost.md) for
production prerequisites and maintenance procedures.

Existing task names remain:

- `proj:devBuild` / `proj:prodBuild`: build and root OCI archives with Nix.
- `proj:devUp` / `proj:prodUp`: apply the selected stack.
- `proj:devDown`: delete the local cluster, including its development volumes.
- `proj:devStatus` / `proj:prodStatus`, and corresponding `Logs`: inspect releases.
- `proj:devDbMigrate` / `proj:prodDbMigrate`: sync initialization and prerequisites.
- `proj:check`: formatting, vet and race tests; `proj:generate`: generated API DTOs.
- `proj:devTest`: unit, database, browser, WACZ, replay and S3 recovery tests.

For a deployment-only reapply after image publication, run `helmfile -e dev
sync`. Inspect manifests with `helmfile -e dev template`. The three local charts
can also be rendered offline using Helm with common, dev/prod and image values.
`go test ./deploy` checks both environments and rejects invalid configuration
without contacting a cluster. Helm must be on PATH.

Open the service with loopback port-forwards in separate terminals:

```sh
kubectl --context kind-webshot-registry -n webshot port-forward service/webshotd 8080:8080 8081:8081
kubectl --context kind-webshot-registry -n webshot port-forward service/seaweedfs 8333:8333
```

Visit `http://127.0.0.1:8080`. Stop these forwards before browser tests: Go test
fixtures own the public, admin and S3 forwards and reject occupied ports.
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
prepares the stack through task dependencies, then invokes Go.

OCI definitions and native `outputs.images` live in `devenv.nix`.
`outputs.imageBundle` groups the archives and their source metadata. Build tasks
realize its derivation with `nix-store --realise --add-root`; they do not nest a
second devenv evaluation. `build/images/result` roots the latest successful
bundle, and `build/images/paths.json` links to its archive mapping. A failed build
leaves the previous bundle rooted. There are no free-space checks.

Builds produce native images for the host architecture, including a static
compatibility-ABI test executable in the capture image. CI runs the complete native
stack on amd64 and arm64 and exports production archives for each target. Mixed
production clusters use OCI indexes assembled by `deploy/publish-images.sh` from
matching native bundles; see the production guide for its arguments.

`deploy/registry/compose.yaml` declares the pinned local registry, persistent
volume and kind network. The registry's `certs.d/localhost_5001_` directory is
mounted into the node by kind. This containerd port namespace avoids colons in
Docker volume arguments. Publish tasks use Skopeo directly and record the
registry's destination digests. Its registry settings and pinned default trust
policy are selected explicitly, independently of host container-tool configuration.
Recorded build-specific publications are inspected and reused only when their digests
match. Unrecorded or missing publications are copied from the declared archive;
an unexpected digest fails. Authentication, registry and publication errors stop
the task.
Helm values are replaced atomically after every image succeeds. Host publication
and node pulls use `localhost:5001`; the node routes that endpoint to the registry
container. The registry shares unchanged layers between builds.

`proj:devDown` deletes only the selected cluster. Registry layers remain cached.
`proj:devRegistryDown` stops/removes registry containers while preserving their
volume; `proj:devRegistryDelete` explicitly removes that volume too.

Preview obsolete project images with `proj:devClean`; use `proj:devCleanApply`
to remove them. Cleanup retains current Helm image values, Pod/runtime references,
and images published for the current build, including a partially published build.
It removes only this repo's node images and registry manifests. Registry garbage
collection runs with the registry stopped, and service is restored afterward.
A shared lock excludes publication during cleanup. Run cleanup with no concurrent
build/apply or direct registry writer. Kubelet also collects unused node images
using the thresholds and age declared in `deploy/cluster/kind.yaml`.
There is no global Docker pruning or deletion of other projects' volumes.

To remove old Nix archives, pass only known superseded paths to `nix-store --delete`,
preserving the current `build/images/result` closure. Avoid global garbage
collection. Production deployment uses Helmfile directly and does not require the
local registry, image bundle or development tasks.
