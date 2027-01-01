// Package isolation verifies capture nodes by running probe Pods without credentials.
package isolation

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/seriouscoder43/webshot/internal/kube"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

type Config struct {
	Image          string   `yaml:"image"`
	Generation     string   `yaml:"generation"`
	ScratchMiB     int64    `yaml:"scratch_mib"`
	Blocked        []string `yaml:"blocked"`
	SeccompProfile string   `yaml:"seccomp_profile"`
	PrepareImage   string   `yaml:"prepare_image"`
}

type client struct {
	http      *http.Client
	api       string
	tokenFile string
}

func (c client) request(
	ctx context.Context,
	method, path string,
	body, out any,
) error {
	var data []byte
	var err error

	if body != nil {
		data, err = json.Marshal(body, json.OmitZeroStructFields(method == http.MethodPost))
		if err != nil {
			return err
		}
	}

	token, err := os.ReadFile(c.tokenFile)
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(
		ctx,
		method,
		c.api+path,
		bytes.NewReader(data),
	)
	if err != nil {
		return err
	}

	req.Header.Set(
		"Authorization",
		"Bearer "+strings.TrimSpace(string(token)),
	)
	req.Header.Set("Content-Type", "application/json")

	if method == http.MethodPatch {
		req.Header.Set("Content-Type", string(types.MergePatchType))
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}

	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		e := &httpError{status: resp.StatusCode, method: method, path: path}
		if resp.StatusCode == http.StatusForbidden && method == http.MethodPost && path == probePath {
			// Kubernetes uses Forbidden for both admission and authorization.
			// Only the Status message identifies the quota that was exceeded.
			var status metav1.Status
			if json.UnmarshalRead(io.LimitReader(resp.Body, 16<<10), &status) == nil {
				e.probeQuota = status.Reason == metav1.StatusReasonForbidden && strings.Contains(status.Message, "exceeded quota: probe-budget,")
			}
		}
		return e
	}

	if out != nil {
		return json.UnmarshalRead(io.LimitReader(resp.Body, 4<<20), out)
	}

	return nil
}

func resolve(ctx context.Context, endpoint string) (string, error) {
	host, port, err := net.SplitHostPort(endpoint)
	if err != nil {
		return "", err
	}

	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip4", host)
	if err != nil {
		return "", err
	}

	if len(ips) != 1 {
		return "", fmt.Errorf("one IPv4 Service address required: %s", host)
	}

	return net.JoinHostPort(ips[0].String(), port), nil
}

// probe requests the same resources as a capture Pod on the designated node.
// The scheduler can wait for existing captures to finish.
func (c client) probe(
	ctx context.Context,
	s Config,
	n *corev1.Node,
	args []string,
	deadline bool,
) error {
	stage := "restrictions"
	lifetime := time.Minute
	if deadline {
		stage = "termination"
		lifetime = 5 * time.Second
	}
	// After a restart the verifier can find the same probe by name if the
	// node, boot, verification generation and probe stage still match.
	name := fmt.Sprintf("isolation-%x", sha256.Sum256([]byte(nodeIdentity(n)+s.Generation+stage)))[:42]
	path := probePath + "/" + name
	var existing corev1.Pod
	if err := c.request(ctx, "GET", path, nil, &existing); err != nil {
		var e *httpError
		if !errors.As(err, &e) || e.status != http.StatusNotFound {
			return err
		}
		var pods corev1.PodList
		if err := c.request(ctx, "GET", probePath, nil, &pods); err != nil {
			return err
		}
		for i := range pods.Items {
			if err := c.deleteProbe(ctx, &pods.Items[i]); err != nil {
				return err
			}
		}
		cfg := kube.PodConfig{Image: s.Image, SeccompProfile: s.SeccompProfile, ScratchMiB: s.ScratchMiB}
		pod := cfg.ProbePod(name, n.Name, args, lifetime)
		if err := c.createProbe(ctx, pod); err != nil {
			return err
		}
	}
	// The finalizer preserves Pod status across node loss or verifier restarts.
	// If this wait times out, the verifier can poll the same probe again.
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	for {
		var p corev1.Pod

		if err := c.request(ctx, "GET", path, nil, &p); err != nil {
			return err
		}

		if kube.Terminated(&p) {
			valid := p.Status.Phase == corev1.PodSucceeded

			if deadline {
				// A deadline failure must also report the runtime's SIGKILL exit status.
				valid = p.Status.Phase == corev1.PodFailed && p.Status.Reason == "DeadlineExceeded"

				for _, cs := range p.Status.ContainerStatuses {
					valid = valid && cs.State.Terminated.ExitCode == 137
				}
			}

			if !valid {
				if err := c.deleteProbe(ctx, &p); err != nil {
					return err
				}
				return fmt.Errorf(
					"isolation probe %s failed on %s",
					name,
					n.Name,
				)
			}

			return c.deleteProbe(ctx, &p)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

type httpError struct {
	status       int
	method, path string
	probeQuota   bool
}

func (e *httpError) Error() string {
	message := fmt.Sprintf("verification %s %s: HTTP %d", e.method, e.path, e.status)
	if e.probeQuota {
		return message + " (exceeded quota: probe-budget)"
	}
	return message
}

const probePath = "/api/v1/namespaces/webshot-probe/pods"

func probeQuotaExceeded(err error) bool {
	e, ok := errors.AsType[*httpError](err)
	return ok && e.probeQuota
}

// A deleted probe may still count against probe-budget until Kubernetes
// updates quota usage. Retry only a definitive rejection of this Pod.
func (c client) createProbe(ctx context.Context, pod *corev1.Pod) error {
	err := c.request(ctx, http.MethodPost, probePath, pod, nil)
	if !probeQuotaExceeded(err) {
		return err
	}
	slog.WarnContext(ctx, "waiting for probe quota release", "error", err)
	retry, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for delay := 100 * time.Millisecond; ; delay *= 2 {
		select {
		case <-retry.Done():
			return errors.Join(err, retry.Err())
		case <-time.After(delay):
		}
		err = c.request(retry, http.MethodPost, probePath, pod, nil)
		if !probeQuotaExceeded(err) {
			return err
		}
	}
}

func (c client) deleteProbe(ctx context.Context, p *corev1.Pod) error {
	if !kube.Terminated(p) {
		return fmt.Errorf("probe %s has unconfirmed termination", p.Name)
	}
	path := probePath + "/" + p.Name
	if err := c.request(ctx, "PATCH", path, kube.FinalizerPatch(p), nil); err != nil {
		return err
	}
	return c.request(ctx, "DELETE", path, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &p.UID},
	}, nil)
}
