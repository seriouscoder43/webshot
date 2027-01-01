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
	name, args := args[0], args[1:]
	switch name {
	case "--help", "-h", "help":
		if err := parseOptions(flag.NewFlagSet("help", flag.ContinueOnError), args); err != nil {
			return err
		}
		fmt.Println("Usage: go run ./cmd/proj COMMAND [OPTIONS]")
		fmt.Println("Commands: build, vm-build, vm, kubeconfig, forward, cluster, ci-docker,")
		fmt.Println("          registry, publish, image-values, publish-images, clean, logs, up, down, check, test,")
		fmt.Println("          benchmark, vulncheck, update")
		return nil
	case "static-binaries":
		return staticBinaries(args)
	case "publish-images":
		return publishImages(ctx, args)
	}

	root, err := repoRoot()
	if err != nil {
		return err
	}

	noOptions := func(task func(context.Context, string) error) error {
		if err := parseOptions(flag.NewFlagSet(name, flag.ContinueOnError), args); err != nil {
			return err
		}
		return task(ctx, root)
	}
	withMode := func(task func(context.Context, string, string) error, modes ...string) error {
		flags := flag.NewFlagSet(name, flag.ContinueOnError)
		mode, err := parseMode(flags, args, modes...)
		if err != nil {
			return err
		}
		return task(ctx, root, mode)
	}
	switch name {
	case "build":
		return noOptions(buildImages)
	case "vm-build":
		return noOptions(buildVM)
	case "vm":
		return vmCommand(ctx, root, args)
	case "kubeconfig":
		return noOptions(installKubeconfig)
	case "forward":
		return forwardCommand(ctx, root, args)
	case "cluster":
		return withMode(prepareCluster, "dev", "ci")
	case "ci-docker":
		return noOptions(checkCIDocker)
	case "registry":
		return withMode(startRegistry, "dev", "ci")
	case "publish":
		flags := flag.NewFlagSet(name, flag.ContinueOnError)
		image := flags.String("image", "", "image to publish")
		policy := flags.String("policy", "", "pinned Skopeo trust policy")
		if err := parseOptions(flags, args); err != nil {
			return err
		}
		return publishImage(ctx, root, *image, *policy)
	case "image-values":
		return noOptions(writeImageValues)
	case "clean":
		flags := flag.NewFlagSet(name, flag.ContinueOnError)
		policy := flags.String("policy", "", "pinned Skopeo trust policy")
		apply := flags.Bool("apply", false, "remove the previewed images")
		if err := parseOptions(flags, args); err != nil {
			return err
		}
		return cleanImages(ctx, root, *policy, *apply)
	case "logs":
		return withMode(daemonLogs, "dev", "ci", "prod")
	case "up":
		return withMode(stackUp, "dev", "ci", "prod")
	case "down":
		return noOptions(devDown)
	case "update":
		return noOptions(update)
	case "check":
		return noOptions(check)
	case "test":
		flags := flag.NewFlagSet(name, flag.ContinueOnError)
		failFast := flags.Bool("fail-fast", false, "stop tests after the first failure")
		mode, err := parseMode(flags, args, "dev", "ci")
		if err != nil {
			return err
		}
		return testStack(ctx, root, mode, *failFast)
	case "benchmark":
		return benchmarkCommand(ctx, root, args)
	case "vulncheck":
		flags := flag.NewFlagSet(name, flag.ContinueOnError)
		mode, err := parseMode(flags, args, "dev", "ci")
		if err != nil {
			return err
		}
		return vulncheck(ctx, root, mode == "ci")
	default:
		return fmt.Errorf("unknown command %q", name)
	}
}
