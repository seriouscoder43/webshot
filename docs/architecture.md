# Kubernetes architecture

`webshotd` owns the public/admin APIs, PostgreSQL job queue, Kubernetes capture
controller, archive creation and S3 persistence. `captured` runs one capture per
pod. `egressd` independently enforces network destinations and traffic budgets,
including domain/path policies inside inspected HTTPS requests.

Treat the entire captured container as compromised. Its only credentials are a
random capability for its current attempt. It cannot reach PostgreSQL, S3, the
Kubernetes API, nodes, metadata endpoints, DNS, other workers or the Internet
directly. Cilium permits only the job protocol and egress proxy ports. The trusted
proxy resolves destination names, validates addresses, validates upstream TLS,
and applies policy independently of CDP events. Gateway network policy also
blocks HTTP(S) to cluster and node identities, including public cluster addresses. Its private signing CA never
enters a capture pod. Unsupported tunnels and protocol upgrades fail closed.

The capture image runs non-root with no capabilities, no privilege escalation,
a read-only root, bounded scratch memory, CPU/RAM limits and a mandatory custom
seccomp profile. The profile prohibits creating or joining namespaces and blocks
ptrace, BPF, perf, keyrings, mount operations, io_uring and other privileged APIs.
`clone3` returns ENOSYS; normal process creation uses filtered clone. Current
capture support is Linux amd64 and arm64, including mixed node pools. Browser startup reads `/proc/net/if_inet6`
and waits for tentative pod addresses to finish initialization within the existing
startup deadline, preventing startup network changes from aborting resource loads.
Kubernetes owns cgroups and process-tree
termination. There is no daemon-level cgroup management, bwrap or systemd.

Each attempt persists its capability, creation intent, pod UID, deadline and
result. PostgreSQL coordinates staging across webshotd replicas. A staged job
stays pending while its pod waits for placement. Once the kubelet acknowledges
the pod, webshotd records its deadline from the pod start time and supplies the
required Secret. Scheduling and result collection take advisory locks on the
attempt while the browser runs independently. Gateway
generation binding prevents a restarted gateway from adopting an old capability.
Byte accounting is persisted before forwarding data and survives reconnects.

Failed jobs expose bounded capture reasons, including timeouts, RAM, archive and
traffic limits, browser failures and policy blocks. Worker diagnostics remain
untrusted: public messages use approved reasons, HTTP status codes and known
Chromium network errors, excluding arbitrary URLs, paths and page content. Raw
diagnostics stay in logs. The gateway persists a traffic-limit result while
revoking access; Kubernetes reports RAM exhaustion through `OOMKilled`. Reporting
a failure never substitutes for the termination evidence needed to retire a worker.

A deadline, cancellation or result revokes access. Kubernetes kills the pod;
no health check is treated as compromise detection. A pod finalizer retains
termination evidence until the controller observes stopped containers with a
runtime container identity and completion timestamp. Synthetic unknown-runtime
states never count as confirmation. A missing pod on an unreachable node or an
ambiguous pod creation keeps the attempt visible until cleanup. Operators must
confirm termination or fence the node before manually resolving that reservation.
Kernel, kubelet, container runtime and network enforcement are trusted.

Each capture defaults to one CPU, one GiB RAM, 30 seconds of crawl time and 45
seconds of overhead. Kubernetes schedules pods as CPU, memory and scratch space
become available on verified nodes. The queue holds up to 200 pending jobs,
including those with unscheduled pods. The capture deadline bounds worker
execution and result submission. Archive publication takes a separate bounded
turn in webshotd after it accepts a result.

Development and production use the same capture isolation. Production uses
external PostgreSQL and S3, with an operator-owned gateway for TLS and public rate
limits. No component proxies S3 downloads. API/admin/protocol listeners remain
separate. Config is YAML rendered by Helm and mounted files; no daemon environment settings
are introduced.

The private metrics listener exports `capture_queue_pending`,
`capture_reservations` and `capture_termination_unconfirmed` directly from durable
state. An unresolved termination remains visible until worker cleanup.

Helmfile orders foundation, initialization and daemon releases. Shared Helm
values are the source of per-pod capture and probe limits.
The continuous verifier has its own trusted coordinator account; worker probes
have no credentials and a separate one-Pod namespace budget. A read-only Job gates
deployment on verification. A security/image generation binds both node eligibility
and the admission rule, preventing older verification from authorizing a changed
stack. The foundation publishes this rule before initialization and daemon rollout.

Only nodes labelled `webshot.io/capture-node=true` are candidates. A separate
trusted DaemonSet installs the shared amd64/arm64 seccomp profile atomically under
its content hash, with root access restricted to the Webshot seccomp directory and
no Kubernetes token. Installation readiness never grants eligibility. The verifier
checks each node before admission, revokes eligibility on reboot or readiness loss,
and renews checks every ten minutes. The scheduler fits each probe on its target
node as running captures finish. Unconfirmed probes retain their finalizer and
quota reservation across verifier restarts.

cert-manager manages internal TLS. The controller resolves Service DNS and places
public trust snapshots in an immutable per-attempt Secret. The worker dials literal
addresses and retains no DNS access. Certificate/key reads resolve a single
projected Secret revision, allowing renewal without mismatched pairs or stale
fallbacks. Database initialization is a bounded Job; daemons reject incompatible
schema contracts before serving work.
