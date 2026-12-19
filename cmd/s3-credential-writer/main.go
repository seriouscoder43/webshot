// s3-credential-writer exchanges a projected ServiceAccount token for expiring S3 credentials.
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/seriouscoder43/webshot/internal/config"
	"github.com/seriouscoder43/webshot/internal/storage/credentialfile"
)

func main() {
	path := flag.String("config", "/s3-writer/writer.yaml", "credential issuer configuration file")
	identity := flag.String("identity-file", "/s3-identity/token", "projected ServiceAccount token file")
	output := flag.String("output", credentialfile.Path, "S3 credential file to replace")
	flag.Parse()

	if err := run(*path, *identity, *output); err != nil {
		slog.Error("S3 credential writer failed", "error", err)
		os.Exit(1)
	}
}

func run(path, identityPath, outputPath string) error {
	if !filepath.IsAbs(identityPath) || !filepath.IsAbs(outputPath) {
		return errors.New("token and credential file paths must be absolute")
	}
	var settings issuerConfig
	if err := config.DecodeFile(path, &settings); err != nil {
		return err
	}
	if err := settings.validate(); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	transport := http.DefaultTransport.(*http.Transport).Clone()
	defer transport.CloseIdleConnections()
	transport.Proxy = nil
	client := &http.Client{
		Transport: transport,
		Timeout:   10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	retry := 5 * time.Second
	for ctx.Err() == nil {
		var delay time.Duration
		expiry, err := settings.refresh(ctx, client, identityPath, outputPath)
		if err != nil {
			slog.Warn("S3 credential renewal failed", "error", err)
			delay = retry/2 + rand.N(retry/2)
			retry = min(retry*2, 30*time.Second)
		} else {
			slog.Info("published S3 credentials", "expires", expiry)
			delay = renewalDelay(expiry, time.Now())
			retry = 5 * time.Second
		}

		select {
		case <-ctx.Done():
			return nil
		case <-time.After(delay):
		}
	}
	return nil
}

func renewalDelay(expiry, now time.Time) time.Duration {
	remaining := max(expiry.Sub(now), 0)
	margin := 5 * time.Minute
	if remaining <= margin {
		return remaining / 2
	}
	return remaining - margin
}
