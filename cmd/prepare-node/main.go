package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"github.com/seriouscoder43/webshot/internal/nodeprofile"
)

func run() error {
	path := flag.String("profile", "/profile/security.json", "reviewed seccomp profile")
	hash := flag.String("sha256", "", "expected profile digest")
	directory := flag.String("directory", "/host-seccomp", "mounted Webshot seccomp directory")
	listen := flag.String("listen", ":8080", "readiness listener")
	flag.Parse()
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		return fmt.Errorf("unsupported capture architecture: %s", runtime.GOARCH)
	}
	p, err := nodeprofile.Load(*path, *hash)
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	server := &http.Server{
		Addr:              *listen,
		ReadHeaderTimeout: 5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/ready" {
				http.NotFound(w, r)
				return
			}
			// Readiness reflects the profile currently on disk. The
			// verifier separately checks whether the node is eligible.
			if err := p.Check(*directory); err != nil {
				http.Error(w, "profile is not installed correctly", http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusOK)
		}),
	}
	errors := make(chan error, 1)
	go func() { errors <- server.ListenAndServe() }()
	defer server.Close()
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		if err := p.Install(*directory); err != nil {
			slog.Error("profile installation failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case err := <-errors:
			return err
		case <-ticker.C:
		}
	}
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
