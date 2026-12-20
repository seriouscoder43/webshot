# General guidelines

## Repo layout

- `cmd/` contains Go commands. Their implementations live in `internal/`.
- `deploy/values/` contains Helm values.
- `schema/` contains the OpenAPI schemas. `sql/` contains migrations and queries.
- Unit tests live alongside Go packages. Database and browser tests live in `integration/`.
- `devenv.nix` defines tools and build tasks.
