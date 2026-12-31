# API and SQL contracts

Update contracts, handlers, queries and tests together. Before committing,
check that the documented inputs and outputs agree with the code.

## HTTP contracts

OpenAPI defines the public and admin APIs, the capture protocol and
shared types. Use the generated Go types for JSON responses in handlers
and tests. After editing a schema, regenerate the types.

```sh
devenv tasks run proj:generate
```

Integration tests check response status codes, content types and bodies
against the contract for each listener. Include errors from middleware
when updating the contracts and tests. Follow the
[development workflow](workflows.md) to verify the changes.

## SQL contracts

Use sqlc to generate typed pgx methods for each database. After editing a
migration or a query, run `devenv tasks run proj:generate`
and check the generated parameters and results against the Go callers.
Keep transactions and recovery decisions in Go.

The capture metadata and shared state databases have independent schema
versions. For an incompatible change, increase the affected version in
a migration and update the matching Go constant in the same change.

At startup, `webshotd` checks both databases and `egressd` checks shared
state. Coordinate incompatible changes with the [deployment](selfhost.md).
