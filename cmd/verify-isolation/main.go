// verify-isolation checks capture nodes or waits for all designated nodes to become eligible.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/seriouscoder43/webshot/internal/isolation"
)

func main() {
	path := flag.String(
		"config",
		"/verification/settings.yaml",
		"verification configuration",
	)
	mode := flag.String(
		"mode",
		"controller",
		"controller (verify nodes continuously) or wait (wait for all designated nodes to pass)",
	)
	flag.Parse()
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	var err error
	switch *mode {
	case "controller":
		err = isolation.Run(ctx, *path)
	case "wait":
		bounded, stop := context.WithTimeout(ctx, 8*time.Minute)
		defer stop()
		err = isolation.Wait(bounded, *path)
	default:
		err = fmt.Errorf("unknown verification mode: %s", *mode)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
