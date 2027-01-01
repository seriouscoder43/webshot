// Package kube creates, inspects and deletes capture Pods and their Secrets.
package kube

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/seriouscoder43/webshot/internal/capture"
	"github.com/seriouscoder43/webshot/internal/certificates"
	"github.com/seriouscoder43/webshot/internal/store"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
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

// CreationRejected reports whether webshotd can clear creation_requested.
// A conflict can mean the Pod already exists. A timeout or server error
// can arrive after Kubernetes creates the Pod.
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

// HTTPClient trusts the mounted Kubernetes CA and keeps authenticated
// requests on the API server by refusing redirects.
func HTTPClient(caFile string, timeout time.Duration) (*http.Client, error) {
	b, err := os.ReadFile(caFile)
	if err != nil {
		return nil, err
	}

	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(b) {
		return nil, fmt.Errorf("invalid Kubernetes CA")
	}

	return &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				RootCAs:    pool,
				MinVersion: tls.VersionTLS12,
			},
		},
		Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}, nil
}

func New(s capture.Config) (*Client, error) {
	h, err := HTTPClient(s.CAFile, 5*time.Second)
	if err != nil {
		return nil, err
	}

	return &Client{
		h,
		s,
	}, nil
}

func (c *Client) request(
	ctx context.Context,
	method, path string,
	in, out any,
) error {
	var body []byte
	var err error

	if in != nil {
		// Kubernetes' omitempty tags predate JSON v2. Leave zero-valued
		// metadata and status fields out of create requests.
		body, err = json.Marshal(in, json.OmitZeroStructFields(method == http.MethodPost))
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
	if method == http.MethodPatch {
		r.Header.Set("Content-Type", string(types.MergePatchType))
	}
	resp, err := c.HTTP.Do(r)
	if err != nil {
		return err
	}

	defer resp.Body.Close()

	if resp.StatusCode == 404 {
		return ErrNotFound
	}

	if method == http.MethodPatch && resp.StatusCode != http.StatusOK {
		return fmt.Errorf("remove capture Pod finalizer: HTTP %d", resp.StatusCode)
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

func (c *Client) Get(ctx context.Context, a store.Attempt) (*corev1.Pod, error) {
	var p corev1.Pod
	if err := c.request(ctx, "GET", "pods/"+Name(a.AttemptID), nil, &p); err != nil {
		return nil, err
	}
	return &p, nil
}

// Pods takes a paginated snapshot so dispatch can observe a whole queue with
// one list instead of polling each unscheduled Pod independently.
func (c *Client) Pods(ctx context.Context) (map[string]*corev1.Pod, error) {
	pods := make(map[string]*corev1.Pod)
	query := url.Values{"labelSelector": {"program=captured"}, "limit": {"100"}}
	for {
		var page corev1.PodList
		if err := c.request(ctx, "GET", "pods?"+query.Encode(), nil, &page); err != nil {
			return nil, err
		}
		for i := range page.Items {
			pod := &page.Items[i]
			pods[pod.Name] = pod
		}
		if page.Continue == "" {
			return pods, nil
		}
		query.Set("continue", page.Continue)
	}
}

// Create requests a capture Pod. webshotd creates its Secret only after
// the kubelet reports the Pod start time and webshotd records the deadline.
func (c *Client) Create(
	ctx context.Context,
	a store.Attempt,
	lifetime time.Duration,
) (*corev1.Pod, error) {
	cfg := c.Config
	server, err := capture.ResolveServiceURL(ctx, cfg.ProtocolURL)
	if err != nil {
		return nil, preparationError{fmt.Errorf("resolve webshotd Service IP: %w", err)}
	}

	cfg.ProtocolURL = server
	var p corev1.Pod
	if err := c.request(ctx, "POST", "pods", capturePod(cfg, a, lifetime), &p); err != nil {
		return nil, err
	}
	return &p, nil
}

// Grant creates an immutable Secret with the attempt token and the egressd
// CA certificate after the attempt deadline has been recorded.
func (c *Client) Grant(ctx context.Context, a store.Attempt) error {
	var old corev1.Secret
	err := c.request(ctx, "GET", "secrets/"+Name(a.AttemptID), nil, &old)
	if err == nil {
		if string(old.Data["token"]) != a.Token {
			return fmt.Errorf("existing capture Secret contains a different attempt token")
		}
		return nil
	}
	if !errors.Is(err, ErrNotFound) {
		return err
	}

	egressCA, err := certificates.PublicCA(c.Config.EgressCA)
	if err != nil {
		return err
	}

	secret := corev1.Secret{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{Name: Name(a.AttemptID)},
		Type:       corev1.SecretTypeOpaque,
		Immutable:  new(true),
		StringData: map[string]string{
			"token":         a.Token,
			"egress-ca.crt": string(egressCA),
		},
	}
	return c.request(ctx, "POST", "secrets", &secret, nil)
}

// Delete requests termination with a UID precondition so a reused name cannot
// select a different Pod. It leaves the finalizer for the cleanup caller.
func (c *Client) Delete(ctx context.Context, a store.Attempt) error {
	err := c.request(
		ctx,
		"DELETE",
		"pods/"+Name(a.AttemptID),
		metav1.DeleteOptions{
			TypeMeta:           metav1.TypeMeta{APIVersion: "v1", Kind: "DeleteOptions"},
			GracePeriodSeconds: new(terminationGraceSeconds),
			Preconditions:      &metav1.Preconditions{UID: new(types.UID(a.PodUID))},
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
		"secrets/"+Name(a.AttemptID),
		metav1.DeleteOptions{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "DeleteOptions"}},
		nil,
	)
	if errors.Is(err, ErrNotFound) {
		return nil
	}

	return err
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

	if string(p.UID) != a.PodUID {
		return fmt.Errorf("capture Pod UID differs from the recorded UID")
	}

	err = c.request(ctx, "PATCH", "pods/"+Name(a.AttemptID), FinalizerPatch(p), nil)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}
