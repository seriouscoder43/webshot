# Integration tests

Run commands from the repository root in the development shell.
`go test ./deploy` checks Helm manifests offline. To test the Go packages
against a temporary local PostgreSQL instance, run

```sh
go test -count=1 -tags integration ./integration
```

## Browser tests

Run `devenv tasks run proj:devUp` after image changes. Then use
`devenv tasks run proj:devTest` or `proj:devTestFailFast`. Both run
the race detector and manage port forwarding.
The equivalent direct invocation is `go run ./cmd/proj test -mode dev`.

To select a browser test, stop the managed forwards first. The fixture
creates its own forwards to the public and admin APIs and SeaweedFS.
Restore the managed forwards afterward, including after a failed test.

```sh
devenv tasks run proj:devForwardStop
go test -count=1 -tags integration,browserintegration ./integration \
  -run '^TestBrowserEndToEndReplay$'
devenv tasks run proj:devForward
```

Pass fixture options after `-args`. Use `-browser-url` and `-browser-admin`
for HTTP URLs on `127.0.0.1` with explicit ports. See `browser_test.go`
for the API defaults and `browser_fixture_test.go` for the S3 port.
Override the dev context and kubeconfig with `-browser-context` and
`-browser-kubeconfig`. Use `-browser-config` to supply host YAML for
S3 recovery tests.

The replay test opens an archive at a higher pixel density than the
original capture to check responsive images. See `patches/README.md`
when updating ReplayWeb.page.

The dev VM has no default route to public IPv6-only sites. On loopback,
`TestEgressdEnforcesHTTPSPolicy` connects to `egress.Gateway` over IPv4
and checks access to an IPv6-only HTTPS origin.

## Capture load test

Run each workload in a separate Linux process without the race detector.
Peak RSS covers the process lifetime, including shared input and local
HTTP endpoints. PostgreSQL runs separately.

```sh
go test -count=1 -tags integration,loadtest -run '^TestCaptureLoad$' -v ./integration
```

Pass workload flags after `-args`. See `capture_load_test.go` for flag
defaults and `testStack` in `cmd/proj/tasks.go` for the workloads CI runs.

- Use `-load-profile` to choose the `prod` or `dev` capture limits.
- Use `-load-waves` and `-load-concurrency` to submit results in waves.
  Each wave starts when the previous uploads return, while archive
  creation may continue.
- Use `-load-queued` to queue jobs instead. Simulated Pods submit results
  as soon as `service.Service` dispatches each job. The test samples
  queued uploads and unfinished results throughout the run.

The fixture submits synthetic results through the capture protocol to
an HTTP handler in the test process. The handler from `remote.Runner`
saves them in PostgreSQL. `remote.Runner.Capture` builds the archives
and `service.Service` uploads them to a local receiver through the S3
client. The test excludes Chromium, Kubernetes scheduling and remote
storage latency. The congestion tests separately check request admission,
cancellation and slot release.

The chart's CPU limit for `webshotd` sets Go parallelism. After the run,
the test compares peak RSS with the memory limit for `webshotd`. There
is no Pod memory cap. Excess memory, rejected or late results, incomplete
jobs, missing uploads and leftover reservations fail the test. Compare
throughput and wait times on similar hardware.
