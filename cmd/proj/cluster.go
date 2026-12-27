package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

func stackOutput(ctx context.Context, root, mode string, args ...string) ([]byte, error) {
	var stdout, stderr bytes.Buffer
	if err := stackExecute(ctx, root, mode, &stdout, &stderr, args...); err != nil {
		return nil, fmt.Errorf("%w\n%s", err, &stderr)
	}
	return stdout.Bytes(), nil
}

// stackExecute runs dev commands in the guest. Hosted CI uses local tools
// with the runner's Docker socket and context selected by the workflow.
func stackExecute(ctx context.Context, root, mode string, stdout, stderr io.Writer, args ...string) error {
	if mode == "dev" {
		vm, err := newVM(root)
		if err != nil {
			return err
		}
		return vm.guest(ctx, stdout, stderr, args...)
	}
	if mode != "ci" {
		return fmt.Errorf("cluster commands require dev or ci mode")
	}
	cmd := command(ctx, root, args...)
	withoutEnv(cmd, "DOCKER_HOST", "DOCKER_CONTEXT")
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	return cmd.Run()
}

// compose manages the CI registry on the GitHub Actions runner's Docker daemon. The dev guest
// runs its registry as a service instead.
func compose(ctx context.Context, root string, args ...string) error {
	return stackExecute(ctx, root, "ci", os.Stdout, os.Stderr,
		append(
			[]string{"docker", "--context", "default", "compose", "-f", "deploy/registry/compose.yaml"},
			args...,
		)...)
}

func rootful(data []byte) error {
	var options []string
	if err := json.Unmarshal(data, &options); err != nil {
		return err
	}
	if options == nil {
		return fmt.Errorf("Docker returned no security options")
	}
	if slices.Contains(options, "name=rootless") {
		return fmt.Errorf("Docker must run rootful")
	}
	return nil
}

func checkCIDocker(ctx context.Context, root string) error {
	data, err := stackOutput(ctx, root, "ci", "docker", "context", "show")
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(data)) != "default" {
		return fmt.Errorf("CI requires the default Docker context")
	}
	data, err = stackOutput(
		ctx,
		root,
		"ci",
		"docker",
		"--context",
		"default",
		"info",
		"--format",
		"{{json .SecurityOptions}}",
	)
	if err != nil {
		return err
	}
	return rootful(data)
}

func prepareCluster(ctx context.Context, root, mode string) error {
	kubeContext, err := modeContext(root, mode)
	if err != nil {
		return err
	}
	if mode == "dev" {
		return prepareDevCluster(ctx, root, kubeContext)
	}
	name, err := clusterName(root)
	if err != nil {
		return err
	}
	data, err := stackOutput(ctx, root, mode, "kind", "get", "clusters")
	if err != nil {
		return err
	}
	if !slices.Contains(strings.Fields(string(data)), name) {
		if err := nixBuild(ctx, root, "cniTuning", "build/cni-plugins"); err != nil {
			return err
		}
		if err := stackExecute(
			ctx,
			root,
			mode,
			os.Stdout,
			os.Stderr,
			"kind",
			"create",
			"cluster",
			"--config",
			"deploy/cluster/kind.yaml",
		); err != nil {
			return err
		}
	}
	data, err = stackOutput(ctx, root, mode, "kind", "get", "nodes", "--name", name)
	if err != nil {
		return err
	}
	nodes := strings.Fields(string(data))
	if len(nodes) == 0 {
		return fmt.Errorf("no nodes found for kind cluster %s", name)
	}
	for _, node := range nodes {
		data, err := stackOutput(
			ctx,
			root,
			mode,
			"docker",
			"--context",
			"default",
			"inspect",
			"--format",
			"{{.State.Status}}",
			node,
		)
		if err != nil {
			return err
		}
		state := strings.TrimSpace(string(data))
		switch state {
		case "running":
		case "created", "exited":
			fmt.Printf("Starting kind node %s (%s)\n", node, state)
			if err := stackExecute(
				ctx,
				root,
				mode,
				os.Stdout,
				os.Stderr,
				"docker",
				"--context",
				"default",
				"start",
				node,
			); err != nil {
				return err
			}
		default:
			return fmt.Errorf("cannot start kind node %s in state %s", node, state)
		}
	}
	fmt.Printf("Waiting for the API of kind cluster %s\n", name)
	return waitAPI(ctx, root, kubeContext)
}

// prepareDevCluster starts k3s in the guest. Its first start creates the cluster.
func prepareDevCluster(ctx context.Context, root, kubeContext string) error {
	vm, err := newVM(root)
	if err != nil {
		return err
	}
	if err := vm.guest(ctx, os.Stdout, os.Stderr, "systemctl", "start", "k3s.service"); err != nil {
		return err
	}
	if err := installKubeconfig(ctx, root); err != nil {
		return err
	}
	fmt.Println("Waiting for the API of the k3s cluster")
	if err := waitAPI(ctx, root, kubeContext); err != nil {
		return err
	}
	return waitAddons(ctx, root, kubeContext)
}

func waitAPI(ctx context.Context, root, kubeContext string) error {
	return retry(ctx, 120*time.Second, 2*time.Second, func(ctx context.Context) error {
		return execute(
			ctx,
			root,
			"kubectl",
			"--context",
			kubeContext,
			"--request-timeout=5s",
			"get",
			"--raw=/readyz",
		)
	})
}

// waitAddons waits for existing components after a guest reboot. On first
// boot Helm installs the components that are still absent.
func waitAddons(ctx context.Context, root, kubeContext string) error {
	data, err := output(
		ctx,
		root,
		"kubectl",
		"--context",
		kubeContext,
		"-n",
		"kube-system",
		"get",
		"daemonset",
		"cilium",
		"--ignore-not-found",
		"-o",
		"name",
	)
	if err != nil {
		return err
	}
	if name := strings.TrimSpace(string(data)); name != "" {
		if err := execute(
			ctx,
			root,
			"kubectl",
			"--context",
			kubeContext,
			"wait",
			"--for=condition=Ready",
			"nodes",
			"--all",
			"--timeout=120s",
		); err != nil {
			return err
		}
		if err := execute(
			ctx,
			root,
			"kubectl",
			"--context",
			kubeContext,
			"-n",
			"kube-system",
			"rollout",
			"status",
			name,
			"--timeout=120s",
		); err != nil {
			return err
		}
	}
	data, err = output(
		ctx,
		root,
		"kubectl",
		"--context",
		kubeContext,
		"-n",
		"cert-manager",
		"get",
		"deployment",
		"cert-manager-webhook",
		"--ignore-not-found",
		"-o",
		"name",
	)
	if err != nil {
		return err
	}
	if name := strings.TrimSpace(string(data)); name != "" {
		if err := execute(
			ctx,
			root,
			"kubectl",
			"--context",
			kubeContext,
			"-n",
			"cert-manager",
			"rollout",
			"status",
			name,
			"--timeout=120s",
		); err != nil {
			return err
		}
		// A ready Deployment can precede working API-server admission calls.
		// Probe the webhook with a server-side dry run before Helm proceeds.
		issuer := `{"apiVersion":"cert-manager.io/v1","kind":"Issuer","metadata":{"name":"webshot-startup-check","namespace":"cert-manager"},"spec":{"selfSigned":{}}}`
		return retry(ctx, 120*time.Second, 2*time.Second, func(ctx context.Context) error {
			cmd := command(
				ctx,
				root,
				"kubectl",
				"--context",
				kubeContext,
				"--request-timeout=5s",
				"create",
				"--dry-run=server",
				"-f",
				"-",
			)
			cmd.Stdin = strings.NewReader(issuer)
			return cmd.Run()
		})
	}
	return nil
}

func startRegistry(ctx context.Context, root, mode string) error {
	if mode == "dev" {
		vm, err := newVM(root)
		if err != nil {
			return err
		}
		if err := vm.guest(ctx, os.Stdout, os.Stderr, "systemctl", "start", "docker-registry.service"); err != nil {
			return err
		}
	} else if err := compose(ctx, root, "up", "-d", "registry"); err != nil {
		return err
	}
	return registryReady(ctx)
}

func registryReady(ctx context.Context) error {
	return retry(ctx, 35*time.Second, time.Second, func(ctx context.Context) error {
		_, status, err := httpGet(ctx, "http://localhost:5001/v2/", nil)
		if err != nil {
			return err
		}
		if status != 200 {
			return fmt.Errorf("registry returned HTTP %d", status)
		}
		return nil
	})
}

type clusterKubeconfig struct {
	Clusters []struct {
		Cluster struct {
			CA string `yaml:"certificate-authority-data"`
		} `yaml:"cluster"`
	} `yaml:"clusters"`
	Users []struct {
		User struct {
			Certificate string `yaml:"client-certificate-data"`
			Key         string `yaml:"client-key-data"`
		} `yaml:"user"`
	} `yaml:"users"`
}

// installKubeconfig writes a named context that reaches k3s through the local
// SSH tunnel. It embeds the guest credentials before deleting the temp files.
func installKubeconfig(ctx context.Context, root string) error {
	if os.Getenv("KUBECONFIG") != "" {
		return fmt.Errorf("unset KUBECONFIG before starting dev; the VM context is stored in ~/.kube/config")
	}
	vm, err := newVM(root)
	if err != nil {
		return err
	}
	kubeContext, err := modeContext(root, "dev")
	if err != nil {
		return err
	}
	var stdout, stderr bytes.Buffer
	if err := vm.guest(ctx, &stdout, &stderr, "cat", "/etc/rancher/k3s/k3s.yaml"); err != nil {
		return fmt.Errorf("k3s kubeconfig: %w\n%s", err, &stderr)
	}
	var config clusterKubeconfig
	if err := yaml.Unmarshal(stdout.Bytes(), &config); err != nil {
		return err
	}
	if len(config.Clusters) != 1 || len(config.Users) != 1 {
		return fmt.Errorf("k3s kubeconfig must contain one cluster and one user")
	}
	work, err := os.MkdirTemp(vm.state, "kubeconfig.")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	for name, encoded := range map[string]string{
		"ca":   config.Clusters[0].Cluster.CA,
		"cert": config.Users[0].User.Certificate,
		"key":  config.Users[0].User.Key,
	} {
		if encoded == "" {
			return fmt.Errorf("k3s kubeconfig has no %s", name)
		}
		data, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(work, name), data, 0600); err != nil {
			return err
		}
	}
	dir, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	path := filepath.Join(dir, ".kube/config")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	for _, args := range [][]string{
		{
			"set-cluster",
			kubeContext,
			fmt.Sprintf("--server=https://127.0.0.1:%d", vm.settings.APIPort),
			"--certificate-authority=" + filepath.Join(work, "ca"),
			"--embed-certs",
		},
		{
			"set-credentials",
			kubeContext,
			"--client-certificate=" + filepath.Join(work, "cert"),
			"--client-key=" + filepath.Join(work, "key"),
			"--embed-certs",
		},
		{"set-context", kubeContext, "--cluster=" + kubeContext, "--user=" + kubeContext},
	} {
		if _, err := output(ctx, root, append([]string{"kubectl", "--kubeconfig", path, "config"}, args...)...); err != nil {
			return err
		}
	}
	return os.Chmod(path, 0600)
}
