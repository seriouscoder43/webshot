# Contracts: API, schemas, SQL

Use this when changing HTTP APIs, schema, SQL, or when preparing commits.

## HTTP API and DTO schemas

Source-of-truth schemas live under `schema/`:

- Public API: `schema/public/webshot.yaml`
- Admin API: `schema/admin/webshot.yaml`
- Internal capture protocol: `schema/internal/capture.yaml`
- Shared DTOs: `schema/common/common.yaml`
- Additional DTO sources: `schema/cdp.yaml`, `schema/browsertrix_pages.yaml`, `schema/wacz.yaml`

Public DTOs are generated into `internal/api/` by `go generate ./internal/api`.
The generator uses oapi-codegen with the standard `uuid.UUID` type. The service
uses standard JSON v2 and rejects unknown request fields. OpenAPI remains YAML
because that is its native source format; service and runtime settings are TOML.

When a schema changes, keep these aligned in the same change:

- schema source files
- handler and business logic
- SQL shapes, when relevant
- service tests

## SQL contracts

- Database bootstrap schemas live under:
  - `sql/schema/capture_meta_db/`
  - `sql/schema/shared_state_db/`
- Query contracts live in `sql/query/*.sql`.

SQL is embedded directly into the Go service. Both pgx pools connect to primary
endpoints; replica routing and failover belong to the database infrastructure.
pgmigrate still owns migration history and its native YAML settings.

The `webshot_schema_contract` singleton is checked by both daemons at startup.
Increase its version in a migration when changing incompatible runtime contracts,
and update the daemon's expected version in the same change. pgmigrate still owns
migration history; the singleton is a compatibility guard, not a migration runner.
