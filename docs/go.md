# Go guidelines

Use Go 1.27 from devenv (`pkgs.go_1_27`). Use ordinary Go integers, strings,
errors, goroutines and contexts. Validate external configuration and protocol
boundaries; do not reproduce the previous checked-arithmetic/type framework.
Keep runtime memory and capture size limits in bytes; convert YAML GiB/MiB inputs
once when loading configuration. Keep runtime time settings as `time.Duration`;
convert YAML seconds/milliseconds and protocol seconds at their boundaries.

Use the standard `uuid` and `encoding/json/v2` packages. Dependencies remain
appropriate for PostgreSQL, S3, YAML, WHATWG URLs and browser protocols. Keep
composition explicit in `internal/daemon`; avoid service locators and frameworks.

All shipped Go binaries must build with `CGO_ENABLED=0`. Race tests enable cgo only for test instrumentation. Chromium and the trusted
daemons run in separate Kubernetes pods. OCI seccomp profiles live in deploy/security.

Preserve Kubernetes resource limits, namespace isolation, seccomp, egress policy, archive
identity and API contracts. Test asynchronous failures and cancellation through
the real database rather than reproducing implementation details in mocks.

Parallel integration tests own independent databases, buckets, ports and state.
Browser tests require the Kubernetes development stack and never skip isolation checks.

Keep handwritten code easy to scan: put arguments and fields of substantial
calls, declarations and literals on separate lines. Expand function bodies and
callbacks instead of packing statements onto one line. Separate logical stages
with blank lines, keeping an operation and its error check together. Group
standard-library imports before third-party imports, and retain gofmt formatting.

Check gopls diagnostics with the integration and browserintegration build tags
as well as normal builds. Fix deprecations and modernization suggestions instead
of suppressing them.
