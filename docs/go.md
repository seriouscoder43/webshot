# Go guidelines

Use the Go toolchain pinned in [devenv.nix](../devenv.nix). Use ordinary Go integers, strings,
errors, goroutines and contexts. Validate external configuration and protocol
boundaries. Do not reproduce the previous checked-arithmetic framework.
Store memory and capture size limits in bytes. Convert GiB and MiB once when
reading YAML. Store durations as `time.Duration`. Convert seconds and
milliseconds when reading configuration or exchanging protocol messages.

Use the standard `uuid` and `encoding/json/v2` packages. Dependencies remain
appropriate for PostgreSQL, S3, YAML, WHATWG URLs and browser protocols. Keep
the startup sequence explicit in `internal/daemon`. Avoid service locators and
frameworks.

Build all shipped Go binaries with cgo disabled. Race tests enable cgo only
for test instrumentation. Chromium runs in a capture Pod, separate from
`webshotd` and `egressd`. The seccomp profile lives in `deploy/security/`.

Preserve Kubernetes resource limits, namespace isolation, seccomp, egress
policy, capture UUIDs, content hashes, S3 object keys and API contracts.
Test asynchronous failures and cancellation against PostgreSQL.

Parallel integration tests own independent databases, buckets, ports and state.
Browser tests require the Kubernetes development stack and never skip isolation checks.

Keep handwritten code easy to scan. Put arguments and fields of substantial
calls, declarations and literals on separate lines. Expand function bodies and
callbacks instead of packing statements onto one line. Separate logical stages
with blank lines, keeping an operation and its error check together. Group
standard-library imports before third-party imports, and retain gofmt formatting.

Check gopls diagnostics with the integration and browserintegration build tags
as well as normal builds. Fix deprecations and modernization suggestions instead
of suppressing them.
