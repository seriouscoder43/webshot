package isolation

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/seriouscoder43/webshot/internal/config"
	"github.com/seriouscoder43/webshot/internal/kube"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	verificationLifetime = 10 * time.Minute
	verificationTimeout  = 2 * time.Minute
	renewAfter           = verificationLifetime - verificationTimeout
)

func nodeReady(n *corev1.Node) bool {
	return slices.ContainsFunc(n.Status.Conditions, func(c corev1.NodeCondition) bool {
		return c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue
	})
}

func designated(n *corev1.Node) bool {
	return n.Labels[kube.CaptureNodeLabel] == "true"
}

func supported(n *corev1.Node) bool {
	arch := n.Status.NodeInfo.Architecture
	return n.UID != "" && n.Status.NodeInfo.BootID != "" &&
		n.Status.NodeInfo.OperatingSystem == "linux" && n.Labels[corev1.LabelOSStable] == "linux" &&
		n.Labels[corev1.LabelArchStable] == arch && (arch == "amd64" || arch == "arm64")
}

// nodeIdentity scopes a probe result to this Kubernetes node and its current boot
// and architecture. A replacement or reboot requires verification again.
func nodeIdentity(n *corev1.Node) string {
	return string(n.UID) + "/" + n.Status.NodeInfo.BootID + "/" + n.Status.NodeInfo.Architecture
}

func (c client) nodes(ctx context.Context) ([]*corev1.Node, error) {
	var list corev1.NodeList
	if err := c.request(ctx, "GET", "/api/v1/nodes", nil, &list); err != nil {
		return nil, err
	}
	nodes := make([]*corev1.Node, len(list.Items))
	for i := range list.Items {
		nodes[i] = &list.Items[i]
	}
	return nodes, nil
}

// label requires the observed UID and resource version so an observation
// cannot update a replacement node or overwrite a newer revision.
func (c client) label(ctx context.Context, n *corev1.Node, generation *string) error {
	var patch struct {
		Metadata struct {
			UID             types.UID          `json:"uid"`
			ResourceVersion string             `json:"resourceVersion"`
			Labels          map[string]*string `json:"labels"`
		} `json:"metadata"`
	}
	patch.Metadata.UID = n.UID
	patch.Metadata.ResourceVersion = n.ResourceVersion
	// A null label value removes only the eligibility label.
	patch.Metadata.Labels = map[string]*string{kube.IsolationLabel: generation}
	return c.request(ctx, "PATCH", "/api/v1/nodes/"+n.Name, patch, nil)
}

// prepared checks that each node's webshot-profile Pod is ready and uses
// the expected prepare-node image and seccomp profile.
func (c client) prepared(ctx context.Context, s Config) (map[string]bool, error) {
	var list corev1.PodList
	if err := c.request(ctx, "GET", "/api/v1/namespaces/webshot-node-preparation/pods?labelSelector=program%3Dprepare-node", nil, &list); err != nil {
		return nil, err
	}
	result := map[string]bool{}
	for i := range list.Items {
		p := &list.Items[i]
		owned := slices.ContainsFunc(p.OwnerReferences, func(o metav1.OwnerReference) bool {
			return o.Kind == "DaemonSet" && o.Name == "webshot-profile"
		})
		ready := slices.ContainsFunc(p.Status.Conditions, func(c corev1.PodCondition) bool {
			return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
		})
		if owned && p.DeletionTimestamp == nil && ready &&
			p.Annotations["webshot.io/seccomp-profile"] == s.SeccompProfile &&
			len(p.Spec.Containers) == 1 && p.Spec.Containers[0].Image == s.PrepareImage {
			result[p.Spec.NodeName] = true
		}
	}
	return result, nil
}

func load(path string) (Config, client, error) {
	var s Config
	if err := config.DecodeFile(path, &s); err != nil {
		return s, client{}, err
	}
	if s.ScratchMiB <= 0 ||
		!regexp.MustCompile(`^webshot/captured-[a-f0-9]{64}\.json$`).MatchString(s.SeccompProfile) ||
		!regexp.MustCompile(`^[a-f0-9]{40}$`).MatchString(s.Generation) || s.Image == "" || s.PrepareImage == "" {
		return s, client{}, fmt.Errorf("invalid verification configuration")
	}
	h, err := kube.HTTPClient("/kube/ca.crt", 10*time.Second)
	if err != nil {
		return s, client{}, err
	}
	return s, client{http: h, api: "https://kubernetes.default.svc", tokenFile: "/kube/token"}, nil
}

type verified struct {
	identity string
	at       time.Time
}

type outcome struct {
	node *corev1.Node
	err  error
}

type controller struct {
	client   client
	settings Config
	passed   map[string]verified
	started  bool
	initial  bool
	busy     *corev1.Node
	cancel   context.CancelFunc
	results  chan outcome
	retryAt  time.Time
	lastNode string
}

// Keep the worker occupied until it returns, but discard its result even
// if the node recovers before the controller receives it.
func (v *controller) cancelProbe() {
	if v.cancel != nil {
		v.cancel()
		v.cancel = nil
	}
}

func (v *controller) finish(result outcome) {
	v.busy = nil
	if v.cancel == nil {
		return
	}
	v.cancelProbe()
	name := result.node.Name
	if result.err != nil {
		// The next step runs immediately and removes the eligibility label.
		delete(v.passed, name)
		v.retryAt = time.Now().Add(15 * time.Second)
		slog.Error("node isolation verification failed", "node", name, "error", result.err)
		return
	}
	v.passed[name] = verified{nodeIdentity(result.node), time.Now()}
	slog.Info("node isolation verified", "node", name, "generation", v.settings.Generation)
}

// Wake for renewal and expiry even when they fall between regular checks.
func (v *controller) nextCheck() time.Duration {
	delay := 15 * time.Second
	for _, p := range v.passed {
		age := time.Since(p.at)
		switch {
		case age < renewAfter:
			delay = min(delay, renewAfter-age)
		case age < verificationLifetime:
			delay = min(delay, verificationLifetime-age)
		}
	}
	return delay
}

// step checks all nodes even while the probe goroutine waits for its Pod to stop.
func (v *controller) step(ctx context.Context) (bool, error) {
	nodes, err := v.client.nodes(ctx)
	if err != nil {
		return false, err
	}
	if !v.started {
		// Eligibility persists in Kubernetes but probe results live in this
		// process. Revoke the old labels before starting verification again.
		for _, n := range nodes {
			if n.Labels[kube.IsolationLabel] != "" {
				if err := v.client.label(ctx, n, nil); err != nil {
					return false, err
				}
			}
		}
		v.started = true
		return false, nil
	}
	slices.SortFunc(nodes, func(a, b *corev1.Node) int {
		return strings.Compare(a.Name, b.Name)
	})
	installed, installErr := v.client.prepared(ctx, v.settings)
	var candidate *corev1.Node
	allPassed := true
	count := 0
	seen := map[string]bool{}
	for _, n := range nodes {
		seen[n.Name] = true
		if designated(n) {
			count++
		}
		usable := designated(n) && supported(n) && nodeReady(n) && installed[n.Name]
		p, ok := v.passed[n.Name]
		age := time.Since(p.at)
		valid := usable && ok && p.identity == nodeIdentity(n) && age < verificationLifetime
		if !valid {
			// Drop the cached pass on loss of readiness or preparation so
			// regaining readiness requires a fresh probe.
			delete(v.passed, n.Name)
			if v.busy != nil && v.busy.Name == n.Name && (!usable || nodeIdentity(v.busy) != nodeIdentity(n)) {
				v.cancelProbe()
			}
			if n.Labels[kube.IsolationLabel] != "" {
				if err := v.client.label(ctx, n, nil); err != nil {
					return false, err
				}
			}
			if designated(n) {
				allPassed = false
			}
		} else if !v.initial && n.Labels[kube.IsolationLabel] != v.settings.Generation {
			if err := v.client.label(ctx, n, &v.settings.Generation); err != nil {
				return false, err
			}
		}
		// Share the round-robin queue with renewals. Starting a probe neither
		// invalidates the current pass nor extends its lifetime.
		if usable && (!valid || (!v.initial && age >= renewAfter)) {
			if candidate == nil || (candidate.Name <= v.lastNode && n.Name > v.lastNode) {
				candidate = n
			}
		}
	}
	for name := range v.passed {
		if !seen[name] {
			delete(v.passed, name)
		}
	}
	if v.busy != nil && !seen[v.busy.Name] {
		v.cancelProbe()
	}
	if allPassed && count > 0 && v.initial {
		// Wait for every designated node before granting initial eligibility.
		// Later renewals can proceed independently for each node.
		for _, n := range nodes {
			if designated(n) {
				if err := v.client.label(ctx, n, &v.settings.Generation); err != nil {
					return false, err
				}
			}
		}
		v.initial = false
	}
	if candidate != nil && v.busy == nil && !time.Now().Before(v.retryAt) {
		// Avoid retaining the whole NodeList while a probe is running.
		n := new(*candidate)
		work, cancel := context.WithTimeout(ctx, verificationTimeout)
		v.busy, v.cancel = n, cancel
		v.lastNode = n.Name
		go func() {
			err := v.client.verify(work, v.settings, n)
			v.results <- outcome{n, err}
		}()
	}
	return allPassed && count > 0 && installErr == nil, installErr
}

// Run continuously verifies capture nodes and reconciles their eligibility.
// Readiness requires every designated node to have valid verification.
func Run(ctx context.Context, path string) error {
	s, c, err := load(path)
	if err != nil {
		return err
	}
	v := controller{client: c, settings: s, passed: map[string]verified{}, initial: true, results: make(chan outcome, 1)}
	var healthy atomic.Bool
	server := &http.Server{
		Addr:              ":8080",
		ReadHeaderTimeout: 5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/ready" {
				http.NotFound(w, r)
				return
			}
			if !healthy.Load() {
				http.Error(w, "capture nodes await verification", http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusOK)
		}),
	}
	errors := make(chan error, 1)
	go func() {
		errors <- server.ListenAndServe()
	}()
	defer server.Close()
	defer v.cancelProbe()
	for {
		check := time.After(v.nextCheck())
		ok, err := v.step(ctx)
		healthy.Store(ok)
		if err != nil {
			slog.Error("node verification reconciliation failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case err := <-errors:
			return err
		case result := <-v.results:
			v.finish(result)
		case <-check:
		}
	}
}

// Wait checks the verification generation and webshot-profile Pod readiness
// on every designated node until all pass or the caller's context expires.
func Wait(ctx context.Context, path string) error {
	s, c, err := load(path)
	if err != nil {
		return err
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		nodes, err := c.nodes(ctx)
		if err != nil {
			return err
		}
		installed, err := c.prepared(ctx, s)
		if err != nil {
			return err
		}
		count, valid := 0, true
		for _, n := range nodes {
			if designated(n) {
				count++
				valid = valid && supported(n) && nodeReady(n) && installed[n.Name] && n.Labels[kube.IsolationLabel] == s.Generation
			}
		}
		if count > 0 && valid {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("capture nodes did not pass verification: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

// verify checks the kubelet's PID ceiling, then runs separate probes for
// isolation restrictions and forced deadline termination on the node.
func (c client) verify(ctx context.Context, s Config, n *corev1.Node) error {
	var cfg struct {
		Kubelet struct {
			PIDs int64 `json:"podPidsLimit"`
		} `json:"kubeletconfig"`
	}
	if err := c.request(ctx, "GET", "/api/v1/nodes/"+n.Name+"/proxy/configz", nil, &cfg); err != nil {
		return err
	}
	if cfg.Kubelet.PIDs <= 0 || cfg.Kubelet.PIDs > 256 {
		return fmt.Errorf("node %s requires podPidsLimit in 1..256", n.Name)
	}
	proxy, err := resolve(ctx, "egressd.webshot.svc:8080")
	if err != nil {
		return err
	}
	protocol, err := resolve(ctx, "webshotd.webshot.svc:8082")
	if err != nil {
		return err
	}
	dns, err := resolve(ctx, "kube-dns.kube-system.svc:53")
	if err != nil {
		return err
	}
	api, err := resolve(ctx, "kubernetes.default.svc:443")
	if err != nil {
		return err
	}
	for _, endpoint := range []string{proxy, protocol} {
		conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "tcp", endpoint)
		if err != nil {
			return err
		}
		conn.Close()
	}
	blocked := []string{api, dns, "1.1.1.1:443", "169.254.169.254:80", "[2606:4700:4700::1111]:443", "[fd00::1]:443"}
	for _, b := range s.Blocked {
		host, port, err := net.SplitHostPort(b)
		if err != nil {
			return err
		}
		ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err != nil || len(ips) == 0 {
			return fmt.Errorf("resolve denied endpoint %s: %v", b, err)
		}
		for _, ip := range ips {
			blocked = append(blocked, net.JoinHostPort(ip.String(), port))
		}
	}
	args := []string{"--probe", "--deny-dns", dns, "--allow-tcp", proxy, "--allow-tcp", protocol}
	for _, b := range blocked {
		args = append(args, "--deny-tcp", b)
	}
	for _, a := range n.Status.Addresses {
		if a.Type == corev1.NodeInternalIP {
			args = append(args, "--deny-tcp", net.JoinHostPort(a.Address, "10250"))
		}
	}
	if err := c.probe(ctx, s, n, args, false); err != nil {
		return err
	}
	return c.probe(ctx, s, n, []string{"--probe", "--hold-probe"}, true)
}
