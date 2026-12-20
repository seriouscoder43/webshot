# Deploy the production instance

`deploy/values/prod.yaml` contains the shared production defaults. Copy
`deploy/values/instance.example.yaml` to `deploy/values/instance.yaml` and fill in
the Kubernetes context, immutable image digests, archive bucket settings, Secret
names, public hostname, database and storage endpoints for the isolation
verifier, and the [telemetry endpoint](observability.md#collection-and-export).
Install Helm and Helmfile. Deploy with `helmfile -e prod sync`. This needs
no Nix, locally generated certificates or generated `build/prod` directory.
Use `helmfile -e prod template` to review the manifests first.

The cluster must provide Cilium enforcement including node traffic, Kubernetes
ValidatingAdmissionPolicy support, resource quotas, and Linux amd64 or arm64 capture
nodes. A single deployment can use both architectures. Set the kubelet's
`podPidsLimit` within the range accepted by the
[isolation verifier](../internal/isolation/controller.go). See the
[development kubelet settings](../deploy/cluster/vm.nix) for an example.
Designate each capture node with this label.

```sh
kubectl --context YOUR_CONTEXT label node YOUR_NODE webshot.io/capture-node=true
```

The `foundation` release installs the `webshot-profile` DaemonSet on designated
Linux amd64 and arm64 nodes. `prepare-node` installs `deploy/security/captured.json`
under a filename containing its SHA-256 digest. The host mount is limited to
`/var/lib/kubelet/seccomp/webshot`. The namespace must permit this mount and
nodes must permit writes there. `prepare-node` runs as root with all Linux
capabilities dropped, privileged mode disabled and no credentials. It rejects
a symlink or an existing file with different contents. Older profiles remain
installed during upgrades.

Production images must cover both platforms through immutable OCI index references.
CI exports tested native image bundles for each architecture. Publish matching
bundles built from the same source revision.

```sh
go run ./cmd/proj publish-images ./images-amd64 ./images-arm64 registry.example/webshot ./images.yaml
```

Run this from the repository with the [pinned Go toolchain](../devenv.nix), Skopeo
and Crane. Configure registry authentication first. The command validates
both native image sets, publishes the production images, checks each index
and replaces the output values after all checks succeed.
Copy the resulting `images` mapping into `instance.yaml`. Building from source uses
Nix. Deploying published images requires only Helm and Helmfile.

Set `certManager.install` explicitly. Enable it to install the pinned chart
or disable it to use your existing cert-manager installation. Helmfile
does not detect or adopt existing resources. It syncs the `foundation`,
`initialization` and `daemon` releases in that order. Missing credentials
or certificates, a failed migration or failed isolation checks stop the sync.
Kubernetes Pod admission and scheduling both require the current
[verification generation](architecture.md#node-verification-and-deployment).
Keep both checks in place when troubleshooting.

## Credentials and capture traffic

Create credential Secrets in namespace `webshot` using your secret-management
service. You can sync `foundation` first to create the namespace.
Plan a migration for any resources you already manage outside Helm.

| Secret reference | Required keys | Mounted into |
| --- | --- | --- |
| `credentials.daemon` | `capture-dsn`, `shared-dsn` | `webshotd` |
| `credentials.egress` | `shared-dsn` | `egressd` |
| `credentials.migration` | `capture-dsn`, `shared-dsn` | migration Job |

Both databases must exist and accept writes on their primary endpoints.
Only the migration role changes schemas. `webshotd` checks both schema
versions on startup. `egressd` checks only the shared state database.
The [`egressd` database role](../deploy/postgres/egress-grants.sql) must own
no schemas or tables. `egressd` has no access to the capture metadata database,
S3 credentials or a Kubernetes token.

Keep credential values out of Helm values and release history. If a change
requires new database connections, plan to restart the affected Deployments.
Updating Secret files leaves the existing connection pools open.

The capture protocol uses private HTTP on `webshotd` port 8082. The attempt
token, assignments and results travel in cleartext at this layer. Proxy
authentication also sends the token over HTTP. Keep both ports private and
provide authenticated encryption between nodes whenever these connections
cross an untrusted network. Network policies limit which Pods can connect.

cert-manager maintains the CA for HTTPS inspection by `egressd`. Renewal
retains the CA key. Each capture Pod receives its attempt token and the
public CA certificate. Only `egressd` mounts the CA key and reads it from
the same projected Secret revision as the certificate. An invalid CA
replacement fails readiness.

Before replacing a CA key or trust root, stop accepting `POST /v1/capture`
requests and let outstanding attempts finish or terminate them. Replace the
certificates, wait for the projected files to update and run
`helmfile -e prod sync` again. Follow the [rollout procedure](#rollout-and-maintenance)
before accepting new capture jobs.

In development, restart the nginx fixture Deployment after manually renewing
its leaf certificates so nginx loads the new files.

## Node verification

The `isolation-verifier` Deployment runs `verify-isolation --mode controller`.
Its `isolation-verifier` ServiceAccount can read and patch nodes, read through
the Kubernetes node proxy and create probe Pods in `webshot-probe`. Restrict
who can change or run this image and edit the Deployment. Only the verifier
needs these privileges. `webshotd`, `egressd`, capture Pods and probe Pods
do not receive them.

Probe Pods run `captured --probe` with the same resource and isolation limits
as capture Pods. They receive no ServiceAccount token and have a separate
[quota](../deploy/charts/foundation/templates/quota.yaml). The scheduler
waits for resources on the designated node.
A finalizer keeps the probe Pod available for termination checks across
verifier restarts and node loss.

After `prepare-node` installs the profile, each node must pass isolation, PID,
network and termination checks. The [verifier](../internal/isolation/controller.go)
periodically checks node eligibility. A reboot, loss of readiness, profile
installation failure or expired verification removes eligibility until checks
pass again. On verifier startup or a change of verification generation, all
designated nodes must pass before any becomes eligible. The verifier then
checks newly designated nodes individually.

The `webshot-verify-<generation>-<revision>` Job runs `verify-isolation --mode wait`
under the read-only `verification-gate` ServiceAccount. Helm waits for this Job to
succeed. For an ineligible node, check `isolation-verifier` logs and readiness
of the node's `webshot-profile` Pod. Isolation depends on node and kernel
administrators. Follow the maintenance procedure below when changing policy
or kubelet settings.

## Public traffic and replay

Configure `route` for the operator's public Gateway. Configure its Gateway API
controller, HTTPS listener, redirects, trusted proxy hops and client rate
limits. Label its namespace `webshot.io/public-gateway=true`. Route traffic
only to the `public` port of `webshotd`. Keep the admin API and capture
protocol private. See the [Gateway guide](../deploy/gateway/README.md).

Set `daemon.s3.public_base_url` to the public base URL for WACZ downloads.
`webshotd` appends `<capture UUID>.wacz` to this URL. Replay clients fetch
it directly, so enable anonymous reads and replay CORS. `webshotd` uses
`daemon.s3.endpoint` for signed uploads and deletes.

## S3 credential rotation

`webshotd` reads `/s3-credentials/credentials.json` for every signed request.
Use the [AWS process credential format](https://docs.aws.amazon.com/sdkref/latest/guide/feature-process-credentials.html).
The [credential reader](../internal/storage/credentialfile/file.go) checks
`Version`, `AccessKeyId`, `SecretAccessKey` and a future RFC 3339 `Expiration`.
Include `SessionToken` when the issuer provides one. The first valid file must
arrive before the [startup deadline](../internal/daemon/readiness.go).
After startup, unusable credentials fail readiness and signing, and a valid
replacement restores both.

Set one credential source in `instance.yaml`.

- `s3Credentials.writer` runs an S3 credential writer in each `webshotd` Pod. Pick its
  digest-pinned image in `images` with `writer.imageKey` and supply any
  `writer.args`. The writer must replace the file atomically before expiry.
  `writer.tokenAudience` gives only the writer a projected ServiceAccount token
  at `/s3-identity/token`. Optional `writer.config` is mounted read-only as
  `/s3-writer/writer.yaml`. Put issuer settings and identifiers there.
- `s3Credentials.existingSecret` names a separate Secret in the `webshot`
  namespace with a `credentials.json` key. Use your rotation tool to update
  it ahead of expiry, allowing time for Kubernetes to project the update.
  [Secret volume updates](https://kubernetes.io/docs/concepts/configuration/secret/#using-secrets-as-files-from-a-pod)

The bundled `s3-credential-writer` uses `token_exchange` for an HTTPS POST
form and fills in `subject_token` from the projected ServiceAccount token. It sends the
returned `access_token` as a bearer token to `mint.url`, posts `mint.body`
as JSON, and reads the returned credentials by the names in `mint.fields`.
`mint.session_name_field` can name a field to fill with a generated session
name. The Yandex example configures these requests.

### Yandex Cloud

1. Create a dedicated Yandex IAM service account and register the cluster's
   Kubernetes OIDC issuer and JWKS URL with Yandex workload identity federation.
   Bind the `webshotd` ServiceAccount in namespace `webshot` to the Yandex
   account. Match the allowed token audience to `s3Credentials.writer.tokenAudience`
   in the [Yandex example](../deploy/values/yandex.example.yaml).
   [Yandex workload identity setup](https://yandex.cloud/en/docs/iam/operations/wlif/setup-wlif)
2. Grant the dedicated account `iam.serviceAccounts.ephemeralAccessKeyAdmin`
   in its dedicated IAM folder and `storage.editor` on the archive bucket.
   Configure the bucket to accept ephemeral key authentication and provide
   browser reads with replay CORS. See
   [ephemeral key permissions](https://yandex.cloud/en/docs/iam/operations/authentication/manage-ephemeral-keys)
   and [S3 authentication options](https://yandex.cloud/en/docs/storage/s3/).
3. Copy the `daemon.s3` and `s3Credentials` blocks from
   [the Yandex example](../deploy/values/yandex.example.yaml) into `instance.yaml`.
   Replace all bucket and service account placeholders and supply the published
   `images.s3-credential-writer` digest. The writer exchanges the ServiceAccount token
   for an IAM token and requests a temporary key scoped to uploads and deletes
   in that bucket. It schedules renewal from the expiry returned by Yandex.
   [Ephemeral key API](https://yandex.cloud/en/docs/iam/awscompatibility/api-ref/TemporaryAccessKey/createEphemeral)
4. Test upload, deletion, and browser replay across a renewal in staging.
   The `s3-credential-writer` logs show the next expiry after replacement.
   Stop accepting new capture jobs for the production cutover below. Retire the old
   static S3 key once the new deployment renews successfully and the key has
   no other consumers.

## Rollout and maintenance

Use this procedure for changes to capture images or security policy and
for incompatible schema or configuration changes.

1. Stop accepting new `POST /v1/capture` requests. Let outstanding jobs
   finish or fail them and confirm Pod termination.
2. Scale down `webshotd` and `egressd`. Kubernetes updates these resources
   separately, so drain jobs before changing the security policy.
3. Run `helmfile -e prod sync` with the reviewed values. Resume accepting
   capture jobs only after verification succeeds.

If a migration fails, repair the cause, delete the failed `webshot-migrate-<hash>`
Job and run the sync again. Completed initialization Jobs with unchanged
inputs do not run again. Plan for downtime during incompatible migrations.
Migrations have no automatic rollback. Drain capture jobs before removing a
production deployment.
Remove `capture.concurrency` from instance values when upgrading to scheduling
based on per-Pod resource requests.

The [capture deadline migration](../sql/schema/shared_state_db/migrations/V0008__capture_deadlines.sql)
updates the shared state schema contract. Keep `webshotd` and `egressd`
stopped during this migration. Existing Pods and Secrets retain their names,
and running attempts retain their deadlines. For existing pending jobs,
the migration adds a fixed interval to the original submission time.
Time spent offline counts toward that deadline.
The first rollout changes the verification generation. On restart `webshotd`
replaces stale queued Pods that still have time left.

For new jobs, `capture.timeoutSeconds` limits each browser run. The
[job timeout](architecture.md#limits-and-failures) is the sum of
`capture.timeoutSeconds` and `capture.overheadSeconds`. Allow for queueing,
Pod startup and upload when sizing the overhead. Monitor
`capture_queue_pending` and the [`capture.wait` span](observability.md#reading-a-capture-trace)
for queue delays.

The prefix tree migrations for
[capture metadata](../sql/schema/capture_meta_db/migrations/V0003__prefix_tree.sql)
and [shared state](../sql/schema/shared_state_db/migrations/V0006__prefix_tree.sql)
rebuild affected trees from the stored keys. Keep `webshotd` and `egressd`
stopped until both migrations finish. Older binaries encode long URL
components differently and can match unrelated paths.

The purge migrations add
[`archive_deletion`](../sql/schema/capture_meta_db/migrations/V0004__archive_deletions.sql)
to capture metadata and
[`purge_request`](../sql/schema/shared_state_db/migrations/V0007__purge_requests.sql)
to shared state. Give the `webshotd` role select, insert,
update and delete access to both tables before restarting `webshotd` and `egressd`.
Resubmit any unfinished purges from older releases through the admin endpoint.
The migrations leave existing deny rules alone.

After the upgrade, [`deny-and-purge`](../schema/admin/webshot.yaml) accepts
the request once the deny rule and purge request commit together.
`webshotd` scans for captures matching the policy prefix. Each batch removes
up to `daemon.purge.delete_batch_size` capture rows
and queues their UUIDs for WACZ deletion. `daemon.purge.job_timeout_sec` sets
a timeout for each scan attempt and each S3 deletion. A timeout or restart
leaves unfinished work available for retry. A WACZ can remain accessible at
its public URL until S3 deletion succeeds.

Kubernetes deadlines assume a functioning node runtime. For unconfirmed termination,
identify the attempt in PostgreSQL, the Pod UID and the node. Recover the
kubelet or fence the node. Prove that the processes cannot run before releasing
the reservation and record the evidence for audit.
Never force-delete a finalizer just to recover capacity on an unreachable node.
Alert on `capture_termination_unconfirmed` and inspect `capture_reservations`.
The [`egressd-cluster-destinations` policy](../deploy/charts/foundation/templates/network.yaml)
blocks browser requests to cluster and node addresses on the standard HTTP
and HTTPS ports. Keep database and DNS traffic on separate ports.

## Helm release names and settings

The `foundation`, `initialization` and `daemon` Helm releases use the
`webshot-infra` namespace. The `daemon` release uses the `webshot-daemon`
chart in `deploy/charts/daemon`. Configure `webshotd` under `daemon`.
The [development](../deploy/values/dev.yaml) and [production](../deploy/values/prod.yaml)
values set its database Secret reference in `credentials.daemon`. Workload
labels and selectors use `program`. If an older deployment uses other names,
recreate the releases and resources under the current names. Renaming them
requires a fresh deployment.

Set `route.namespace` to the public Gateway's namespace. See
[capture metrics](observability.md#capture-metrics) for the `component`
field in operation failure logs and metrics.
