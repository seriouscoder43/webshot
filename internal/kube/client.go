// Package kube owns the narrow Kubernetes API used to create and retire capture pods.
package kube

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/seriouscoder43/webshot/internal/capture"
	"github.com/seriouscoder43/webshot/internal/certificates"
	"github.com/seriouscoder43/webshot/internal/store"
)

var ErrNotFound = errors.New("Kubernetes object not found")

// HTTPError records a definitive API response without exposing response bodies.
type HTTPError struct {
	Status       int
	Method, Path string
}

func (e HTTPError) Error() string {
	return fmt.Sprintf(
		"Kubernetes %s %s: HTTP %d",
		e.Method,
		e.Path,
		e.Status,
	)
}

type preparationError struct {
	error
}

// CreationRejected reports whether the caller can clear its durable creation
// intent. A conflict may identify an existing Pod, and a timeout or server
// failure can arrive after the create took effect.
func CreationRejected(err error) bool {
	if _, ok := errors.AsType[preparationError](err); ok {
		return true
	}

	e, ok := errors.AsType[HTTPError](err)

	return ok && e.Status >= 400 && e.Status < 500 && e.Status != 408 && e.Status != 409
}

type Client struct {
	HTTP   *http.Client
	Config capture.Config
}

type Pod struct {
	Metadata struct {
		Name              string     `json:"name"`
		Finalizers        []string   `json:"finalizers"`
		ResourceVersion   string     `json:"resourceVersion"`
		UID               string     `json:"uid"`
		DeletionTimestamp *time.Time `json:"deletionTimestamp"`
	} `json:"metadata"`
	Spec struct {
		NodeName string `json:"nodeName"`
	} `json:"spec"`
	Status struct {
		Phase             string     `json:"phase"`
		Reason            string     `json:"reason"`
		StartTime         *time.Time `json:"startTime"`
		ContainerStatuses []struct {
			State struct {
				Terminated *struct {
					ExitCode    int       `json:"exitCode"`
					Reason      string    `json:"reason"`
					ContainerID string    `json:"containerID"`
					FinishedAt  time.Time `json:"finishedAt"`
				} `json:"terminated"`
			} `json:"state"`
		} `json:"containerStatuses"`
	} `json:"status"`
}

// Terminated requires a terminal Pod phase and runtime identity and finish
// time for every reported container. Cleanup uses this as evidence of shutdown.
func (p Pod) Terminated() bool {
	if p.Status.Phase != "Succeeded" && p.Status.Phase != "Failed" {
		return false
	}

	if len(p.Status.ContainerStatuses) == 0 {
		return false
	}

	for _, s := range p.Status.ContainerStatuses {
		terminal := s.State.Terminated
		// Kubernetes may synthesize a terminated state when the runtime's outcome
		// is unknown. That does not prove that the old process stopped.
		if terminal == nil || terminal.ContainerID == "" || terminal.FinishedAt.IsZero() ||
			terminal.Reason == "ContainerStatusUnknown" || terminal.Reason == "NodeLost" {
			return false
		}
	}

	return true
}

// CaptureFailure uses bounded reasons, never Kubernetes messages or container IDs.
func (p Pod) CaptureFailure() error {
	for _, status := range p.Status.ContainerStatuses {
		if terminal := status.State.Terminated; terminal != nil && terminal.Reason == "OOMKilled" {
			return &capture.Failure{Code: "memory_limit"}
		}
	}

	switch p.Status.Reason {
	case "DeadlineExceeded":
		return &capture.Failure{Code: "timeout"}
	case "Evicted":
		return &capture.Failure{Code: "worker_evicted"}
	}

	return &capture.Failure{Code: "worker_exited"}
}

func New(s capture.Config) (*Client, error) {
	h, err := capture.HTTPClient(s.CAFile)
	if err != nil {
		return nil, err
	}

	h.Timeout = 5 * time.Second

	return &Client{
		h,
		s,
	}, nil
}

func Name(a store.Attempt) string {
	return "capture-" + a.ID.String()
}

func (c *Client) request(
	ctx context.Context,
	method, path string,
	in, out any,
) error {
	var body []byte
	var err error

	if in != nil {
		body, err = json.Marshal(in)
		if err != nil {
			return err
		}
	}

	token, err := os.ReadFile(c.Config.TokenFile)
	if err != nil {
		return err
	}

	r, err := http.NewRequestWithContext(
		ctx,
		method,
		c.Config.API+"/api/v1/namespaces/"+c.Config.Namespace+"/"+path,
		bytes.NewReader(body),
	)
	if err != nil {
		return err
	}

	r.Header.Set(
		"Authorization",
		"Bearer "+strings.TrimSpace(string(token)),
	)
	r.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(r)
	if err != nil {
		return err
	}

	defer resp.Body.Close()

	if resp.StatusCode == 404 {
		return ErrNotFound
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return HTTPError{
			Status: resp.StatusCode,
			Method: method,
			Path:   path,
		}
	}

	if out != nil {
		return json.UnmarshalRead(io.LimitReader(resp.Body, 2<<20), out)
	}

	return nil
}

func (c *Client) Get(ctx context.Context, a store.Attempt) (Pod, error) {
	var p Pod
	err := c.request(ctx, "GET", "pods/"+Name(a), nil, &p)

	return p, err
}

// Pods takes a paginated snapshot so dispatch can observe a whole queue with
// one list instead of polling each unscheduled pod independently.
func (c *Client) Pods(ctx context.Context) (map[string]Pod, error) {
	pods := make(map[string]Pod)
	query := url.Values{"labelSelector": {"program=captured"}, "limit": {"100"}}
	for {
		var page struct {
			Metadata struct {
				Continue string `json:"continue"`
			} `json:"metadata"`
			Items []Pod `json:"items"`
		}
		if err := c.request(ctx, "GET", "pods?"+query.Encode(), nil, &page); err != nil {
			return nil, err
		}
		for _, pod := range page.Items {
			pods[pod.Metadata.Name] = pod
		}
		if page.Metadata.Continue == "" {
			return pods, nil
		}
		query.Set("continue", page.Metadata.Continue)
	}
}

// Create submits the pod to the scheduler. Its required Secret is supplied
// after the kubelet acknowledges the pod and the attempt can start.
func (c *Client) Create(
	ctx context.Context,
	a store.Attempt,
	lifetime time.Duration,
) (Pod, error) {
	cfg := c.Config
	protocol, err := url.Parse(cfg.ProtocolURL)
	if err != nil {
		return Pod{}, preparationError{err}
	}

	addresses, err := net.DefaultResolver.LookupNetIP(
		ctx,
		"ip4",
		protocol.Hostname(),
	)
	if err != nil || len(addresses) != 1 {
		return Pod{}, preparationError{fmt.Errorf("resolve protocol endpoint: %v", err)}
	}

	cfg.ProtocolIP = addresses[0].String()
	var p Pod
	err = c.request(ctx, "POST", "pods", Manifest(cfg, a, lifetime), &p)

	return p, err
}

// Grant prepares the immutable capability and public CA snapshot for a pod on
// which the attempt clock has already started.
func (c *Client) Grant(ctx context.Context, a store.Attempt) error {
	var old struct {
		Data map[string][]byte `json:"data"`
	}
	err := c.request(ctx, "GET", "secrets/"+Name(a), nil, &old)
	if err == nil {
		if string(old.Data["token"]) != a.Token {
			return fmt.Errorf("capture secret identity mismatch")
		}
		return nil
	}
	if !errors.Is(err, ErrNotFound) {
		return err
	}

	ca, err := certificates.PublicCA(c.Config.ProtocolCA)
	if err != nil {
		return err
	}

	egressCA, err := certificates.PublicCA(c.Config.EgressCA)
	if err != nil {
		return err
	}

	secret := map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata":   map[string]any{"name": Name(a)},
		"type":       "Opaque",
		"immutable":  true,
		"stringData": map[string]string{
			"token":         a.Token,
			"ca.crt":        string(ca),
			"egress-ca.crt": string(egressCA),
		},
	}
	return c.request(ctx, "POST", "secrets", secret, nil)
}

// Delete requests termination with a UID precondition so a reused name cannot
// select a different Pod. It leaves the finalizer for the cleanup caller.
func (c *Client) Delete(ctx context.Context, a store.Attempt) error {
	err := c.request(
		ctx,
		"DELETE",
		"pods/"+Name(a),
		map[string]any{
			"apiVersion":         "v1",
			"kind":               "DeleteOptions",
			"gracePeriodSeconds": 2,
			"preconditions":      map[string]string{"uid": a.PodUID},
		},
		nil,
	)
	if errors.Is(err, ErrNotFound) {
		return nil
	}

	return err
}

func (c *Client) DeleteSecret(ctx context.Context, a store.Attempt) error {
	err := c.request(
		ctx,
		"DELETE",
		"secrets/"+Name(a),
		map[string]string{
			"apiVersion": "v1",
			"kind":       "DeleteOptions",
		},
		nil,
	)
	if errors.Is(err, ErrNotFound) {
		return nil
	}

	return err
}

// Manifest describes one disposable worker. Node eligibility is tied to the
// configured generation, and the finalizer retains the Pod for termination checks.
func Manifest(
	s capture.Config,
	a store.Attempt,
	lifetime time.Duration,
) map[string]any {
	// Kubelet measures this duration from Pod start. The protocol and gateway
	// enforce the absolute deadline from the attempt record.
	seconds := max(int64(lifetime/time.Second), 1)
	// CPU and memory come from the namespace LimitRange.
	resources := map[string]string{
		"ephemeral-storage": fmt.Sprintf("%dMi", s.ScratchMiB),
	}

	return map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"name":       Name(a),
			"finalizers": []string{"webshot.io/termination"},
			"labels": map[string]string{
				"program":     "captured",
				"webshot-job": a.ID.String(),
			},
		},
		"spec": map[string]any{
			"restartPolicy":                 "Never",
			"activeDeadlineSeconds":         seconds,
			"terminationGracePeriodSeconds": 2,
			"automountServiceAccountToken":  false,
			"enableServiceLinks":            false,
			"hostNetwork":                   false,
			"hostPID":                       false,
			"hostIPC":                       false,
			"nodeSelector": map[string]string{
				"kubernetes.io/os":             "linux",
				"webshot.io/capture-node":      "true",
				"webshot.io/capture-isolation": s.Generation,
			},
			"affinity": map[string]any{
				"nodeAffinity": map[string]any{
					"requiredDuringSchedulingIgnoredDuringExecution": map[string]any{
						"nodeSelectorTerms": []any{map[string]any{
							"matchExpressions": []any{map[string]any{
								"key": "kubernetes.io/arch", "operator": "In", "values": []string{"amd64", "arm64"},
							}},
						}},
					},
				},
			},
			"securityContext": map[string]any{
				"runAsNonRoot": true,
				"runAsUser":    1000,
				"runAsGroup":   1000,
				"fsGroup":      1000,
				"seccompProfile": map[string]string{
					"type":             "Localhost",
					"localhostProfile": s.SeccompProfile,
				},
			},
			"containers": []any{map[string]any{
				"name":            "captured",
				"image":           s.Image,
				"imagePullPolicy": "IfNotPresent",
				"args": []string{
					"--server",
					s.ProtocolURL,
					"--server-ip",
					s.ProtocolIP,
					"--token-file",
					"/attempt/token",
					"--ca",
					"/attempt/ca.crt",
					"--browser-ca",
					"/attempt/egress-ca.crt",
				},
				"securityContext": map[string]any{
					"allowPrivilegeEscalation": false,
					"readOnlyRootFilesystem":   true,
					"capabilities":             map[string]any{"drop": []string{"ALL"}},
				},
				"resources": map[string]any{
					"requests": resources,
					"limits":   resources,
				},
				"volumeMounts": []any{
					map[string]any{
						"name":      "work",
						"mountPath": "/work",
					},
					map[string]any{
						"name":      "work",
						"mountPath": "/tmp",
					},
					map[string]any{
						"name":      "attempt",
						"mountPath": "/attempt",
						"readOnly":  true,
					},
				},
			}},
			"volumes": []any{
				map[string]any{
					"name": "work",
					"emptyDir": map[string]any{
						"medium":    "Memory",
						"sizeLimit": fmt.Sprintf("%dMi", s.ScratchMiB),
					},
				},
				map[string]any{
					"name": "attempt",
					"secret": map[string]any{
						"secretName":  Name(a),
						"defaultMode": 288,
					},
				},
			},
		},
	}
}

// Finalize removes the termination finalizer after the caller records evidence.
// The UID and resource version protect replacement Pods and concurrent edits.
func (c *Client) Finalize(ctx context.Context, a store.Attempt) error {
	p, err := c.Get(ctx, a)
	if errors.Is(err, ErrNotFound) {
		return nil
	}

	if err != nil {
		return err
	}

	if p.Metadata.UID != a.PodUID {
		return fmt.Errorf("capture pod identity mismatch")
	}

	finalizers := slices.DeleteFunc(
		p.Metadata.Finalizers,
		func(v string) bool {
			return v == "webshot.io/termination"
		},
	)
	if finalizers == nil {
		finalizers = []string{}
	}

	token, err := os.ReadFile(c.Config.TokenFile)
	if err != nil {
		return err
	}

	body, _ := json.Marshal(
		map[string]any{
			"metadata": map[string]any{
				"uid":             a.PodUID,
				"resourceVersion": p.Metadata.ResourceVersion,
				"finalizers":      finalizers,
			},
		},
	)
	req, err := http.NewRequestWithContext(
		ctx,
		"PATCH",
		c.Config.API+"/api/v1/namespaces/"+c.Config.Namespace+"/pods/"+Name(a),
		bytes.NewReader(body),
	)
	if err != nil {
		return err
	}

	req.Header.Set(
		"Authorization",
		"Bearer "+strings.TrimSpace(string(token)),
	)
	req.Header.Set("Content-Type", "application/merge-patch+json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}

	defer resp.Body.Close()

	if resp.StatusCode == 404 {
		return nil
	}

	if resp.StatusCode != 200 {
		return fmt.Errorf("finalize capture pod: HTTP %d", resp.StatusCode)
	}

	return nil
}
