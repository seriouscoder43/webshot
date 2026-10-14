package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

func buildImages(ctx context.Context, root string) error {
	lock, err := lockFile(ctx, filepath.Join(root, "build/dev/registry.lock"))
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := os.MkdirAll(filepath.Join(root, "build/images"), 0700); err != nil {
		return err
	}
	if err := execute(
		ctx,
		root,
		"nix-build",
		"deploy/build.nix",
		"-A",
		"imageBundle",
		"--out-link",
		"build/images/result",
	); err != nil {
		return err
	}
	link := filepath.Join(root, "build/images/paths.json")
	if err := os.Remove(link); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.Symlink("result/paths.json", link)
}

func buildVM(ctx context.Context, root string) error {
	if err := os.MkdirAll(filepath.Join(root, "build/dev/vm"), 0700); err != nil {
		return err
	}
	return execute(
		ctx,
		root,
		"nix-build",
		"deploy/build.nix",
		"-A",
		"devVM",
		"--out-link",
		"build/dev/vm/result",
	)
}

func modeContext(root, mode string) (string, error) {
	var settings struct {
		Context string `yaml:"kubeContext"`
	}
	if err := readYAML(filepath.Join(root, "deploy/values", mode+".yaml"), &settings); err != nil {
		return "", err
	}
	if settings.Context == "" {
		return "", fmt.Errorf("%s requires an explicit Kubernetes context", mode)
	}
	return settings.Context, nil
}

func clusterName(root string) (string, error) {
	var settings struct {
		Name string `yaml:"name"`
	}
	if err := readYAML(filepath.Join(root, "deploy/cluster/kind.yaml"), &settings); err != nil {
		return "", err
	}
	if settings.Name == "" {
		return "", fmt.Errorf("kind requires an explicit cluster name")
	}
	return settings.Name, nil
}

func daemonLogs(ctx context.Context, root, mode string) error {
	data, err := output(ctx, root, "helmfile", "-e", mode, "build")
	if err != nil {
		return err
	}
	var settings struct {
		Context string `yaml:"kubeContext"`
	}
	if err := yaml.Unmarshal(data, &settings); err != nil {
		return err
	}
	if settings.Context == "" {
		return fmt.Errorf("Helmfile returned no Kubernetes context")
	}
	for _, program := range []string{"webshotd", "egressd"} {
		if err := execute(
			ctx,
			root,
			"kubectl",
			"--context",
			settings.Context,
			"-n",
			"webshot",
			"logs",
			"-l",
			"program="+program,
			"--tail=100",
		); err != nil {
			return err
		}
	}
	return nil
}

func stackUp(ctx context.Context, root, mode string) error {
	if err := execute(ctx, root, "helmfile", "-e", mode, "sync"); err != nil {
		return err
	}
	if mode == "dev" {
		return forwardCommand(ctx, root, []string{"start"})
	}
	return nil
}

func devDown(ctx context.Context, root string) error {
	if err := forwardCommand(ctx, root, []string{"stop"}); err != nil {
		return err
	}
	name, err := clusterName(root)
	if err != nil {
		return err
	}
	vm, err := newVM(root)
	if err != nil {
		return err
	}
	return vm.guest(ctx, os.Stdout, os.Stderr, "kind", "delete", "cluster", "--name", name)
}

func goRace(ctx context.Context, root string, args ...string) error {
	cmd := command(ctx, root, append([]string{"go"}, args...)...)
	withoutEnv(cmd, "CGO_ENABLED")
	cmd.Env = append(cmd.Env, "CGO_ENABLED=1")
	return cmd.Run()
}

func check(ctx context.Context, root string) error {
	data, err := output(
		ctx,
		root,
		"gofmt",
		"-l",
		"cmd",
		"internal",
		"integration",
		"deploy/deployment_test.go",
		"sql/embed.go",
	)
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(data))) != 0 {
		return fmt.Errorf("gofmt required:\n%s", data)
	}
	if err := execute(ctx, root, "go", "vet", "./..."); err != nil {
		return err
	}
	return goRace(ctx, root, "test", "-race", "./...")
}

func testStack(ctx context.Context, root, mode string, failFast bool) (err error) {
	if mode != "dev" && mode != "ci" {
		return fmt.Errorf("tests require dev or ci mode")
	}
	if mode == "dev" {
		if err := forwardCommand(ctx, root, []string{"stop"}); err != nil {
			return err
		}
		defer func() {
			restore, cancel := context.WithTimeout(context.Background(), 40*time.Second)
			defer cancel()
			err = errors.Join(err, forwardCommand(restore, root, []string{"start"}))
		}()
	}
	args := []string{"test", "-count=1", "-race", "-tags", "integration,browserintegration"}
	if failFast {
		args = append(args, "-failfast")
	}
	if mode == "dev" {
		return goRace(ctx, root, append(args, "./...", "-timeout", "15m")...)
	}
	if err := goRace(
		ctx,
		root,
		append(args, "./cmd/...", "./internal/...", "./deploy", "./sql", "-timeout", "15m")...,
	); err != nil {
		return err
	}
	kubeContext, err := modeContext(root, mode)
	if err != nil {
		return err
	}
	return goRace(
		ctx,
		root,
		append(args, "./integration", "-timeout", "15m", "-args", "-browser-context", kubeContext)...,
	)
}
