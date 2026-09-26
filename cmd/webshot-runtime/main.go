package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	stack "github.com/seriouscoder43/webshot/internal/runtime"
	"github.com/seriouscoder43/webshot/internal/sandbox"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	if len(os.Args) < 2 {
		return fmt.Errorf(
			"usage: webshot-runtime up|down|status|logs|migrate|baseline|delegate [options]",
		)
	}

	action := os.Args[1]
	if action == "delegate" {
		args := os.Args[2:]
		if len(args) > 0 && args[0] == "--" {
			args = args[1:]
		}

		if len(args) == 0 {
			return fmt.Errorf("delegate requires a command")
		}

		if _, err := sandbox.PrepareRoot(); err != nil {
			return err
		}

		bin, err := exec.LookPath(args[0])
		if err != nil {
			return err
		}

		return syscall.Exec(
			bin,
			args,
			os.Environ(),
		)
	}

	var o stack.Options
	f := flag.NewFlagSet(action, flag.ContinueOnError)
	f.StringVar(
		&o.Config,
		"config",
		"config/dev.toml",
		"source TOML configuration",
	)
	f.StringVar(
		&o.State,
		"state",
		"/tmp/webshot/dev",
		"absolute runtime state directory",
	)
	f.StringVar(
		&o.Binary,
		"binary",
		"build/bin/webshotd",
		"service executable",
	)
	f.StringVar(
		&o.Assets,
		"assets",
		"",
		"runtime assets directory",
	)
	f.StringVar(
		&o.Closure,
		"browser-closure",
		"",
		"Chromium closure file",
	)
	f.StringVar(
		&o.Fontconfig,
		"fontconfig",
		"",
		"Chromium fontconfig file",
	)
	f.StringVar(
		&o.S3Config,
		"s3-config",
		"seaweedfs/s3_config.json",
		"SeaweedFS credentials configuration",
	)
	f.StringVar(
		&o.Root,
		"cgroup-root",
		"",
		"delegated browser cgroup root",
	)
	f.BoolVar(
		&o.InfraOnly,
		"infra-only",
		false,
		"start test dependencies without the service",
	)
	if err := f.Parse(os.Args[2:]); err != nil {
		return err
	}

	if f.NArg() != 0 {
		return fmt.Errorf("unexpected arguments: %v", f.Args())
	}

	ctx, cancel := signal.NotifyContext(
		context.Background(),
		syscall.SIGINT,
		syscall.SIGTERM,
	)
	defer cancel()

	switch action {
	case "up":
		return o.Up(ctx)
	case "down":
		ctx, stop := context.WithTimeout(ctx, 60*time.Second)
		defer stop()
		return o.Down(ctx)
	case "status":
		return o.Status(ctx)
	case "logs":
		return o.Logs(os.Stdout)
	case "migrate", "baseline":
		return o.Migrate(ctx, action)
	default:
		return fmt.Errorf("unknown action %q", action)
	}
}
