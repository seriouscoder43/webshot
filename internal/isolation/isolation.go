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
	"slices"
	"strings"
	"time"

	"github.com/seriouscoder43/webshot/internal/capture"
	"github.com/seriouscoder43/webshot/internal/kube"
	"github.com/seriouscoder43/webshot/internal/store"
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
		data, err = json.Marshal(body)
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

	if method == "PATCH" {
		req.Header.Set("Content-Type", "application/merge-patch+json")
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
			var status struct {
				Reason  string `json:"reason"`
				Message string `json:"message"`
			}
			if json.UnmarshalRead(io.LimitReader(resp.Body, 16<<10), &status) == nil {
				e.probeQuota = status.Reason == "Forbidden" && strings.Contains(status.Message, "exceeded quota: probe-budget,")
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
	n node,
	args []string,
	deadline bool,
) error {
	pod := kube.Manifest(
		capture.Config{
			Image:          s.Image,
			Generation:     s.Generation,
			SeccompProfile: s.SeccompProfile,
			ScratchMiB:     s.ScratchMiB,
		},
		store.Attempt{},
		60*time.Second,
	)
	meta := pod["metadata"].(map[string]any)
	stage := "restrictions"
	if deadline {
		stage = "termination"
	}
	// After a restart the verifier can find the same probe by name if the
	// node, boot, verification generation and probe stage still match.
	name := fmt.Sprintf("isolation-%x", sha256.Sum256([]byte(n.identity()+s.Generation+stage)))[:42]
	meta["name"] = name
	meta["labels"] = map[string]string{"program": "captured", "webshot-probe": "true"}
	spec := pod["spec"].(map[string]any)
	delete(spec["nodeSelector"].(map[string]string), "webshot.io/capture-isolation")
	affinity := spec["affinity"].(map[string]any)["nodeAffinity"].(map[string]any)
	required := affinity["requiredDuringSchedulingIgnoredDuringExecution"].(map[string]any)
	terms := required["nodeSelectorTerms"].([]any)
	terms[0].(map[string]any)["matchFields"] = []any{map[string]any{
		"key": "metadata.name", "operator": "In", "values": []string{n.Metadata.Name},
	}}
	// Probe Pods omit the attempt Secret and all capture Pod volumes.
	delete(spec, "volumes")
	container := spec["containers"].([]any)[0].(map[string]any)
	delete(container, "volumeMounts")
	container["args"] = args

	if deadline {
		spec["activeDeadlineSeconds"] = 5
	}

	path := probePath + "/" + name
	var existing kube.Pod
	if err := c.request(ctx, "GET", path, nil, &existing); err != nil {
		var e *httpError
		if !errors.As(err, &e) || e.status != http.StatusNotFound {
			return err
		}
		var pods podList
		if err := c.request(ctx, "GET", probePath, nil, &pods); err != nil {
			return err
		}
		for _, prior := range pods.Items {
			if !prior.Terminated() {
				return fmt.Errorf("probe %s has unconfirmed termination", prior.Metadata.Name)
			}
			if err := c.deleteProbe(ctx, prior); err != nil {
				return err
			}
		}
		if err := c.createProbe(ctx, pod); err != nil {
			return err
		}
	}
	// The finalizer preserves Pod status across node loss or verifier restarts.
	// If this wait times out, the verifier can poll the same probe again.
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	for {
		var p kube.Pod

		if err := c.request(ctx, "GET", path, nil, &p); err != nil {
			return err
		}

		if p.Terminated() {
			valid := p.Status.Phase == "Succeeded"

			if deadline {
				// A deadline failure must also report the runtime's SIGKILL exit status.
				valid = p.Status.Phase == "Failed" && p.Status.Reason == "DeadlineExceeded"

				for _, cs := range p.Status.ContainerStatuses {
					valid = valid && cs.State.Terminated.ExitCode == 137
				}
			}

			if !valid {
				if err := c.deleteProbe(ctx, p); err != nil {
					return err
				}
				return fmt.Errorf(
					"isolation probe %s failed on %s",
					name,
					n.Metadata.Name,
				)
			}

			return c.deleteProbe(ctx, p)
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

type podList struct {
	Items []kube.Pod `json:"items"`
}

func probeQuotaExceeded(err error) bool {
	e, ok := errors.AsType[*httpError](err)
	return ok && e.probeQuota
}

// A deleted probe may still count against probe-budget until Kubernetes
// updates quota usage. Retry only a definitive rejection of this Pod.
func (c client) createProbe(ctx context.Context, pod map[string]any) error {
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

func (c client) deleteProbe(ctx context.Context, p kube.Pod) error {
	if !p.Terminated() {
		return fmt.Errorf("probe %s has unconfirmed termination", p.Metadata.Name)
	}
	path := probePath + "/" + p.Metadata.Name
	finalizers := slices.DeleteFunc(slices.Clone(p.Metadata.Finalizers), func(f string) bool {
		return f == "webshot.io/termination"
	})
	if err := c.request(ctx, "PATCH", path, map[string]any{"metadata": map[string]any{
		"uid": p.Metadata.UID, "resourceVersion": p.Metadata.ResourceVersion, "finalizers": finalizers,
	}}, nil); err != nil {
		return err
	}
	return c.request(ctx, "DELETE", path, map[string]any{"preconditions": map[string]string{"uid": p.Metadata.UID}}, nil)
}
