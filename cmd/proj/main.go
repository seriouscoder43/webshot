// proj runs repository build and deployment workflows through ordinary tools.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintln(os.Stderr, err)
		if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() > 0 {
			os.Exit(exit.ExitCode())
		}
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: go run ./cmd/proj COMMAND [OPTIONS]")
	}
	if args[0] == "static-binaries" {
		return staticBinaries(args[1:])
	}
	if args[0] == "--help" || args[0] == "-h" || args[0] == "help" {
		fmt.Println("Usage: go run ./cmd/proj COMMAND [OPTIONS]")
		fmt.Println("Commands: build, vm-build, vm, kubeconfig, forward, cluster, ci-docker,")
		fmt.Println("          registry, publish, image-values, publish-images, clean, logs, up, down, check, test,")
		fmt.Println("          benchmark, vulncheck, update")
		return nil
	}

	root, err := repoRoot()
	if err != nil {
		return err
	}
	if args[0] == "vm" {
		return vmCommand(ctx, root, args[1:])
	}
	if args[0] == "benchmark" {
		return benchmarkCommand(ctx, root, args[1:])
	}
	if args[0] == "forward" {
		return forwardCommand(ctx, root, args[1:])
	}
	if args[0] == "publish-images" {
		return publishImages(ctx, args[1:])
	}

	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	mode := flags.String("mode", "dev", "deployment mode: dev, ci, prod")
	policy := flags.String("policy", "", "pinned Skopeo trust policy")
	image := flags.String("image", "", "image to publish")
	apply := flags.Bool("apply", false, "remove the previewed images")
	failFast := flags.Bool("fail-fast", false, "stop tests after the first failure")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected arguments: %v", flags.Args())
	}
	if *mode != "dev" && *mode != "ci" && *mode != "prod" {
		return fmt.Errorf("invalid deployment mode %q", *mode)
	}

	switch args[0] {
	case "build":
		return buildImages(ctx, root)
	case "vm-build":
		return buildVM(ctx, root)
	case "kubeconfig":
		return installKubeconfig(ctx, root)
	case "cluster":
		return prepareCluster(ctx, root, *mode)
	case "ci-docker":
		return checkCIDocker(ctx, root)
	case "registry":
		return startRegistry(ctx, root, *mode)
	case "publish":
		return publishImage(ctx, root, *image, *policy)
	case "image-values":
		return writeImageValues(ctx, root)
	case "clean":
		return cleanImages(ctx, root, *policy, *apply)
	case "logs":
		return daemonLogs(ctx, root, *mode)
	case "up":
		return stackUp(ctx, root, *mode)
	case "down":
		return devDown(ctx, root)
	case "update":
		return update(ctx, root)
	case "check":
		return check(ctx, root)
	case "test":
		return testStack(ctx, root, *mode, *failFast)
	case "vulncheck":
		return vulncheck(ctx, root, *mode == "ci")
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
}
