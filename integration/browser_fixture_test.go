//go:build integration && browserintegration

package integration

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"uuid"

	"github.com/seriouscoder43/webshot/internal/testsupport"
	"go.yaml.in/yaml/v3"
)

var browserContext = flag.String(
	"browser-context",
	"",
	"Kubernetes context; empty uses the declared development context",
)

var browserKubeconfig = flag.String(
	"browser-kubeconfig",
	"",
	"explicit kubeconfig for the browser test cluster",
)

func init() {
	suiteFixtures = append(suiteFixtures, setupBrowser)
}

func setupBrowser(ctx context.Context, dir string) (func(), error) {
	ctx, cancel := context.WithCancel(ctx)
	var exits []chan error
	var logs []*os.File
	cleanup := func() {
		cancel()

		for _, exit := range exits {
			<-exit
		}

		for _, log := range logs {
			log.Close()
		}
	}
	fail := func(err error) (func(), error) {
		cleanup()
		return nil, err
	}

	if *browserContext == "" {
		data, err := os.ReadFile("../deploy/values/dev.yaml")
		if err != nil {
			return fail(err)
		}

		var settings struct {
			Context string `yaml:"kubeContext"`
		}

		if err := yaml.Unmarshal(data, &settings); err != nil {
			return fail(err)
		}

		if settings.Context == "" {
			return fail(fmt.Errorf("development kubeContext is empty"))
		}

		*browserContext = settings.Context
	}

	publicPort, err := endpointPort(*browserURL)
	if err != nil {
		return fail(err)
	}

	adminPort, err := endpointPort(*browserAdmin)
	if err != nil {
		return fail(err)
	}

	for _, forward := range []struct {
		service string
		ports   []string
	}{
		{
			"webshotd",
			[]string{publicPort + ":8080", adminPort + ":8081"},
		},
		{
			"seaweedfs",
			[]string{"8333:8333"},
		},
	} {
		for _, mapping := range forward.ports {
			port, _, _ := strings.Cut(mapping, ":")
			listener, err := net.Listen("tcp4", "127.0.0.1:"+port)
			if err != nil {
				return fail(fmt.Errorf("test port %s must be free: %w", port, err))
			}

			listener.Close()
		}

		log, err := os.Create(filepath.Join(dir, forward.service+"-forward.log"))
		if err != nil {
			return fail(err)
		}

		logs = append(logs, log)
		args := []string{
			"--context",
			*browserContext,
			"-n",
			"webshot",
			"port-forward",
			"--address",
			"127.0.0.1",
			"service/" + forward.service,
		}
		args = append(args, forward.ports...)
		if *browserKubeconfig != "" {
			args = append(args, "--kubeconfig", *browserKubeconfig)
		}
		cmd := exec.CommandContext(ctx, "kubectl", args...)
		cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
		cmd.Stdout, cmd.Stderr = log, log

		if err := cmd.Start(); err != nil {
			return fail(err)
		}

		exit := make(chan error, 1)
		exits = append(exits, exit)
		go func() {
			exit <- cmd.Wait()
		}()
		ready := false
		until := time.Now().Add(30 * time.Second)

		for time.Now().Before(until) {
			data, err := os.ReadFile(log.Name())
			if err != nil {
				return fail(err)
			}

			if bytes.Count(data, []byte("Forwarding from 127.0.0.1:")) == len(forward.ports) {
				ready = true
				break
			}

			select {
			case err := <-exit:
				exit <- err
				data, readErr := os.ReadFile(log.Name())
				if readErr != nil {
					return fail(readErr)
				}
				return fail(fmt.Errorf(
					"%s port-forward exited: %v\n%s",
					forward.service,
					err,
					data,
				))
			case <-ctx.Done():
				return fail(ctx.Err())
			case <-time.After(100 * time.Millisecond):
			}
		}

		if !ready {
			data, _ := os.ReadFile(log.Name())
			return fail(fmt.Errorf(
				"%s port-forward did not become ready\n%s",
				forward.service,
				data,
			))
		}
	}

	if *browserConfig == "" {
		credentials := filepath.Join(dir, "credentials.json")
		if err := testsupport.WriteS3Credentials(
			credentials,
			"webshot_local",
			"webshot_local_secret",
			"",
			time.Now().Add(time.Hour),
		); err != nil {
			return fail(err)
		}

		pg := map[string]any{}
		settings := map[string]any{
			"s3": map[string]string{"credentials_file": credentials},
			"pg": pg,
		}

		for _, field := range []string{
			"capture_meta_db_dsn_file",
			"shared_state_db_dsn_file",
		} {
			path := filepath.Join(dir, field)

			if err := os.WriteFile(path, []byte(postgresDSN), 0600); err != nil {
				return fail(err)
			}

			pg[field] = path
		}

		data, err := yaml.Marshal(settings)
		if err != nil {
			return fail(err)
		}

		*browserConfig = filepath.Join(dir, "browser.yaml")

		if err := os.WriteFile(*browserConfig, data, 0600); err != nil {
			return fail(err)
		}
	}

	return cleanup, nil
}

func endpointPort(address string) (string, error) {
	u, err := url.Parse(address)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Port() == "" {
		return "", fmt.Errorf(
			"browser endpoint must be an HTTP URL at 127.0.0.1 with an explicit port: %s",
			address,
		)
	}

	return u.Port(), nil
}

func kubectlOutput(
	ctx context.Context,
	input []byte,
	args ...string,
) ([]byte, error) {
	args = append(
		[]string{
			"--context",
			*browserContext,
			"-n",
			"webshot",
		},
		args...,
	)
	if *browserKubeconfig != "" {
		args = append(args, "--kubeconfig", *browserKubeconfig)
	}
	cmd := exec.CommandContext(ctx, "kubectl", args...)
	cmd.Stdin = bytes.NewReader(input)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("kubectl %v: %w\n%s", args, err, &stderr)
	}

	return out, nil
}

func kubectl(
	t *testing.T,
	ctx context.Context,
	input []byte,
	args ...string,
) []byte {
	t.Helper()
	out, err := kubectlOutput(ctx, input, args...)
	if err != nil {
		t.Fatal(err)
	}

	return out
}

func replayDiagnostics(t *testing.T, name string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	for _, args := range [][]string{
		{
			"get",
			"pod",
			name,
			"-o",
			"yaml",
		},
		{
			"logs",
			name,
		},
	} {
		out, err := kubectlOutput(ctx, nil, args...)
		t.Logf("replay diagnostics %v: %s (%v)", args, out, err)
	}
}

func probeReplay(t *testing.T, captureID string) []byte {
	t.Helper()
	cmd := exec.CommandContext(
		t.Context(),
		"helm",
		"--kube-context",
		*browserContext,
		"-n",
		"webshot-infra",
		"get",
		"hooks",
		"daemon",
	)
	if *browserKubeconfig != "" {
		cmd.Args = append(cmd.Args, "--kubeconfig", *browserKubeconfig)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	hooks, err := cmd.Output()
	if err != nil {
		t.Fatalf("read replay probe: %v\n%s", err, &stderr)
	}

	decoder := yaml.NewDecoder(bytes.NewReader(hooks))
	var pod map[string]any

	for {
		var item map[string]any

		if err := decoder.Decode(&item); err == io.EOF {
			t.Fatal("declared replay probe missing from release")
		} else if err != nil {
			t.Fatal(err)
		}

		if metadata, ok := item["metadata"].(map[string]any); ok && metadata["name"] == "replay-probe" {
			pod = item
			break
		}
	}

	name := "replay-" + uuid.New().String()
	metadata := pod["metadata"].(map[string]any)
	metadata["name"] = name
	delete(metadata, "annotations")
	webIP := strings.TrimSpace(string(kubectl(
		t,
		t.Context(),
		nil,
		"get",
		"service",
		"webshotd",
		"-o",
		"jsonpath={.spec.clusterIP}",
	)))
	s3IP := strings.TrimSpace(string(kubectl(
		t,
		t.Context(),
		nil,
		"get",
		"service",
		"seaweedfs",
		"-o",
		"jsonpath={.spec.clusterIP}",
	)))
	container := pod["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any)
	container["args"] = []string{
		"--url",
		"http://127.0.0.1:8080/vendor/replaywebpage/replay/" + captureID,
		"--web-ip",
		webIP,
		"--s3-ip",
		s3IP,
	}
	manifest, err := json.Marshal(pod)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		if _, err := kubectlOutput(
			ctx,
			nil,
			"delete",
			"pod",
			name,
			"--ignore-not-found",
			"--wait=true",
		); err != nil {
			t.Error(err)
		}
	})
	kubectl(t, t.Context(), manifest, "create", "-f", "-")
	ctx, cancel := context.WithTimeout(t.Context(), 80*time.Second)
	defer cancel()

	for {
		var status struct {
			Status struct {
				Phase string `json:"phase"`
			} `json:"status"`
		}
		out, err := kubectlOutput(ctx, nil, "get", "pod", name, "-o", "json")
		if err != nil {
			replayDiagnostics(t, name)
			t.Fatal(err)
		}

		if err := json.Unmarshal(out, &status); err != nil {
			t.Fatal(err)
		}

		if status.Status.Phase == "Succeeded" || status.Status.Phase == "Failed" {
			logs := kubectl(t, t.Context(), nil, "logs", name)

			if status.Status.Phase != "Succeeded" {
				replayDiagnostics(t, name)
				t.Fatalf("replay probe failed\n%s", logs)
			}

			return logs
		}

		select {
		case <-ctx.Done():
			replayDiagnostics(t, name)
			t.Fatal("replay probe deadline exceeded")
		case <-time.After(time.Second):
		}
	}
}
