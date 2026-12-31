# API and SQL contracts

Update contracts, handlers, queries and tests together. Before committing,
check that the documented inputs and outputs agree with the code.

## HTTP contracts

OpenAPI defines the public and admin APIs, the capture protocol and
shared types. After editing a schema, regenerate the Go types. The
generator covers the public API, capture protocol and shared types.

```sh
devenv tasks run proj:generate
```

Check the affected handlers and update unit and integration tests as
part of the [development workflow](workflows.md).

## SQL contracts

Check query parameters and returned columns against the Go callers.
The capture metadata and shared state databases have independent schema
versions. For an incompatible change, increase the affected version in
a migration and update the matching Go constant in the same change.

At startup, `webshotd` checks both databases and `egressd` checks shared
state. Coordinate incompatible changes with the [deployment](selfhost.md).
