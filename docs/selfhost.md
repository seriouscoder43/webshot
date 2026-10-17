# Deploy the production instance

`deploy/values/prod.yaml` describes the production Webshot instance. Adapt it and
copy `deploy/values/instance.example.yaml` to the ignored `instance.yaml`. Supply
an explicit Kubernetes context, published immutable image digests, Secret names,
the database/storage endpoints the isolation verifier must prove unreachable, and
the OTLP/HTTP endpoint of your telemetry backend (see [observability](observability.md)).
Install Helm and Helmfile. Deploy with **`helmfile -e prod sync`**; no Nix,
locally generated certificates or generated `build/prod` directory is required.
Use `helmfile -e prod template` to review the manifests first.

The cluster must provide Cilium enforcement including node traffic, Kubernetes
ValidatingAdmissionPolicy support, resource quotas, and Linux amd64 or arm64 capture
nodes. A single deployment can use both architectures. Configure kubelet
`podPidsLimit` between 1 and 256 and label each permitted node:

```sh
kubectl --context YOUR_CONTEXT label node YOUR_NODE webshot.io/capture-node=true
```

The foundation installs a trusted profile-preparation DaemonSet only on designated
supported nodes. It writes `deploy/security/captured.json` under a filename containing
its SHA-256 digest in `/var/lib/kubelet/seccomp/webshot`. The host mount is limited
to that directory. The installer runs as root with dropped capabilities, without
privileged mode or a Kubernetes token; it receives no credentials. Its separate
namespace permits this host mount. Nodes must permit these writes at the standard
kubelet location. A differing existing file or symlink fails installation rather
than being overwritten. Older profiles remain installed during upgrades.

Production images must cover both platforms through immutable OCI index references,
including the new `prepare-node` image. CI exports tested native image bundles for
each architecture. To publish matching bundles built from the same source revision:

```sh
go run ./cmd/proj publish-images ./images-amd64 ./images-arm64 registry.example/webshot ./images.yaml
```

Run this from the repository with Go 1.27, Skopeo and Crane, with registry
authentication already configured. It validates both native image sets, publishes six production images,
checks each resulting index and replaces the output values only after all succeed.
Copy the resulting `images` mapping into `instance.yaml`. Building from source uses
Nix; deploying published images still requires only Helm and Helmfile.

Set `certManager.install` explicitly: true installs the pinned chart; false uses
your existing cert-manager installation. There is no autodetection or resource
adoption. Foundation, initialization and daemon are separate ordered Helm
releases. Failed migrations, missing credentials/certificates or failed verification
make apply fail. Captures require the exact current verification generation in
both admission and scheduling. Never remove these gates to make a deployment pass.

Create credential Secrets in namespace `webshot` using your secret-management
service. The namespace may be created by the foundation release first; existing
manually owned stack resources require a deliberate migration, not Helm adoption.

| Secret reference | Required keys | Mounted into |
| --- | --- | --- |
| `credentials.daemon` | `capture-dsn`, `shared-dsn`, `secdist.json` | webshotd |
| `credentials.egress` | `shared-dsn` | egressd |
| `credentials.migration` | `capture-dsn`, `shared-dsn` | migration Job |

The DSN file keys replace plaintext DSN settings; old keys are rejected. S3 uses the
existing secdist JSON format. Both databases must exist and be writable primaries.
The separate migration role owns DDL; daemons check the schema contract and never
migrate. Give the egress role only the grants in
`deploy/postgres/egress-grants.sql`; it must own no schema/tables. It receives no
capture metadata, S3 credentials or Kubernetes token. Do not put credential values
in Helm values or release history. Credential changes requiring new DB connections
need a planned daemon restart; Secret file projection alone does not replace pools.

cert-manager owns separate internal protocol and egress inspection CAs. Protocol
leaf certificates rotate automatically. CA renewal retains its key. Daemons read
complete projected cert/key revisions; invalid replacements fail readiness and
new TLS operations instead of silently using old material. Each worker gets only
public CA snapshots and its attempt capability. No CA private key enters a worker.
Replacing a CA key or trust root is a drained maintenance operation: stop admission,
finish/terminate attempts, replace trust, wait for all projections and reapply.
The dev nginx fixture certificates are test infrastructure; restart its deployment
after manually renewing those fixture leaves to make nginx reload them.

The verifier has a dedicated privileged **trusted coordinator** account with
node read/patch and node-proxy read permissions, plus isolated probe Pod creation.
Kubernetes node-proxy access is powerful; restrict who can edit/run that image and
controller. Neither daemon accounts nor probe/browser Pods receive these privileges.
Probe Pods have no service-account token and use the same security/resource
constraints as captured. Probes have a separate one-Pod quota in `webshot-probe`,
so verification can run when capture capacity is full. Their termination finalizer
preserves unresolved probes across coordinator restarts and node loss.

The verifier observes nodes every 15 seconds. A new designated node becomes eligible
automatically after profile installation and successful isolation, PID, network and
termination checks. Reboots, readiness loss, installer failure and ten-minute
verification expiry revoke eligibility until checks pass again. Coordinator startup
and a new security generation require the whole designated pool to pass first.
A separate read-only gate Job makes deployment wait for verification. Inspect
`isolation-verifier` logs and preparation Pod readiness when a node remains ineligible.
Node/kernel administrators remain inside the trusted computing base; policy or
kubelet changes still require reviewed maintenance and deployment as described below.

Production uses external PostgreSQL and S3. Configure `route` for an operator-owned
Gateway API controller, HTTPS listener, redirects, client-IP trust and rate limits.
Label its namespace `webshot.io/public-gateway=true`. Only the public port 8080 is
routed; admin remains private. `deploy/gateway` contains an Envoy example. S3 must
provide direct public/presigned access and replay CORS. No service relays downloads.

Before changing capture images, security policy, or incompatible schema/configuration,
stop public capture admission,
drain/fail outstanding jobs, and scale the trusted daemons down. Then sync the
reviewed stack and restore admission only after verification succeeds. Kubernetes does not apply a multi-resource security change atomically; draining is
required before applying it. A migration
failure requires repair and an explicit retry (delete the failed initialization
Job, then sync); completed Jobs are not rerun on an unchanged apply. There is no
automatic database rollback or claim of zero-downtime incompatible migrations.
Production teardown likewise requires an explicit drained maintenance operation.

Kubernetes deadlines assume a functioning node runtime. For unconfirmed termination,
identify the persisted attempt, pod UID and node; recover the kubelet or fence the
node and prove the processes cannot run before an audited reservation release.
Never force-delete a finalizer just to recover capacity on an unreachable node.
Alert on `capture_termination_unconfirmed` and inspect `capture_reservations`.
The gateway Cilium deny policy reserves cluster/node ports 80 and 443 against
browser requests; keep database and DNS connectivity on their separate ports.

Deployment identities are `foundation`, `initialization`, and `daemon` in
`webshot-infra`; the daemon chart is `deploy/charts/daemon` (`webshot-daemon`).
Daemon settings live under `daemon`, and its credential reference is
`credentials.daemon`, defaulting to `dev-daemon` in development and
`webshot-daemon` in production. Workload labels and selectors use `program`.
These identities require a fresh deployment: deliberately recreate existing
releases and resources rather than upgrading them under renamed identities.
Set `route.namespace` to match your Gateway; its default is `gateway-infra`.
Operation failure metrics and logs attribute errors with the `component` label
and field.
