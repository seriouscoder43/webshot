package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/seriouscoder43/webshot/internal/config"
	"github.com/seriouscoder43/webshot/internal/daemon"
	"github.com/seriouscoder43/webshot/internal/storage"
	"github.com/seriouscoder43/webshot/internal/telemetry"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace/noop"
)

func main() {
	path := flag.String(
		"config",
		"",
		"YAML configuration file",
	)
	initStorage := flag.Bool(
		"init-storage",
		false,
		"initialize development S3 bucket and CORS, then exit",
	)
	flag.Parse()
	slog.SetDefault(slog.New(telemetry.LogHandler{Handler: slog.NewJSONHandler(os.Stderr, nil)}))
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
		slog.Error("tracing error", "error", err)
	}))
	if *path == "" {
		fmt.Fprintln(os.Stderr, "-config is required")
		os.Exit(2)
	}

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

	if *initStorage {
		// Bucket and CORS initialization runs as a bounded bootstrap command.
		ctx, stop := context.WithTimeout(ctx, 30*time.Second)
		defer stop()

		var objects *storage.Client
		objects, err = storage.New(
			ctx,
			c,
			noop.NewTracerProvider().Tracer("bootstrap"),
		)
		if err == nil {
			err = objects.EnsureBucket(ctx)
		}
	} else {
		err = daemon.Run(ctx, c)
	}

	if err != nil {
		slog.Error(
			"webshotd failed",
			"error",
			err,
		)
		os.Exit(1)
	}
}
