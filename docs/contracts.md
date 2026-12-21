# API and SQL contracts

Use this guide when changing an HTTP API, schema or SQL query and when
preparing a commit.

## HTTP API and DTO schemas

| Contract | OpenAPI source |
| --- | --- |
| Public API | `schema/public/webshot.yaml` |
| Admin API | `schema/admin/webshot.yaml` |
| Capture protocol | `schema/internal/capture.yaml` |
| Shared request and error types | `schema/common/common.yaml` |

Run `go generate ./internal/api` to generate Go types from the public,
shared and capture protocol schemas. 

Update each schema together with the affected handlers and queries. Check
query parameters and returned columns. Update the tests in the relevant Go
packages and `integration/` in the same change.

## SQL contracts

Database migrations live in `sql/schema/capture_meta_db/` and
`sql/schema/shared_state_db/`. Query contracts live in `sql/query/*.sql`.

The Go commands embed SQL queries. Both `webshotd` connection pools use
primary endpoints. The database infrastructure handles failover and replica
routing. The migration Job runs pgmigrate with its native YAML settings.
pgmigrate tracks migration history.

Each database has a `webshot_schema_contract` row with the schema version
expected by the Go commands. At startup, both the capture metadata database
(`capture_meta_db`) and the shared state database (`shared_state_db`) are
checked by `webshotd`. Only shared state is checked by `egressd`.
For an incompatible change, increase the affected database's version in a
migration and update `captureSchemaVersion` or `SharedSchemaVersion` in
`internal/store` in the same change.
