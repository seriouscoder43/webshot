# Capture nodes

Production requires Linux amd64 or arm64 nodes, Cilium enforcement
including node traffic, Kubernetes ValidatingAdmissionPolicy support and
resource quotas. A cluster can mix both architectures. Set the kubelet's
`podPidsLimit` within the range `verify-isolation` checks in
`internal/isolation/controller.go`. See `kind.yaml` for an example.
The dev VM and CI nodes install the capture runtime automatically.

## Install the capture runtime

The `foundation` release creates the `webshot-capture-ipv4` RuntimeClass.
Install its handler on each capture node before rollout. The following
steps assume containerd configuration v3 and IPv4 Cilium networking.

1. Install the CNI tuning plugin alongside `cilium-cni`. If you maintain
   a sysctl allowlist, include `net.ipv6.conf.IFNAME.disable_ipv6`.
2. Install `capture.conflist` in `/etc/cni/webshot-capture-ipv4.d/`.
   Match the node's Cilium settings and allocate only IPv4 on the capture
   interface. Keep this chain separate from the default CNI configuration.
3. Import `capture.toml` in containerd and match the node's default runc
   options. Restart containerd during maintenance. Check `crictl info`
   for the handler and its separate CNI configuration directory.

Tuning disables IPv6 on `eth0` before Chromium starts and leaves loopback
alone. A link-local address change during navigation can interrupt browser
requests. Both `captured` and `captured --probe` use this runtime. In dev,
`replayprobe` also uses it.

## Check connectivity

Keep IPv4 Service addresses for `webshotd` and `egressd`. Capture Pods
can reach only the `capture` port on `webshotd` and the `proxy` port on
`egressd`. See `deploy/charts/foundation/templates/services.yaml` for
the port mappings. Both carry the attempt token over HTTP. Keep the
ports private and provide authenticated encryption between nodes whenever
traffic crosses an untrusted network.

For HTTPS inspection, cert-manager renews the `egressd-tls` CA while
retaining its key. Each capture Pod receives the public CA certificate.
Only `egressd` mounts the signing key. An invalid replacement fails
readiness. Use the maintenance procedure in `deploy/README.md` before
replacing the key or trust root.

`egressd` runs on the default runtime. Provide DNS resolution for A and
AAAA records and public IPv4 and IPv6 connectivity. Keep DNS and PostgreSQL
off the ports blocked by `egressd-cluster-destinations` in
`deploy/charts/foundation/templates/network.yaml`. The policy covers
cluster and node addresses, including public addresses.

After rollout, test allowed HTTPS hosts over both address families,
including one with only AAAA records. Check the archived page and its
resources on replay.

## Designate and verify nodes

Label each prepared node.

```sh
kubectl --context YOUR_CONTEXT label node YOUR_NODE webshot.io/capture-node=true
```

The `webshot-profile` DaemonSet runs `prepare-node` as root without
credentials or Linux capabilities. Allow its host mount and writes to
`/var/lib/kubelet/seccomp/webshot`. It installs the seccomp profile under
its digest and leaves older profiles in place.

The `isolation-verifier` Deployment runs `verify-isolation` with
`--mode controller`. Only the `isolation-verifier` ServiceAccount needs
permission to patch nodes, read the node proxy and manage probe Pods.
Restrict changes to the image, Deployment and ServiceAccount.

`verify-isolation` runs `captured --probe` on each node to check
restrictions and connectivity, then tests forced termination in a fresh
Pod. These Pods have no credentials. Each needs the same capacity as a
capture Pod. The `probe-budget` quota limits how many can run at once.

At startup, `verify-isolation` waits for all designated nodes to pass
before labeling any of them with `webshot.io/capture-isolation`. It checks
new nodes individually and starts renewal while the previous check is
still valid. A failed or expired check, reboot, loss of readiness or loss
of the profile revokes eligibility.

Admission and scheduling require the current verification generation.
Changes to the `captured`, `prepare-node` or `verify-isolation` images,
runtime, resource limits or isolation settings can change that generation.

The `webshot-verify-<generation>-<revision>` Job runs `verify-isolation`
with `--mode wait` and the read-only `verification-gate` ServiceAccount.
It waits for all designated nodes to pass.

For an ineligible node, read the logs of the `isolation-verifier`
Deployment in `webshot`. Check the node's `webshot-profile` Pod in
`webshot-node-preparation`.
Check available capacity and probe termination in `webshot-probe`.
Keep the admission rule and scheduling checks in place.
