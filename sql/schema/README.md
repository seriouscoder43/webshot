# PostgreSQL migrations

The `webshot-migrate-<hash>` Job runs pgmigrate for `capture_meta_db`
and then `shared_state_db`. Each database has its own `migrations.yml`
and migration history. Both require writable primary endpoints.
The database infrastructure handles failover.

## Adding a migration

Use `migrations/V####__*.sql` in the affected database directory.
Keep migration numbers consecutive and increasing. Make migrations
transactional by default. Update affected statements in `sql/query`
and their Go callers together. The Go commands embed those statements.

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
