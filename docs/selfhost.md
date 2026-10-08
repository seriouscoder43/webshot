# Deploy the production instance

`deploy/values/prod.yaml` describes the production Webshot instance. Adapt it and
copy `deploy/values/instance.example.yaml` to the ignored `instance.yaml`. Supply
an explicit Kubernetes context, published immutable image digests, Secret names,
and the database/storage endpoints the isolation verifier must prove unreachable.
Install Helm and Helmfile. Deploy with **`helmfile -e prod sync`**; no Nix,
locally generated certificates or generated `build/prod` directory is required.
Use `helmfile -e prod template` to review the manifests first.

The cluster must provide Cilium enforcement including node traffic, Kubernetes
ValidatingAdmissionPolicy support, resource quotas, and Linux amd64 capture nodes.
Install `deploy/security/captured-amd64.json` at
`/var/lib/kubelet/seccomp/webshot/captured-amd64.json` on those nodes, and configure
kubelet `podPidsLimit` between 1 and 256. The trusted verifier checks all amd64
nodes. Node provisioning belongs to your infrastructure; this repository does not
install privileged agents to change arbitrary production nodes.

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

The DSN file keys replace plaintext TOML DSNs; old keys are rejected. S3 uses the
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
node read/patch and node-proxy read permissions, plus capture probe Pod creation.
Kubernetes node-proxy access is powerful; restrict who can edit/run that image and
Job. Neither daemon accounts nor probe/browser Pods receive these privileges.
Probe Pods have no service-account token and use the same security/resource
constraints as captured. Rerun daemon sync after node or policy changes;
new nodes have no eligibility until verified. Node/kernel administrators remain
inside the trusted computing base.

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
