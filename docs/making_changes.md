# General guidelines

## Repo layout

- Go service and runtime commands: `cmd/`; implementation: `internal/`
- Configuration: `config/`; credential examples: `secret/`; SQL: `sql/`
- Shared API and DTO schemas, source of truth: `schema/`
- Unit tests: alongside Go packages; database/browser tests: `integration/`
- Tooling and build orchestration: `devenv.nix`, `devenv.yaml`, `packaging/images.nix`; flake adapter: `flake_shim.nix`

## Rules of engagement

- Follow `go.md` for Go changes.

- Do not implement backward compatibility or silent fallbacks.
- Do not introduce new environment variables.
