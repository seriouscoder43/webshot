# Postgres Schema Management

The `webshot-migrate-<hash>` Job runs `pgmigrate` for the capture metadata and
shared state databases. At startup, [schema versions](../../docs/contracts.md#sql-contracts)
are checked by `webshotd` and `egressd`.

## Layout

- `capture_meta_db/`
  - `migrations.yml`: pgmigrate configuration (schema, serial version checks, etc.)
  - `migrations/V####__*.sql`: ordered migrations
- `shared_state_db/`
  - `migrations.yml`
  - `migrations/V####__*.sql`

## Conventions

- Migration versions must be consecutive integers in increasing order.
- Migrations should be transactional by default.
