# Deploy the production instance

`deploy/values/prod.yaml` contains the shared production defaults. Copy
`deploy/values/instance.example.yaml` to `deploy/values/instance.yaml` and fill in
the Kubernetes context, immutable image digests, archive bucket settings, Secret
names, public hostname, database and storage endpoints for the isolation
verifier, and the [telemetry endpoint](observability.md).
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

Production images must cover both platforms through immutable OCI index references.
CI exports tested native image bundles for each architecture. Publish matching
bundles built from the same source revision.

```sh
go run ./cmd/proj publish-images ./images-amd64 ./images-arm64 registry.example/webshot ./images.yaml
```

Run this from the repository with Go 1.27, Skopeo and Crane, with registry
authentication already configured. It validates both native image sets, publishes
seven production images, checks each index and replaces the output values after
all succeed.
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
| `credentials.daemon` | `capture-dsn`, `shared-dsn` | webshotd |
| `credentials.egress` | `shared-dsn` | egressd |
| `credentials.migration` | `capture-dsn`, `shared-dsn` | migration Job |

Both databases must exist and be writable primaries.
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
constraints as captured. Probes have a separate one-Pod quota in `webshot-probe`.
The scheduler places them on their designated node once resources are available.
Their termination finalizer preserves unresolved probes across coordinator
restarts and node loss.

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

## S3 credential rotation

Webshot uses the current `/s3-credentials/credentials.json` for every signed
request. The file uses the AWS process credential format with `Version` set
to `1`, `AccessKeyId`, `SecretAccessKey`, and a future RFC 3339 `Expiration`.
Include `SessionToken` when the issuer provides one. Webshot waits up to one
minute for the first valid file. After startup, unusable credentials fail
readiness and signing, and a valid replacement restores both. [Credential format](https://docs.aws.amazon.com/sdkref/latest/guide/feature-process-credentials.html)

Set one credential source in `instance.yaml`.

- `s3Credentials.writer` runs a helper in each Webshot Pod. Pick its
  digest-pinned image in `images` with `writer.imageKey` and supply any
  `writer.args`. The helper must replace the file atomically before expiry.
  `writer.tokenAudience` gives only the helper a projected identity token
  at `/s3-identity/token`. Optional `writer.config` is mounted read-only as
  `/s3-writer/writer.yaml`. Put issuer settings and identifiers there.
- `s3Credentials.existingSecret` names a separate Secret in the `webshot`
  namespace with a `credentials.json` key. Use your rotation tool to update
  it ahead of expiry, allowing time for Kubernetes to project the update.
  [Secret volume updates](https://kubernetes.io/docs/concepts/configuration/secret/#using-secrets-as-files-from-a-pod)

The bundled `s3-credential-writer` uses `token_exchange` for an HTTPS POST
form and fills in `subject_token` from the mounted Pod token. It sends the
returned `access_token` as a bearer token to `mint.url`, posts `mint.body`
as JSON, and reads the returned credentials by the names in `mint.fields`.
`mint.session_name_field` can name a field to fill with a generated session
name. The Yandex example configures these requests.

### Yandex Cloud

1. Create a dedicated Yandex IAM service account and register the cluster's
   Kubernetes OIDC issuer and JWKS URL with Yandex workload identity federation.
   Bind the `webshotd` service account in namespace `webshot` to the Yandex
   account and use `urn:webshot:s3:yandex` as the allowed token audience.
   [Yandex workload identity setup](https://yandex.cloud/en/docs/iam/operations/wlif/setup-wlif)
2. Grant the dedicated account `iam.serviceAccounts.ephemeralAccessKeyAdmin`
   in its dedicated IAM folder and `storage.editor` on the archive bucket.
   Configure the bucket to accept ephemeral key authentication and provide
   browser reads with replay CORS.
   [Ephemeral key permissions](https://yandex.cloud/en/docs/iam/operations/authentication/manage-ephemeral-keys) · [S3 authentication options](https://yandex.cloud/en/docs/storage/s3/)
3. Copy the `daemon.s3` and `s3Credentials` blocks from
   [the Yandex example](../deploy/values/yandex.example.yaml) into `instance.yaml`.
   Replace all bucket and service account placeholders and supply the published
   `images.s3-credential-writer` digest. The helper exchanges the Pod token
   for an IAM token and requests a one-hour key scoped to uploads and deletes
   in that bucket. It schedules renewal from the expiry returned by Yandex.
   [Ephemeral key API](https://yandex.cloud/en/docs/iam/awscompatibility/api-ref/TemporaryAccessKey/createEphemeral)
4. Test upload, deletion, and browser replay across a renewal in staging.
   The `s3-credential-writer` logs show the next expiry after replacement.
   Drain capture admission for the production cutover below. Retire the old
   static S3 key once the new deployment renews successfully and the key has
   no other consumers.

## Rollout and maintenance

Before changing capture images, security policy, or incompatible schema/configuration,
stop public capture admission,
drain/fail outstanding jobs, and scale the trusted daemons down. Then sync the
reviewed stack and restore admission only after verification succeeds. Kubernetes does not apply a multi-resource security change atomically; draining is
required before applying it. A migration
failure requires repair and an explicit retry (delete the failed initialization
Job, then sync); completed Jobs are not rerun on an unchanged apply. There is no
automatic database rollback or claim of zero-downtime incompatible migrations.
Production teardown likewise requires an explicit drained maintenance operation.
Remove `capture.concurrency` from instance values when upgrading to scheduling
based on per-pod resource requests.

Capture metadata migration V0003 and shared state migration V0006 rebuild
affected prefix trees from the stored keys. Keep `webshotd` and `egressd`
stopped until both migrations finish. Older binaries encode long URL
components differently and can match unrelated paths.

Capture metadata migration V0004 adds `archive_deletion` and shared state
migration V0007 adds `purge_request`. Give the `webshotd` role select, insert,
update and delete access to both tables before restarting the daemons.
Resubmit any unfinished purges from older releases through the admin endpoint.
The migrations leave existing deny rules alone.

After the upgrade, `deny-and-purge` returns 202 once the deny rule and purge
request commit together. Each scan moves up to `purge.delete_batch_size`
capture IDs at a time from visible metadata to the deletion queue.
`purge.job_timeout_sec` bounds each scan attempt and each individual archive
delete. A timeout or restart leaves unfinished work available for retry.
An archive can remain accessible through its direct S3 URL until deletion
succeeds.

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
