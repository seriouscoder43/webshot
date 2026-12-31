# How a page is captured

The public and admin APIs are served by `webshotd`. Capture jobs are queued
in PostgreSQL, and a Kubernetes Pod is created for each attempt. Inside the
Pod, Chromium is launched by `captured`. Browser requests are routed through
`egressd` for destination checks and traffic limits. The collected responses
are sent to `webshotd`, where the archive is built and saved.

## Requests and network access

| Kubernetes Service | Port name | Purpose |
| --- | --- | --- |
| `webshotd` | `public` | Public API, search and replay |
| `webshotd` | `admin` | Admin API, metrics and readiness |
| `webshotd` | `capture` | API for captured |
| `egressd` | `proxy` | Outbound HTTP and HTTPS proxy for Chromium |

In production the operator's public Gateway terminates TLS, limits incoming
requests and routes only to the public port on `webshotd`. PostgreSQL and S3
are external. Replay clients download archives directly from S3.

Assume an attacker controls the entire `captured` container. Policy lets
capture Pods reach only the capture protocol and `egressd`. They have no direct
access to PostgreSQL, S3, the Kubernetes API, nodes, metadata endpoints, DNS,
other Pods or the Internet.

Capture Pods use the `webshot-capture-ipv4` RuntimeClass. Cilium configures
the Pod network and the CNI tuning plugin disables IPv6 on its network
interface before Chromium starts. This prevents a link-local address
change during navigation from interrupting requests. Isolation probes
verify the setting on each node. The dev replay probe uses the same runtime.

The only credential in a capture Pod is a random attempt token. It is
used for both the capture protocol and proxy authentication.

The Pod's immutable Secret contains the token and the public `egress-ca.crt`
certificate. Chromium trusts this CA for HTTPS inspection. The signing key
is mounted only in `egressd`.

In `egressd`, destination names are resolved, addresses are checked and
upstream TLS is verified. Domain and path rules are enforced even inside
HTTPS requests. HTTP and HTTPS traffic to nodes and cluster endpoints,
including those with public addresses, is also blocked by the
`egressd-cluster-destinations` policy.

## From capture job to stored capture

1. Submit a job. For `POST /v1/capture`, the latest job for the link is
   returned within the per-link rate limit window, even if it failed.
   Outside that window, a new `pending` job and its deadline are recorded
   in `crawl_job` if there is room. Jobs with unscheduled Pods count toward
   the queue limit.
2. Schedule attempts. When there is room to request Pods, `webshotd` reserves
   pending jobs without attempts, oldest first. Each `capture_attempt` is assigned a
   fresh UUID and token. The Pod and Secret are named `capture-<attempt UUID>`.
   The Pod request and the UID returned by Kubernetes are saved by `webshotd`.
   The job stays `pending` while Kubernetes waits for resources on an eligible node.
3. Start the attempt. Once Kubernetes reports the node and Pod start time,
   the attempt deadline is recorded and the job is marked `running` in one
   transaction. The Secret needed to start the container is then created.
   The Pod can still be `Pending` when the job becomes `running`.
4. Collect responses. An assignment is requested from `webshotd`. In the
   capture Pod, Chromium is started with the HTTPS URL. If navigation
   fails without a usable response and policy allows HTTP, a second browser
   run can be started over HTTP. Both runs and result submission share the
   attempt deadline.
5. Process the attempt result. The result is stored in PostgreSQL and
   the token is revoked in one update. After a successful
   run, the responses are validated, the archive is built and a content hash
   is computed in `webshotd`. An existing capture is reused if both the link
   and hash match. For new content, `<capture UUID>.wacz` is uploaded to S3
   and policy is rechecked before the metadata is committed to PostgreSQL.
6. Finish the job. Poll `/v1/capture/jobs/{uuid}` with the job UUID.
   For a `succeeded` job, the stored capture UUID is returned in `result.uuid`.
   Use that UUID for replay. For a `failed` job, an error is returned.
   Pod cleanup can continue after either status appears.

With PostgreSQL advisory locks, an attempt can be scheduled or finished
by only one `webshotd` replica at a time. If the PostgreSQL session is lost,
the saved attempt can be resumed on another replica with the same S3 key.

## When collection ends

After the main document loads, `captured` scrolls from the top through the
document height measured at load. It advances one viewport at a time, giving
Chromium two animation frames at each position to trigger lazy resources.
Content appended below the original bottom does not extend the scroll.

Chromium loads native lazy images already in the document, including
those in collapsed sections. For responsive images, it requests the size
selected for the capture viewport. The archived HTML keeps its original
image URLs.

On replay, Webshot’s [patched service worker](workflows.md#replaywebpage)
reads successful image responses from the WACZ index. Before Chromium
parses the HTML, the worker selects the saved `src` or the first saved
candidate from `picture` and `srcset`. It also rewrites responsive image
preloads. Wombat uses the same lookup when page scripts set image sources.
The selected image displays at 1× density. When no candidate was saved,
ordinary replay handling applies. These changes leave the WACZ intact.

Collection needs the main response, the completed scroll and 500 ms of
quiet after outstanding requests finish, including requests from iframes
and dedicated workers. New elements and changes to resource links in the
main document restart the quiet interval. Pings, WebSockets and event
streams do not hold it open. Event streams pass through without buffering
their unbounded bodies.

For fetches and XHRs without a request body, the collector waits for the
first response to a given method and URL in each target. It records
completed repeats but treats them as background polling.

This is a heuristic. Scripts can start more work after collection ends.
The browser run deadline still applies while waiting for the page.

## Limits and failures

The shared Helm values and production overrides set the capture limits.
`capture.timeoutSeconds` limits each browser run. At submission PostgreSQL
adds `capture.timeoutSeconds` and `capture.overheadSeconds` to the job creation
time. The queue, Pod startup, browser runs, result submission, archive creation,
upload and metadata write share this deadline. Restarts and retries keep
the original deadline.

Only one pending job across all `webshotd` replicas can have a Pod reserved.
Under the PostgreSQL queue lock, a replica checks for an existing reservation
and reserves the oldest pending job. It releases the lock before contacting
Kubernetes. Once the job starts or finishes, the next job can get a Pod.
This keeps waiting jobs in queue order while Kubernetes determines how many
browsers can run at once.

A replica pauses new Pod requests while an upload is waiting for a slot on
that replica or at least ten saved results remain unfinished across replicas.
Each dispatch pass checks again. Pods already requested continue through
startup, capture and cleanup, so more than ten results can accumulate.
Waiting jobs keep their original deadlines.

Each `webshotd` replica serves one request at a time per authorized capture
attempt. A concurrent request for the same attempt gets HTTP 429, or HTTP
409 for a duplicate result submission. Assignment and policy requests from
other attempts can proceed while uploads wait.

A queued upload holds its attempt's request slot.
The replica checks the token again after waiting. The final database write
checks the deadline and revokes the token atomically across replicas.

Each dispatch pass expires overdue pending jobs in PostgreSQL before contacting
Kubernetes. The attempt token expires at the earlier of the job deadline and
the Pod's runtime limit measured from kubelet start. An expired job reports
`capture timed out`. Checking an uncertain metadata commit and recording
the final status have separate bounded waits, so a client can see the outcome
after the deadline.

The capture size limit applies to each encoded response, all decoded bodies
together, decoded bodies plus headers during validation, and the final archive.
The traffic limit counts request bodies, plain HTTP response bodies and TLS
writes including framing. On first use, the attempt token is bound to the
current `egressd` instance ID. After a restart, a new ID is assigned and
tokens bound to the previous instance are rejected. Traffic is recorded in
PostgreSQL before bytes are forwarded so reconnecting cannot reset the counter.

During collection, the traffic limit is calculated in `egressd` from
`capture.sizeMiB` and `capture.networkRatio`. Traffic above that limit is
blocked. After compression, the ratio is checked against the actual archive 
size in `webshotd`.
Kubernetes reports memory exhaustion as `OOMKilled`. Public errors use
predefined messages, HTTP status codes or known Chromium network errors.
Raw diagnostics can contain URLs, paths or page content and stay in logs.

## Pod termination and cleanup

On expiry, cancellation or result submission, access is revoked and a Pod
termination request is sent to Kubernetes. A job failure, a health check or
a missing Pod alone cannot prove that the processes stopped.

A Pod finalizer preserves termination evidence. The terminal Pod phase,
container IDs and finish times are checked by `webshotd`. A synthetic unknown
container status cannot confirm termination. If the attempt was revoked before it
received an attempt deadline, the container could never have received its Secret.
Confirmation is recorded before the finalizer is removed. The Secret is
then deleted and the reservation is released by clearing `reserved` and
discarding the saved attempt result.

An uncertain Pod creation or a missing Pod on an unreachable node can leave
an attempt reserved. Confirm termination or fence the node before manually
releasing the reservation. The [admin metrics](observability.md#capture-metrics) report
pending jobs, reserved attempts and unconfirmed terminations from PostgreSQL.

## Capture isolation

The `captured` container runs as a non-root user with all Linux capabilities dropped,
privilege escalation disabled, a read-only root, limited scratch memory and
a mandatory seccomp profile. The profile blocks creating or joining namespaces,
ptrace, BPF, perf, keyrings, mounts, io_uring and other privileged operations.

## Node verification and deployment

Helmfile orders the `foundation`, `initialization` and `daemon` releases.
Helm renders YAML configuration from shared values. In `webshotd` and
`egressd`, the mounted files are read and [database schema versions](contracts.md)
are checked before requests are served. The migration Job sets its deadline with
`activeDeadlineSeconds`.

The verification generation hashes the `captured`, `prepare-node` and
`verify-isolation` images, capture runtime class, CPU, memory and scratch limits,
verification settings and the seccomp, network, RBAC and quota files.
Tracing and storage settings leave the generation unchanged.
Before migration and rollout, `foundation`
installs the Pod admission rule that requires the current generation in each
capture Pod's node selector. The scheduler can then place a capture Pod only
on a node with the matching label.

If a pending job's Pod has an obsolete generation or runtime limit,
its UID is checked, replacement intent is recorded and the token is revoked
under the job lock. After cleanup, the attempt is replaced without changing
the job's queue position or deadline. Interrupted cleanup can be resumed
by another replica. A running job keeps its Pod.

- Designated. The operator labels capture nodes `webshot.io/capture-node=true`.
- Prepared. The `webshot-profile` DaemonSet runs `prepare-node` as root
  without a Kubernetes token. It mounts only the Webshot seccomp directory
  from the host and installs the profile atomically under its own digest.
- Verified. The `isolation-verifier` Deployment runs `verify-isolation`
  in controller mode with the `isolation-verifier` ServiceAccount. It checks
  each node with two sequential, credential-free `captured --probe` Pods.
  The first checks isolation restrictions and the second checks forced
  termination. Only one probe Pod is allowed at a time. Kubernetes can
  briefly count a deleted Pod against `probe-budget`. If that quota blocks
  the next Pod, the verifier retries creating it for up to five seconds,
  without repeating the first check.
- Eligible. The verifier labels nodes `webshot.io/capture-isolation=<generation>`
  after all designated nodes pass on startup. It checks new nodes individually.
  Each pass lasts ten minutes. After eight minutes the verifier queues a
  renewal while the node stays eligible. A failed check, expired pass, reboot,
  readiness loss or profile installation failure revokes eligibility.

The `webshot-verify-<generation>-<revision>` Job runs `verify-isolation` in
wait mode with the read-only `verification-gate` ServiceAccount. Deployment
waits for the verifier to report success.
