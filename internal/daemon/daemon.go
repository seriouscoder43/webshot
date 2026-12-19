// Package daemon starts webshotd and manages its shutdown.
package daemon

import (
	"context"
	"crypto/tls"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/seriouscoder43/webshot/internal/capture"
	"github.com/seriouscoder43/webshot/internal/certificates"
	"github.com/seriouscoder43/webshot/internal/config"
	"github.com/seriouscoder43/webshot/internal/kube"
	"github.com/seriouscoder43/webshot/internal/link"
	"github.com/seriouscoder43/webshot/internal/remote"
	"github.com/seriouscoder43/webshot/internal/service"
	"github.com/seriouscoder43/webshot/internal/storage"
	"github.com/seriouscoder43/webshot/internal/store"
	"github.com/seriouscoder43/webshot/internal/telemetry"
)

type Ready struct {
	Public string `json:"public"`
	Admin  string `json:"admin"`
}

// Run owns the API listeners, capture dispatcher, and tracing until the
// context ends or a listener fails.
func Run(ctx context.Context, c config.Config) error {
	if err := link.Init(c.URLBytesMax); err != nil {
		return err
	}

	captureConfig, err := capture.LoadConfig(c.CaptureConfig)
	if err != nil {
		return err
	}

	cluster, err := kube.New(captureConfig)
	if err != nil {
		return err
	}

	if err := os.MkdirAll(c.StateDir, 0700); err != nil {
		return err
	}

	provider, err := telemetry.New(ctx, c)
	if err != nil {
		return err
	}

	defer func() {
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		if err := provider.Shutdown(shutdown); err != nil {
			slog.Error("flush tracing", "error", err)
		}
	}()

	tracer := provider.Tracer("github.com/seriouscoder43/webshot")
	slog.Info(
		"tracing configured",
		"enabled",
		c.Tracing.Enabled,
		"sample_ratio",
		c.Tracing.SampleRatio,
	)
	db, err := store.Open(ctx, c, tracer)
	if err != nil {
		return err
	}

	defer db.Close()

	objects := storage.New(c, tracer)
	if err := waitForCredentials(ctx, objects); err != nil {
		return err
	}

	lifetime, cancel := context.WithCancel(ctx)
	defer cancel()

	runner := &remote.Runner{
		Config:        c,
		CaptureConfig: captureConfig,
		DB:            db,
		Kube:          cluster,
	}
	svc := service.New(
		lifetime,
		c,
		db,
		objects,
		runner,
		tracer,
	)
	defer svc.Stop()

	public, admin := svc.Handlers()
	handlers := []http.Handler{
		public,
		withReadiness(admin, captureConfig, objects),
		runner.Handler(),
	}
	var servers []*http.Server
	var listeners []net.Listener
	defer func() {
		for _, s := range servers {
			_ = s.Close()
		}

		for _, l := range listeners {
			_ = l.Close()
		}
	}()

	for i, address := range []string{
		c.Listen,
		c.AdminListen,
		captureConfig.ProtocolListen,
	} {
		l, err := net.Listen("tcp", address)
		if err != nil {
			return err
		}

		listeners = append(listeners, l)
		servers = append(
			servers,
			&http.Server{
				Handler:           handlers[i],
				ReadHeaderTimeout: 5 * time.Second,
				ReadTimeout:       65 * time.Second,
				WriteTimeout:      65 * time.Second,
				IdleTimeout:       60 * time.Second,
				MaxHeaderBytes:    65536,
			},
		)
	}

	// Publish the actual bound addresses, including ephemeral test ports.
	readyPath := filepath.Join(c.StateDir, "ready.json")
	defer os.Remove(readyPath)

	b, _ := json.Marshal(
		Ready{
			Public: listeners[0].Addr().String(),
			Admin:  listeners[1].Addr().String(),
		},
	)

	if err = os.WriteFile(
		readyPath,
		b,
		0600,
	); err != nil {
		return err
	}

	failed := make(chan error, 3)

	for i, s := range servers {
		go func() {
			var err error

			if i == 2 {
				s.TLSConfig = &tls.Config{
					MinVersion: tls.VersionTLS12,
					GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
						// Pick up projected Secret rotation on each handshake.
						cert, err := certificates.Load(
							captureConfig.TLSCert,
							captureConfig.TLSKey,
							false,
						)
						return &cert, err
					},
				}
				err = s.ServeTLS(listeners[i], "", "")
			} else {
				err = s.Serve(listeners[i])
			}

			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				failed <- err
			}
		}()
	}

	slog.Info(
		"webshotd ready",
		"public",
		listeners[0].Addr(),
		"admin",
		listeners[1].Addr(),
	)

	select {
	case <-ctx.Done():
	case err = <-failed:
		cancel()
	}

	shutdown, cancelShutdown := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelShutdown()

	for _, s := range servers {
		if e := s.Shutdown(shutdown); e != nil {
			slog.Warn(
				"HTTP shutdown",
				"error",
				e,
			)
		}
	}

	if err != nil {
		return fmt.Errorf("HTTP server: %w", err)
	}

	return nil
}
