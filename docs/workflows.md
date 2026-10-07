# Development and verification

Enter `devenv shell` once, then use ordinary commands. Do not repeatedly evaluate
devenv while editing. Nix pins Go, Chromium, assets and OCI images. Helm and
Helmfile deploy Kubernetes resources; production deployment does not need Nix.
Linux amd64 and the rootful Docker daemon at `/run/docker.sock` are required for
the kind development cluster.

`devenv tasks run proj:devUp` builds images, prepares kind, then runs
`helmfile -e dev sync`. From an existing shell, `scripts/kube.sh dev up` does the
same work. `deploy/values/dev.yaml` declares the explicit context. The new default
cluster is `webshot-declarative`; old script-managed clusters are not adopted.
Delete the old `webshot` cluster explicitly when you no longer need its data.

Helmfile orders these releases:

1. Cilium (dev only), then cert-manager when `certManager.install` is true.
2. Foundation: namespaces, policies, admission, RBAC, Services, configuration,
   Certificates, and dev PostgreSQL, SeaweedFS and nginx fixtures.
3. Initialization: bounded database creation/migration and dev bucket/CORS Jobs.
4. Application: daemons, production route and mandatory isolation verification.

Each release waits for readiness and Jobs. An error stops the apply. Initialization
Jobs are named by their inputs and remain completed across repeated applies.
Verification runs on every application revision. The admission policy and worker
node selector require the current security/image generation, so a failed upgrade
cannot authorize captures with old verification labels. The verifier removes
eligibility before probing, then grants it only after all candidate nodes pass.
It tests the actual seccomp restrictions, PID bound, network denials, and forced
termination of a SIGTERM-ignoring process tree.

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

For a deployment-only reapply after an image build/import, run `helmfile -e dev
sync`. Inspect manifests with `helmfile -e dev template`. The three local charts
can also be rendered offline using Helm with common, dev/prod and image values.
`python3 scripts/check-deployment.py` checks both environments and rejects invalid
configuration without contacting a cluster.

Open the service with loopback port-forwards in separate terminals:

```sh
kubectl --context kind-webshot-declarative -n webshot port-forward service/webshotd 8080:8080 8081:8081
kubectl --context kind-webshot-declarative -n webshot port-forward service/seaweedfs 8333:8333
```

Visit `http://127.0.0.1:8080`. Stop these forwards before `scripts/test.sh`, which
owns its test forwards. The replay test fills per-test arguments in the chart's
declared test Pod; it does not generate a second deployment specification.
Development data uses local PVCs and survives daemon/data-service rollouts;
deleting the development cluster deletes that data.

`scripts/local.py` is the sole host helper: image build/import, local cluster
creation/deletion and scoped image cleanup. It never renders application manifests,
generates credentials, patches deployments or executes SQL. Its child Docker
wrapper selects the rootful socket without changing your Docker context.
Builds/imports require 12 GiB free before starting. Nix roots under
`build/images/result*` preserve the latest images, and atomic manifests preserve
the last successful build after failures.

Preview obsolete node images with `python3 scripts/local.py clean`; add `--apply`
to remove them. Cleanup preserves current image references and every image used
by a Pod or runtime container. It also removes obsolete containerd import aliases,
which otherwise retain disk space. Run it when no image import/apply is active.
It never deletes volumes or other projects' images. To remove old Nix archives,
pass only known superseded paths to `nix-store --delete`, preserving every output
in `build/images/paths.json`. Avoid global garbage collection or Docker pruning.

OCI definitions and native `outputs.images` live in `devenv.nix`.
`scripts/local.py build` invokes `devenv build outputs.images` once, roots the
archives, and atomically records its attribute-to-archive mapping in
`build/images/paths.json` for imports. Production deployment uses Helmfile directly.
