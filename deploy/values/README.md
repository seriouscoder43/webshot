# Production values and credentials

Helmfile loads `common.yaml`, then `prod.yaml`, then `instance.yaml`.
Copy `instance.example.yaml` to the ignored `instance.yaml` in this
directory. Replace the placeholders and review the inherited defaults.

- Set `kubeContext` and the published `images` mapping. Use immutable
  indexes for both supported architectures.
- Set `certManager.install` explicitly. Enable it to install the pinned
  chart or disable it to use an existing installation.
- Configure `route` and `daemon.s3` for the public Gateway and archive
  bucket. Set `observability.otlpEndpoint` to the OTLP/HTTP backend base
  URL. See `deploy/observability/README.md` for export settings.
- List the database and storage endpoints as `host:port` entries under
  `verification.blocked`. `verify-isolation` checks that capture Pods
  cannot connect to those addresses directly.

## PostgreSQL

Provision writable primary endpoints for both databases. The capture
schema requires PostgreSQL support for virtual generated columns. Keep
connection strings out of Helm values and release history. Use your
secret manager to create distinct Secrets in `webshot`.

| Secret name setting | Keys | Consumer |
| --- | --- | --- |
| `credentials.daemon` | `capture-dsn`, `shared-dsn` | `webshotd` |
| `credentials.egress` | `shared-dsn` | `egressd` |
| `credentials.migration` | `capture-dsn`, `shared-dsn` | Migration Job |

Reserve schema changes for the migration role. Give `egressd` access
only to shared state. Its role must own no tables or schemas. After
migration, apply the grants in `deploy/postgres/egress-grants.sql` as
the shared database owner. The example uses the login role `webshot_egress`.

Additional grant required. The example omits `result_submitted_at`.
When traffic exceeds the limit, `egressd` records the failure, submission
time and token revocation together. Include the following permission
alongside the example grants.

```sql
grant update (result_submitted_at) on capture_attempt to webshot_egress;
```

Restart the affected Deployments when rotating database credentials.
Updating a mounted Secret leaves existing connection pools open.

## S3 credential rotation

Choose exactly one source under `s3Credentials`.

- `existingSecret` names a separate Secret in `webshot` containing a
  `credentials.json` key. Rotate it before expiry, allowing time for
  Kubernetes to project the update.
- `writer` adds a container named `s3-credential-writer` to each `webshotd`
  Pod. Select its digest-pinned image with `writer.imageKey` and pass any
  arguments in `writer.args`. Only this container receives the token for
  `writer.tokenAudience` at `/s3-identity/token`. Optional `writer.config`
  is mounted read-only at `/s3-writer/writer.yaml`. Use it for issuer
  settings and identifiers.

For each signed request, `webshotd` reads `/s3-credentials/credentials.json`
in AWS process credential format. Supply `Version` 1, `AccessKeyId`,
`SecretAccessKey`, a future RFC 3339 `Expiration` and any `SessionToken`
from the issuer. When using `s3Credentials.writer`, configure the container
to replace the file atomically before expiry. Provide the first valid
file before the startup check times out. After startup, invalid credentials
fail readiness and signing until a valid replacement arrives.

### Yandex Cloud

1. Create a dedicated IAM service account. Register the cluster OIDC
   issuer and JWKS URL for workload identity federation. Bind the
   Kubernetes `webshotd` ServiceAccount in `webshot` to the IAM account.
   Match the allowed token audience to `yandex.example.yaml`.
2. Grant the IAM account `iam.serviceAccounts.ephemeralAccessKeyAdmin`
   in its dedicated IAM folder and `storage.editor` on the archive
   bucket. Enable ephemeral key authentication and browser reads with
   replay CORS.
3. Replace the entire `daemon.s3` and `s3Credentials` blocks with those
   from `yandex.example.yaml`. Fill in the bucket and account identifiers
   and supply the published `images.s3-credential-writer` digest.
4. Test upload, deletion and replay across a renewal in staging. Check
   the next expiry in the `s3-credential-writer` logs. Follow the production
   maintenance procedure for cutover. Retire the old key only after
   successful renewal and after checking for other consumers.

`s3-credential-writer` exchanges the projected token for an access token
using `token_exchange`. It sends that token with the JSON request in
`mint.body` to `mint.url` and reads the fields named in `mint.fields`.
Set `mint.session_name_field` if the issuer requires a generated session
name.

## Capture limits and purges

`capture.timeoutSeconds` limits each browser run. Together with
`capture.overheadSeconds` it sets the deadline from job submission.
Budget for queueing, Pod startup, upload and publication. Retries keep
the original deadline. Compare the `capture.wait` span with queue depth
before increasing the overhead.

`capture.sizeMiB` limits collected data and the final archive. During
collection `egressd` caps traffic at that size times
`capture.networkRatio`. Before publication `webshotd` checks the same
ratio against the actual compressed archive size.

An accepted `deny-and-purge` request queues deletion. A public archive can
remain accessible until the S3 delete succeeds. `daemon.purge.delete_batch_size`
bounds each metadata batch. `daemon.purge.job_timeout_sec` limits each
scan attempt and each S3 deletion. Unfinished work remains available
for retry.
