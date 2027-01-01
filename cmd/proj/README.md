# Project tasks

Run `devenv tasks run` with a task name from the repository root.
`devenv.nix` defines the task dependencies. In the development shell,
run `go run ./cmd/proj help` to list commands and
`go run ./cmd/proj COMMAND --help` to see a command's flags and arguments.

For individual tests and fixture options, see `integration/README.md`.
The workload settings and reports for `proj:devBenchmark` are described
in `internal/benchmark/README.md`.

## Update dependencies

Run `devenv tasks run proj:update` to refresh both lockfiles. Declare
dependencies in `devenv.yaml` and review the resulting pins together.

- `inputs` are managed by `devenv update`, which writes `devenv.lock`.
- `nondevenv` lists npm package names and the wabac.js repository.
  The task resolves each npm `latest` release to a versioned tarball and
  selects the wabac.js commit for the version locked by ReplayWeb.page.
  It writes the sources, Nix hashes and Yarn hashes to `nondevenv.lock`.

The task runs `devenv update`, refreshes the web pins and builds the
assets in a temporary directory. It replaces changed lockfiles only
after the build and worker tests pass. Running `devenv update` alone
leaves the web pins unchanged.

Major npm upgrades are possible. Check replay as described in
`patches/README.md`. If sqlc changed, run `proj:generate` before
`proj:check`. Run `proj:vulncheck` to scan the new versions.

## Local cluster

`proj:devUp` builds native images and starts a hardware-accelerated QEMU
guest running k3s and a registry. Each run checks readiness, publishes
images, runs `helmfile -e dev sync` and starts port forwarding.
Pod rollouts preserve local volumes.

The guest uses dedicated SSH keys and a pinned host key. It has no shared
host directories, agent forwarding or host Docker access. SSH tunnels
expose the Kubernetes API and registry on loopback. Startup adds the dev
context to `~/.kube/config` and preserves the current selection.

Stop the VM before changing its ports, CPU, memory or disk settings in
`deploy/cluster/vm.json`. To pick up changes to the VM definition,
including the capture runtime, run `proj:devVMStop` followed by
`proj:devUp`. This keeps the existing disk.

| Task | Effect |
| --- | --- |
| `proj:devVMBuild` | Build the VM runner |
| `proj:devVM` | Build and start the VM |
| `proj:devVMStop` | Stop forwards and shut down the VM |
| `proj:devRegistryDown` | Stop the registry and keep its data |
| `proj:devDown` | Delete the cluster and its volumes, keeping the registry |
| `proj:devRegistryDelete` | Stop the registry and delete its data |
| `proj:devVMDelete` | Delete the VM disk and keys, including all cluster and registry data |

## Port forwarding

`proj:devForward` prints the local URLs for the public and admin APIs,
SeaweedFS S3 and Grafana. If a port is busy, check the loopback mappings
in `devForwards` in `forward.go`. Repeated starts reuse the forwards for
the same context and wait for them to reconnect.

If startup times out, inspect `build/dev/webshotd-forward/`. To restart
only the forwards, run these tasks from the environment that started them.

```sh
devenv tasks run proj:devForwardStop
devenv tasks run proj:devForward
```

## Images and cleanup

`proj:devBuild` and `proj:prodBuild` build native image archives. Nix keeps
the latest bundle and VM runner through `build/images/bundle` and
`build/dev/vm/runner`. The corresponding `-inputs` links retain build
dependencies across garbage collection.

Dev and CI use Skopeo to push each image missing from the registry or
lacking a digest record. A failed push or digest mismatch stops publication.
Only a complete set of matching digests replaces `build/dev/images.yaml`.
With the images available, preview changes with `helmfile -e dev template`
and redeploy with `helmfile -e dev sync`.

Run `proj:devCleanPreview` before `proj:devClean`. Cleanup removes unused
node images and registry manifests while preserving Helm, Pod and runtime
references and the current build, including partial pushes. It stops the
registry for garbage collection and restarts it. Avoid concurrent builds,
Helmfile syncs and registry writes.

## Hosted CI and dependency scans

GitHub Actions runs `proj:ci` on amd64 and arm64. For `proj:ciUp`, kind
and the registry use the GitHub Actions runner's rootful Docker daemon.
The workflow runs vet, scans, load tests and the full suite, then exports
each tested native image bundle for production publishing.

`proj:vulncheck` fails on findings. `proj:ciVulncheck` reports them as
warnings. Both require network access and fail on scan or configuration
errors. They check reachable Go code with govulncheck, pinned npm
packages against OSV and image dependencies against NVD.

Resolve ambiguous vendors in `deploy/security/nvd-products.yaml`. Record
reviewed exceptions in `deploy/security/vulncheck-exceptions.yaml` with
the package version, CVEs, reason, public evidence and expiry. Remove
stale mappings and exceptions when updating dependencies.
