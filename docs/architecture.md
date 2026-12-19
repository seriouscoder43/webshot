# How Webshot captures a page

`webshotd` serves the public and admin APIs. It queues capture jobs in PostgreSQL
and creates a Kubernetes Pod for each capture attempt. Inside the capture Pod,
`captured` runs Chromium and sends the collected responses to `webshotd`.
Chromium reaches websites through `egressd`, which checks destinations and
limits traffic. `webshotd` builds the WACZ archive and saves the capture.

## Requests and network access

| Kubernetes Service | [Port name](../deploy/charts/foundation/templates/services.yaml) | Purpose |
| --- | --- | --- |
| `webshotd` | `public` | Public API, search and replay |
| `webshotd` | `admin` | Admin API, metrics and readiness |
| `webshotd` | `capture` | Capture protocol for assignments, policy checks and attempt results |
| `egressd` | `proxy` | Outbound HTTP and HTTPS proxy for Chromium |

In production the operator's public Gateway terminates TLS, limits incoming
requests and routes only to the public port on `webshotd`. PostgreSQL and S3
are external. Replay clients download WACZ files directly from S3.

Development and production use the same capture isolation. Assume an attacker
controls the entire `captured` container. Cilium lets capture Pods reach only
the capture protocol and `egressd`. They have no direct access to PostgreSQL,
S3, the Kubernetes API, nodes, metadata endpoints, DNS, other Pods or the
Internet. `webshotd` resolves the two Service names and supplies IP addresses.

The only credential in a capture Pod is a random attempt token. `captured`
uses it for the capture protocol and for proxy authentication. Its immutable
Secret also contains the CA certificates for verifying `webshotd` (`ca.crt`)
and trusting HTTPS inspection by `egressd` (`egress-ca.crt`). Private CA keys
stay outside the Pod. cert-manager manages internal TLS. Each certificate and
key pair is read from one projected Secret revision so renewal cannot mix
revisions. Invalid replacements cause TLS operations to fail.

`egressd` resolves destination names, checks addresses, verifies upstream TLS
and enforces domain and path rules inside HTTPS requests independently of
Chromium's events. It rejects unsupported tunnels and protocol upgrades. The
`egressd-cluster-destinations` Cilium policy also blocks HTTP and HTTPS to
nodes and cluster endpoints, including those with public addresses.

## From capture job to stored capture

1. Submit a job. `POST /v1/capture` returns the latest job for the normalized
   link if it falls within the per-link rate limit, even if it failed. Otherwise
   `webshotd` queues a new `pending` job in `crawl_job` if there is room.
   [`CreateJob`](../internal/store/store.go) counts jobs with unscheduled Pods
   toward the queue limit.
2. Schedule an attempt. `webshotd` creates a `capture_attempt` row for the
   oldest pending job without one. It stores the token, records that it is
   requesting a Pod and saves the Pod UID when Kubernetes returns it. The job
   stays `pending` while Kubernetes waits for CPU, memory and scratch space on
   an eligible node.
3. Start the attempt. Once Kubernetes reports the node and Pod start time,
   `webshotd` records the attempt deadline and marks the job `running` in one
   transaction. It then creates the Secret that the container needs to start.
   The Pod can still be `Pending` when the job becomes `running`.
4. Collect responses. `captured` requests an assignment from `webshotd` and
   starts Chromium with the HTTPS URL. If navigation fails without a usable
   response and policy allows HTTP, it can start a second browser run over
   HTTP. Both runs and result submission share the attempt deadline.
5. Process the attempt result. `webshotd` stores the responses or failure
   in PostgreSQL and revokes the token in one update. For a successful browser
   run, `webshotd` validates the responses, builds the WACZ and computes a
   content hash. A match on normalized link and content hash reuses an existing
   capture. For new content, `webshotd` uploads `<capture UUID>.wacz` to S3,
   rechecks policy and commits the metadata to PostgreSQL.
6. Finish the job. Poll `/v1/capture/jobs/{uuid}` with the job UUID.
   A `succeeded` job returns the stored capture UUID in `result.uuid`. Use
   that UUID for replay. A `failed` job returns an error. Pod cleanup can
   continue after either status appears.

PostgreSQL advisory locks let one `webshotd` replica at a time schedule or
finish an attempt. The browser runs without holding a lock. If the replica
loses its PostgreSQL session, another replica can resume from the saved
attempt and use the same S3 key.

## Limits and failures

The [shared Helm values](../deploy/values/common.yaml) and
[production overrides](../deploy/values/prod.yaml) define capture Pod resources
and timeouts. Each browser run has a `capture.timeoutSeconds` limit. The attempt
deadline is the Pod start time plus `capture.timeoutSeconds` and
`capture.overheadSeconds`. `webshotd` gives result processing, including archive
creation and upload, a separate timeout of the same combined duration.

The capture size limit applies to each encoded response, all decoded bodies
together, decoded bodies plus headers during validation, and the final WACZ.
The traffic limit counts request bodies, plain HTTP response bodies and TLS
writes including framing. On first use, the proxy binds the attempt token to
the current `egressd` instance ID. A restarted `egressd` has a new ID and
rejects tokens bound to its predecessor. It records traffic in PostgreSQL
before forwarding bytes so reconnecting cannot reset the counter.

During collection, `egressd` calculates the traffic limit from `capture.sizeMiB`
and `capture.networkRatio`. It blocks traffic that would exceed that limit.
`webshotd` checks the ratio against the actual WACZ size after compression.
Kubernetes reports memory exhaustion as `OOMKilled`. Public errors use
predefined messages, HTTP status codes or known Chromium network errors.
Raw diagnostics can contain URLs, paths or page content and stay in logs.

## Pod termination and cleanup

Expiry, cancellation or a submitted result ends access. `webshotd` asks
Kubernetes to stop the Pod. A job failure, a health check or a missing Pod
alone cannot prove that the processes stopped.

A Pod finalizer preserves termination evidence. `webshotd` checks the terminal
Pod phase, container IDs and finish times. A synthetic unknown container
status cannot confirm termination. If the attempt was revoked before it
received a deadline, the container could never have received its Secret.
`webshotd` records confirmation before removing the finalizer. It deletes
the Secret and releases the reservation by clearing `reserved` and discarding
the saved attempt result.

An uncertain Pod creation or a missing Pod on an unreachable node can leave
an attempt reserved. Confirm termination or fence the node before manually
releasing the reservation. The [admin metrics](observability.md#capture-metrics) report
pending jobs, reserved attempts and unconfirmed terminations from PostgreSQL.

## Capture isolation

The `captured` container runs as a non-root user with all Linux capabilities dropped,
privilege escalation disabled, a read-only root, limited scratch memory and
a mandatory seccomp profile. The profile blocks creating or joining namespaces,
ptrace, BPF, perf, keyrings, mounts, io_uring and other privileged operations.
`clone3` returns ENOSYS so ordinary process creation uses filtered `clone`.
Before starting Chromium, `captured` reads `/proc/net/if_inet6` and waits
within the startup timeout for tentative Pod addresses to finish initialization.
This prevents address changes from interrupting resource loads. Kubernetes
manages cgroups and process termination. Isolation depends on the kernel,
kubelet, container runtime and network enforcement.

## Node verification and deployment

Helmfile orders the `foundation`, `initialization` and `daemon` releases.
Helm renders YAML configuration from shared values. `webshotd` and `egressd`
read the mounted files and check their [database schema versions](contracts.md)
before serving requests. The [migration Job](../deploy/charts/initialization/templates/migrate.yaml)
sets its deadline with `activeDeadlineSeconds`.

The verification generation is a hash of the Helm values and the seccomp,
network, RBAC and quota files. Before migration and rollout, `foundation`
installs the Pod admission rule that requires the current generation in each
capture Pod's node selector. The scheduler can then place a capture Pod only
on a node with the matching label.

- Designated. The operator labels capture nodes `webshot.io/capture-node=true`.
  Linux amd64 and arm64 nodes can share a cluster.
- Prepared. The `webshot-profile` DaemonSet runs `prepare-node` as root
  without a Kubernetes token. It mounts only the Webshot seccomp directory
  from the host and installs the profile atomically under its own digest.
- Verified. The `isolation-verifier` Deployment runs `verify-isolation`
  in controller mode with the `isolation-verifier` ServiceAccount. It checks
  each node with credential-free `captured --probe` Pods. A probe waits for
  resources on its target node and counts against the
  [probe quota](../deploy/charts/foundation/templates/quota.yaml) until
  the verifier confirms termination and removes the finalizer.
- Eligible. The verifier labels nodes `webshot.io/capture-isolation=<generation>`
  after all designated nodes pass on startup. It checks new nodes individually
  and removes eligibility on reboot, readiness loss, profile installation
  failure or expiry of the [verification period](../internal/isolation/controller.go).

The `webshot-verify-<generation>-<revision>` Job runs `verify-isolation` in
wait mode with the read-only `verification-gate` ServiceAccount. Deployment
waits for the verifier to report success.
