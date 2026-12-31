# Development and verification

Run devenv tasks from the repository root with Nix installed. You can
check Go changes without starting the local cluster.

```sh
devenv tasks run proj:check
```

This checks the generated SQL bindings and Go formatting, runs `go vet`
and enables the race detector during tests. After changing an
[OpenAPI or SQL contract](contracts.md), run `devenv tasks run proj:generate`
before checking the code.

## Run Webshot locally

```sh
devenv tasks run proj:devUp
```

This builds the images, starts a single-node Kubernetes cluster in a VM
and deploys Webshot. The VM requires hardware virtualization. Open the
public URL printed by the task to capture and replay a page. Use the
Grafana URL to [investigate a capture](observability.md).

## Test or measure a change

```sh
devenv tasks run proj:devTest
```

The suite runs unit, database and browser tests against the current
checkout and deployment. Rerun `proj:devUp` after changing an image.
The tests temporarily stop the local port forwards and restore them
afterward.

To measure throughput and resource use, run
`devenv tasks run proj:devBenchmark`. It runs `proj:devUp` first and
stores real captures. Keep other capture traffic off the VM during a run.

## Stop the VM

```sh
devenv tasks run proj:devVMStop
```

This stops the forwards and the VM. The next `proj:devUp` reuses the disk,
including the cluster data and registry.
