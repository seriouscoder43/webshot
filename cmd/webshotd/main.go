package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/seriouscoder43/webshot/internal/config"
	"github.com/seriouscoder43/webshot/internal/daemon"
	"github.com/seriouscoder43/webshot/internal/telemetry"
	"go.opentelemetry.io/otel"
)

func main() {
	path := flag.String(
		"config",
		"config/dev.toml",
		"TOML configuration file",
	)
	flag.Parse()
	slog.SetDefault(slog.New(telemetry.LogHandler{Handler: slog.NewJSONHandler(os.Stderr, nil)}))
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
		slog.Error("tracing error", "error", err)
	}))
	c, err := config.Load(*path)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	ctx, cancel := signal.NotifyContext(
		context.Background(),
		syscall.SIGINT,
		syscall.SIGTERM,
	)
	defer cancel()
	if err = daemon.Run(ctx, c); err != nil {
		slog.Error(
			"webshotd failed",
			"error",
			err,
		)
		os.Exit(1)
	}
}
