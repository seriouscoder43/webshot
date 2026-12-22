package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// buildImages updates the rooted bundle under the same lock used by
// image pushes and cleanup, which read source metadata from the bundle.
func buildImages(ctx context.Context, root string) error {
	lock, err := lockFile(ctx, filepath.Join(root, "build/dev/registry.lock"))
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := os.MkdirAll(filepath.Join(root, "build/images"), 0700); err != nil {
		return err
	}
	if err := nixBuild(ctx, root, "imageBundle", "build/images/bundle"); err != nil {
		return err
	}
	link := filepath.Join(root, "build/images/paths.json")
	if err := os.Remove(link); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.Symlink("bundle/paths.json", link)
}

func buildVM(ctx context.Context, root string) error {
	if err := os.MkdirAll(filepath.Join(root, "build/dev/vm"), 0700); err != nil {
		return err
	}
	return nixBuild(ctx, root, "devVM", "build/dev/vm/runner")
}

// Collectors such as nh clean remove GC roots of links named result, so the
// links use other names.
func nixBuild(ctx context.Context, root, attribute, link string) error {
	if err := execute(
		ctx,
		root,
		"nix-build",
		"deploy/build.nix",
		"-A",
		attribute,
		"--out-link",
		link,
	); err != nil {
		return err
	}
	return rootBuildInputs(ctx, root, link)
}

// rootBuildInputs roots every build input of the link's output that is already
// in the store, as one store file that references them. An out-link alone roots
// only the runtime closure, so a collection would otherwise remove the
// toolchains needed by the next changed build.
func rootBuildInputs(ctx context.Context, root, link string) error {
	target, err := filepath.EvalSymlinks(filepath.Join(root, link))
	if err != nil {
		return err
	}
	data, err := output(ctx, root, "nix-store", "--query", "--deriver", target)
	if err != nil {
		return err
	}
	deriver := strings.TrimSpace(string(data))
	if !strings.HasSuffix(deriver, ".drv") {
		return fmt.Errorf("%s has no known derivation", target)
	}
	data, err = output(ctx, root, "nix-store", "--query", "--requisites", "--include-outputs", deriver)
	if err != nil {
		return err
	}
	var paths []string
	for path := range strings.Lines(string(data)) {
		path = strings.TrimSpace(path)
		if path != "" && !strings.HasSuffix(path, ".drv") {
			paths = append(paths, path)
		}
	}
	work, err := os.MkdirTemp(filepath.Dir(filepath.Join(root, link)), ".build-inputs.")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	list := filepath.Join(work, "paths")
	if err := os.WriteFile(list, []byte(strings.Join(paths, "\n")), 0600); err != nil {
		return err
	}
	data, err = output(
		ctx,
		root,
		"nix-instantiate",
		"--read-write-mode",
		"--eval",
		"--json",
		"--argstr",
		"list",
		list,
		"--expr",
		`{list}: builtins.toFile "webshot-build-inputs" (builtins.concatStringsSep "\n" (map (path: toString (builtins.storePath path)) (builtins.filter builtins.isString (builtins.split "\n" (builtins.readFile list)))))`,
	)
	if err != nil {
		return err
	}
	var inputs string
	if err := json.Unmarshal(data, &inputs); err != nil {
		return err
	}
	_, err = output(ctx, root, "nix-store", "--realise", "--add-root", link+"-inputs", inputs)
	return err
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
	vm, err := newVM(root)
	if err != nil {
		return err
	}
	return vm.guest(ctx, os.Stdout, os.Stderr, "webshot-cluster-delete")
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
		// Browser fixtures need the SeaweedFS S3 port used by the managed forwards.
		// Restore the forwards even when the test context has ended.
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
	// Peak RSS belongs to the whole test process. Isolate each workload
	// from race instrumentation and other tests.
	for _, flags := range [][]string{
		nil, // Repeated bursts at the production capture size.
		{"-args", "-load-queued", "36"},
		{"-args", "-load-profile", "dev", "-load-waves", "1", "-load-concurrency", "8"},
	} {
		load := []string{"go", "test", "-count=1", "-tags", "integration,loadtest", "-run", "^TestCaptureLoad$", "-v", "./integration"}
		if err := execute(ctx, root, append(load, flags...)...); err != nil {
			return err
		}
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
