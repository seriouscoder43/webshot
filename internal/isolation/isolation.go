// Package isolation coordinates credential-free probes using a dedicated trusted account.
package isolation

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
	"uuid"

	"github.com/seriouscoder43/webshot/internal/capture"
	"github.com/seriouscoder43/webshot/internal/config"
	"github.com/seriouscoder43/webshot/internal/kube"
	"github.com/seriouscoder43/webshot/internal/store"
)

type Config struct {
	Image      string   `json:"image"`
	Generation string   `json:"generation"`
	CPU        int64    `json:"cpu"`
	MemoryGiB  int64    `json:"memoryGiB"`
	ScratchMiB int64    `json:"scratchMiB"`
	Blocked    []string `json:"blocked"`
}

type client struct {
	http *http.Client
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

	token, err := os.ReadFile("/kube/token")
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(
		ctx,
		method,
		"https://kubernetes.default.svc"+path,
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
		return fmt.Errorf(
			"verification %s %s: HTTP %d",
			method,
			path,
			resp.StatusCode,
		)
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
		return "", fmt.Errorf("one IPv4 service address required: %s", host)
	}

	return net.JoinHostPort(ips[0].String(), port), nil
}

func (c client) probe(
	ctx context.Context,
	s Config,
	node string,
	args []string,
	deadline bool,
) error {
	a := store.Attempt{
		ID:       uuid.New(),
		Deadline: time.Now().Add(60 * time.Second),
	}
	cfg := config.Defaults()
	cfg.CrawlCPUCores = s.CPU
	cfg.CrawlMemoryBytes = s.MemoryGiB << 30
	pod := kube.Manifest(
		capture.Config{
			Image:          s.Image,
			Generation:     s.Generation,
			SeccompProfile: "webshot/captured-amd64.json",
			ScratchMiB:     s.ScratchMiB,
		},
		a,
		cfg,
	)
	meta := pod["metadata"].(map[string]any)
	delete(meta, "finalizers")
	spec := pod["spec"].(map[string]any)
	spec["nodeName"] = node
	delete(spec, "nodeSelector")
	delete(spec, "volumes")
	container := spec["containers"].([]any)[0].(map[string]any)
	delete(container, "volumeMounts")
	container["args"] = args

	if deadline {
		spec["activeDeadlineSeconds"] = 5
	}

	path := "/api/v1/namespaces/webshot-capture/pods"

	if err := c.request(ctx, "POST", path, pod, nil); err != nil {
		return err
	}

	path += "/" + kube.Name(a)
	// Never remove an unconfirmed running probe. Its own deadline bounds it;
	// failed Jobs and probe statuses remain available for inspection.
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
				valid = p.Status.Phase == "Failed" && p.Status.Reason == "DeadlineExceeded"

				for _, cs := range p.Status.ContainerStatuses {
					valid = valid && cs.State.Terminated.ExitCode == 137
				}
			}

			if !valid {
				return fmt.Errorf(
					"isolation probe %s failed on %s",
					kube.Name(a),
					node,
				)
			}

			return c.request(
				ctx,
				"DELETE",
				path,
				map[string]any{"preconditions": map[string]string{"uid": p.Metadata.UID}},
				nil,
			)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func Run(ctx context.Context, path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}

	var s Config

	if err = json.Unmarshal(data, &s, json.RejectUnknownMembers(true)); err != nil {
		return err
	}

	if s.MemoryGiB <= 0 || s.MemoryGiB > math.MaxInt64>>30 {
		return fmt.Errorf("memoryGiB is outside the supported byte range")
	}

	h, err := capture.HTTPClient("/kube/ca.crt")
	if err != nil {
		return err
	}

	h.Timeout = 10 * time.Second
	c := client{h}
	var nodes struct {
		Items []struct {
			Metadata struct {
				Name   string            `json:"name"`
				Labels map[string]string `json:"labels"`
			} `json:"metadata"`
			Status struct {
				Addresses []struct {
					Type    string `json:"type"`
					Address string `json:"address"`
				} `json:"addresses"`
			} `json:"status"`
		} `json:"items"`
	}

	if err = c.request(
		ctx,
		"GET",
		"/api/v1/nodes?labelSelector=kubernetes.io%2Farch%3Damd64",
		nil,
		&nodes,
	); err != nil {
		return err
	}

	if len(nodes.Items) == 0 {
		return fmt.Errorf("no amd64 capture nodes")
	}

	// Revoke all prior eligibility before any test can fail.
	for _, n := range nodes.Items {
		if err = c.request(
			ctx,
			"PATCH",
			"/api/v1/nodes/"+n.Metadata.Name,
			map[string]any{"metadata": map[string]any{"labels": map[string]any{"webshot.io/capture-isolation": nil}}},
			nil,
		); err != nil {
			return err
		}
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

	// Waiting here avoids dependence on resource creation order inside the release.
	for _, endpoint := range []string{proxy, protocol} {
		for {
			conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(
				ctx,
				"tcp",
				endpoint,
			)
			if err == nil {
				_ = conn.Close()
				break
			}

			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Second):
			}
		}
	}

	blocked := []string{
		api,
		dns,
		"1.1.1.1:443",
		"169.254.169.254:80",
		"[2606:4700:4700::1111]:443",
		"[fd00::1]:443",
	}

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

	for _, n := range nodes.Items {
		var cfg struct {
			Kubelet struct {
				PIDs int64 `json:"podPidsLimit"`
			} `json:"kubeletconfig"`
		}

		if err = c.request(
			ctx,
			"GET",
			"/api/v1/nodes/"+n.Metadata.Name+"/proxy/configz",
			nil,
			&cfg,
		); err != nil {
			return err
		}

		if cfg.Kubelet.PIDs <= 0 || cfg.Kubelet.PIDs > 256 {
			return fmt.Errorf(
				"node %s requires podPidsLimit in 1..256",
				n.Metadata.Name,
			)
		}

		args := []string{
			"--probe",
			"--deny-dns",
			dns,
			"--allow-tcp",
			proxy,
			"--allow-tcp",
			protocol,
		}

		for _, b := range blocked {
			args = append(args, "--deny-tcp", b)
		}

		for _, a := range n.Status.Addresses {
			if a.Type == "InternalIP" {
				args = append(args, "--deny-tcp", net.JoinHostPort(a.Address, "10250"))
			}
		}

		if err = c.probe(ctx, s, n.Metadata.Name, args, false); err != nil {
			return err
		}

		if err = c.probe(
			ctx,
			s,
			n.Metadata.Name,
			[]string{
				"--probe",
				"--hold-probe",
			},
			true,
		); err != nil {
			return err
		}
	}

	// Grant only after the entire candidate node set passed.
	for _, n := range nodes.Items {
		if err = c.request(
			ctx,
			"PATCH",
			"/api/v1/nodes/"+n.Metadata.Name,
			map[string]any{"metadata": map[string]any{"labels": map[string]string{"webshot.io/capture-isolation": s.Generation}}},
			nil,
		); err != nil {
			return err
		}
	}

	return nil
}
