# General guidelines

## Repo layout

- `cmd/` contains Go commands. Their implementations live in `internal/`.
- `deploy/values/` contains Helm values, including `instance.example.yaml`
  and `yandex.example.yaml` with examples of credential references.
- `schema/` contains the OpenAPI schemas. `sql/` contains migrations and queries.
- Unit tests live alongside Go packages. Database and browser tests live in `integration/`.
- `devenv.nix` and `devenv.yaml` define tools and build tasks.

## Rules of engagement

- Follow `go.md` for Go changes.

- Do not implement backward compatibility or silent fallbacks.
- Do not introduce new environment variables.
