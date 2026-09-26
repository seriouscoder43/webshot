# Build, run and test

devenv uses current nixos-unstable, locked in `devenv.lock`, and `pkgs.go_1_27`.
Enter the delegated environment once with `./delegated_devenv.sh`, or run one
task directly with `./delegated_devenv.sh tasks run proj:devTest`.
Avoid repeated devenv invocations while editing; each invocation reevaluates the
repository. Ordinary Go commands work inside the existing shell.

Tasks:

- `proj:devBuild` / `proj:prodlikeBuild`: static Go binaries and runtime assets
  under `build/`; verify ELF files have no interpreter or dynamic dependencies.
- `proj:devUp` / `proj:devDown`: build/start or stop the s6 development stack.
- `proj:devStatus` / `proj:devLogs`: inspect supervised services and their logs.
- `proj:devTest`: static build, vet, unit/race tests, isolated PostgreSQL tests,
  and real Chromium/S3/replay tests. Starts and cleans up its own s6 dependencies.
- `proj:devTestFailFast`: the same suite, stopping on the first failure.
- `proj:check`: formatting, vet and unit/race checks without browser infrastructure.
- `proj:generate`: regenerate Go DTOs from the OpenAPI schemas.
- `proj:devDbMigrate` / `proj:devDbBaseline`: explicit pgmigrate operations.

The runtime controller is `build/bin/webshot-runtime`. It accepts TOML through
`--config` and an absolute state path through `--state`; it adds no environment
configuration. Development state is `/tmp/webshot/dev`. Production-like tasks
use `/tmp/webshot/prodlike` and `config/prodlike.toml`, which requires
real external S3 credentials in `secdist.json`.

Both PostgreSQL DSNs must identify writable primary endpoints. Local mode starts
PostgreSQL and SeaweedFS under s6; external mode connects to configured services.
The runtime runs pgmigrate before starting webshotd and does not adopt unmanaged
database schemas automatically. Baseline an existing schema explicitly when
that is the intended migration operation.

Browser captures require a writable cgroup v2 parent with cpu/memory controllers.
The launcher moves itself into a `supervisor` leaf before starting children.
Other launchers can provide `--cgroup-root` explicitly. The runtime does not call
systemd; the shell launcher and NixOS unit provide the delegation.

Unit tests run with `go test ./...`. Database integration tests run with
`go test -tags integration ./integration`; PostgreSQL tools must be on PATH.
Browser tests add the `browserintegration` tag and require
`-browser-config /tmp/webshot/dev/config.toml` after starting infrastructure.
Use `CGO_ENABLED=1 go test -race ...` for race instrumentation; release builds
keep cgo disabled. Failed browser runs are retained and their paths are printed.

The standalone Nix package uses `buildGo127Module`; `nix build .#webshot` builds
all three static executables and pins Chromium's sandbox closure and UI assets.
