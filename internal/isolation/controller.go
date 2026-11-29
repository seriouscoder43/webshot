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

	"github.com/seriouscoder43/webshot/internal/capture"
	"github.com/seriouscoder43/webshot/internal/config"
)

const eligibility = "webshot.io/capture-isolation"

type node struct {
	Metadata struct {
		Name            string            `json:"name"`
		UID             string            `json:"uid"`
		ResourceVersion string            `json:"resourceVersion"`
		Labels          map[string]string `json:"labels"`
	} `json:"metadata"`
	Status struct {
		NodeInfo struct {
			BootID       string `json:"bootID"`
			Architecture string `json:"architecture"`
			OS           string `json:"operatingSystem"`
		} `json:"nodeInfo"`
		Conditions []condition `json:"conditions"`
		Addresses  []struct {
			Type    string `json:"type"`
			Address string `json:"address"`
		} `json:"addresses"`
	} `json:"status"`
}

type condition struct {
	Type   string `json:"type"`
	Status string `json:"status"`
}

func ready(conditions []condition) bool {
	return slices.ContainsFunc(conditions, func(c condition) bool {
		return c.Type == "Ready" && c.Status == "True"
	})
}

func (n node) designated() bool {
	return n.Metadata.Labels["webshot.io/capture-node"] == "true"
}

func (n node) supported() bool {
	arch := n.Status.NodeInfo.Architecture
	return n.Metadata.UID != "" && n.Status.NodeInfo.BootID != "" &&
		n.Status.NodeInfo.OS == "linux" && n.Metadata.Labels["kubernetes.io/os"] == "linux" &&
		n.Metadata.Labels["kubernetes.io/arch"] == arch && (arch == "amd64" || arch == "arm64")
}

// identity scopes a probe result to this Kubernetes node and its current boot
// and architecture. A replacement or reboot requires verification again.
func (n node) identity() string {
	return n.Metadata.UID + "/" + n.Status.NodeInfo.BootID + "/" + n.Status.NodeInfo.Architecture
}

func (c client) nodes(ctx context.Context) ([]node, error) {
	var list struct {
		Items []node `json:"items"`
	}
	if err := c.request(ctx, "GET", "/api/v1/nodes", nil, &list); err != nil {
		return nil, err
	}
	return list.Items, nil
}

// label requires the observed UID and resource version so an observation
// cannot update a replacement node or overwrite a newer revision.
func (c client) label(ctx context.Context, n node, generation any) error {
	return c.request(
		ctx,
		"PATCH",
		"/api/v1/nodes/"+n.Metadata.Name,
		map[string]any{"metadata": map[string]any{
			"uid":             n.Metadata.UID,
			"resourceVersion": n.Metadata.ResourceVersion,
			"labels":          map[string]any{eligibility: generation},
		}},
		nil,
	)
}

// prepared identifies nodes with a ready profile installer at the expected
// image and profile revision. Those nodes are candidates for live probes.
func (c client) prepared(ctx context.Context, s Config) (map[string]bool, error) {
	var list struct {
		Items []struct {
			Metadata struct {
				Annotations       map[string]string `json:"annotations"`
				DeletionTimestamp *time.Time        `json:"deletionTimestamp"`
				OwnerReferences   []struct {
					Kind string `json:"kind"`
					Name string `json:"name"`
				} `json:"ownerReferences"`
			} `json:"metadata"`
			Spec struct {
				NodeName   string `json:"nodeName"`
				Containers []struct {
					Image string `json:"image"`
				} `json:"containers"`
			} `json:"spec"`
			Status struct {
				Conditions []condition `json:"conditions"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := c.request(ctx, "GET", "/api/v1/namespaces/webshot-node-preparation/pods?labelSelector=program%3Dprepare-node", nil, &list); err != nil {
		return nil, err
	}
	result := map[string]bool{}
	for _, p := range list.Items {
		owned := slices.ContainsFunc(p.Metadata.OwnerReferences, func(o struct {
			Kind string `json:"kind"`
			Name string `json:"name"`
		}) bool {
			return o.Kind == "DaemonSet" && o.Name == "webshot-profile"
		})
		if owned && p.Metadata.DeletionTimestamp == nil && ready(p.Status.Conditions) &&
			p.Metadata.Annotations["webshot.io/seccomp-profile"] == s.SeccompProfile &&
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
	h, err := capture.HTTPClient("/kube/ca.crt")
	if err != nil {
		return s, client{}, err
	}
	h.Timeout = 10 * time.Second
	return s, client{http: h, api: "https://kubernetes.default.svc", tokenFile: "/kube/token"}, nil
}

type verified struct {
	identity string
	at       time.Time
}

type outcome struct {
	node node
	err  error
}

type controller struct {
	client   client
	settings Config
	passed   map[string]verified
	started  bool
	initial  bool
	busy     *node
	cancel   context.CancelFunc
	results  chan outcome
	retryAt  time.Time
	lastNode string
}

// step observes all nodes even while the single probe worker is waiting on termination.
func (v *controller) step(ctx context.Context) (bool, error) {
	nodes, err := v.client.nodes(ctx)
	if err != nil {
		return false, err
	}
	if !v.started {
		// Eligibility persists in Kubernetes but probe results live in this
		// process. Revoke the old labels before starting verification again.
		for _, n := range nodes {
			if n.Metadata.Labels[eligibility] != "" {
				if err := v.client.label(ctx, n, nil); err != nil {
					return false, err
				}
			}
		}
		v.started = true
		return false, nil
	}
	slices.SortFunc(nodes, func(a, b node) int {
		return strings.Compare(a.Metadata.Name, b.Metadata.Name)
	})
	installed, installErr := v.client.prepared(ctx, v.settings)
	var candidate *node
	allPassed := true
	count := 0
	seen := map[string]bool{}
	for _, n := range nodes {
		seen[n.Metadata.Name] = true
		if n.designated() {
			count++
		}
		usable := n.designated() && n.supported() && ready(n.Status.Conditions) && installed[n.Metadata.Name]
		p, ok := v.passed[n.Metadata.Name]
		valid := usable && ok && p.identity == n.identity() && time.Since(p.at) < 10*time.Minute
		if !valid {
			// Drop the cached pass on loss of readiness or preparation so
			// regaining readiness requires a fresh probe.
			delete(v.passed, n.Metadata.Name)
			if n.Metadata.Labels[eligibility] != "" {
				if err := v.client.label(ctx, n, nil); err != nil {
					return false, err
				}
			}
			if v.busy != nil && v.busy.Metadata.Name == n.Metadata.Name && (!usable || v.busy.identity() != n.identity()) {
				v.cancel()
			}
			if n.designated() {
				allPassed = false
			}
			if usable && (candidate == nil || (candidate.Metadata.Name <= v.lastNode && n.Metadata.Name > v.lastNode)) {
				copy := n
				candidate = &copy
			}
		} else if !v.initial && n.Metadata.Labels[eligibility] != v.settings.Generation {
			if err := v.client.label(ctx, n, v.settings.Generation); err != nil {
				return false, err
			}
		}
	}
	for name := range v.passed {
		if !seen[name] {
			delete(v.passed, name)
		}
	}
	if v.busy != nil && !seen[v.busy.Metadata.Name] {
		v.cancel()
	}
	if allPassed && count > 0 && v.initial {
		// Wait for every designated node before granting initial eligibility.
		// Later renewals can proceed independently for each node.
		for _, n := range nodes {
			if n.designated() {
				if err := v.client.label(ctx, n, v.settings.Generation); err != nil {
					return false, err
				}
			}
		}
		v.initial = false
	}
	if candidate != nil && v.busy == nil && !time.Now().Before(v.retryAt) {
		n := *candidate
		work, cancel := context.WithTimeout(ctx, 2*time.Minute)
		v.busy, v.cancel = &n, cancel
		v.lastNode = n.Metadata.Name
		go func() {
			err := v.client.verify(work, v.settings, n)
			cancel()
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
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		ok, err := v.step(ctx)
		healthy.Store(ok)
		if err != nil {
			slog.Error("node verification reconciliation failed", "error", err)
		}
		select {
		case <-ctx.Done():
			if v.cancel != nil {
				v.cancel()
			}
			return nil
		case err := <-errors:
			return err
		case result := <-v.results:
			v.busy = nil
			if result.err != nil {
				v.retryAt = time.Now().Add(15 * time.Second)
				slog.Error("node isolation verification failed", "node", result.node.Metadata.Name, "error", result.err)
			} else {
				v.passed[result.node.Metadata.Name] = verified{result.node.identity(), time.Now()}
				slog.Info("node isolation verified", "node", result.node.Metadata.Name, "generation", s.Generation)
			}
		case <-ticker.C:
		}
	}
}

// Wait polls the current generation and installer readiness for every
// designated node. The caller's context bounds the read-only rollout gate.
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
			if n.designated() {
				count++
				valid = valid && n.supported() && ready(n.Status.Conditions) && installed[n.Metadata.Name] && n.Metadata.Labels[eligibility] == s.Generation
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
func (c client) verify(ctx context.Context, s Config, n node) error {
	var cfg struct {
		Kubelet struct {
			PIDs int64 `json:"podPidsLimit"`
		} `json:"kubeletconfig"`
	}
	if err := c.request(ctx, "GET", "/api/v1/nodes/"+n.Metadata.Name+"/proxy/configz", nil, &cfg); err != nil {
		return err
	}
	if cfg.Kubelet.PIDs <= 0 || cfg.Kubelet.PIDs > 256 {
		return fmt.Errorf("node %s requires podPidsLimit in 1..256", n.Metadata.Name)
	}
	proxy, err := resolve(ctx, "egressd.webshot.svc:8080")
	if err != nil {
		return err
	}
	protocol, err := resolve(ctx, "webshotd.webshot.svc:8443")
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
		if a.Type == "InternalIP" {
			args = append(args, "--deny-tcp", net.JoinHostPort(a.Address, "10250"))
		}
	}
	if err := c.probe(ctx, s, n, args, false); err != nil {
		return err
	}
	return c.probe(ctx, s, n, []string{"--probe", "--hold-probe"}, true)
}
