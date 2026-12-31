# PostgreSQL migrations

The `webshot-migrate-<hash>` Job runs pgmigrate for `capture_meta_db`
and then `shared_state_db`. Each database has its own `migrations.yml`
and migration history. Both require writable primary endpoints.
The database infrastructure handles failover.

## Adding a migration

Use `migrations/V####__*.sql` in the affected database directory.
Keep migration numbers consecutive and increasing. Make migrations
transactional by default. Update affected statements in `sql/query`
and their Go callers together.

## Generating queries

The root `sqlc.yaml` pairs each migration history with its own queries.
Put one statement per file in `sql/query/shared_state_db` or
`sql/query/capture_meta_db`. The tracer uses the first-line sqlc
annotation to identify the statement and the filename for its span name.
Keep filenames stable when editing queries.

Write native PostgreSQL placeholders (`$1`, `$2`, …). To run a query in
another client, bind the values or paste the file after `PREPARE q AS`
and supply them with `EXECUTE q(...)`.

When sqlc needs help inferring names or nullability, list all parameters
on the line below `-- name:`. For example, the first prefix page uses
`-- params: host, uri, upper_bound?, page_size`. The names correspond to
`$1` through `$4`. The `?` lets the caller pass SQL null for `$3`.
Introduce parameters in numeric order and reuse the same number for
repeated values.

The Go generator in `internal/store/generator` uses Oliphant to identify
PostgreSQL placeholders and expand the comments into named arguments
in a temporary copy. Invoking sqlc directly skips that step. Run the
tasks below, check the generated types (especially nullable timestamps)
and include the generated Go files with the SQL.

```sh
devenv tasks run proj:generate
devenv tasks run proj:check
go test -count=1 -tags integration ./integration
```

The tasks use sqlc from the nixpkgs revision in `devenv.lock`.
When `devenv update` brings in a new sqlc version, run `proj:generate`
and commit any changes to the bindings with the lockfile. Both
`proj:check` and `proj:ci` run `sqlc diff` to detect stale bindings.

## Schema versions

The [SQL contract](../../docs/contracts.md#sql-contracts) uses the single
row in each database's `webshot_schema_contract` table. For an incompatible
change, increment the version in the migration and update its matching
constant in `internal/store` in the same change.

| Database | Go constant | Checked at startup by |
| --- | --- | --- |
| `capture_meta_db` | `captureSchemaVersion` | `webshotd` |
| `shared_state_db` | `SharedSchemaVersion` | `webshotd` and `egressd` |

Review role grants when a query starts reading or writing new columns.
Test startup against a mismatched version with
`TestSchemaContractRefusesIncompatibleDatabase` in the integration suite.
