// Package daemon is the composition root for webshotd.
package daemon

import (
	"context"
	"crypto/tls"
	"encoding/json/v2"
	"errors"
	"fmt"
	"github.com/seriouscoder43/webshot/internal/certificates"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/seriouscoder43/webshot/internal/capture"
	"github.com/seriouscoder43/webshot/internal/config"
	"github.com/seriouscoder43/webshot/internal/kube"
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

// Run owns the API listeners, capture dispatcher, credential refresh, and
// tracing until the context ends or a listener fails.
func Run(ctx context.Context, c config.Config) error {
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

	objects, err := storage.New(ctx, c, tracer)
	if err != nil {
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

	refreshDone := make(chan struct{})
	go func() {
		defer close(refreshDone)

		objects.RefreshLoop(lifetime)
	}()
	defer func() {
		cancel()
		<-refreshDone
	}()

	handlers := []http.Handler{}
	public, admin := svc.Handlers()
	readiness := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/health/ready" {
				// Require readable current TLS material before the admin
				// handler checks both database pools.
				if _, err := certificates.Load(
					captureConfig.TLSCert,
					captureConfig.TLSKey,
					false,
				); err != nil {
					http.Error(w, "TLS unavailable", 503)
					return
				}

				if _, err := certificates.PublicCA(captureConfig.EgressCA); err != nil {
					http.Error(w, "egress trust unavailable", 503)
					return
				}
			}

			next.ServeHTTP(w, r)
		})
	}
	admin = readiness(admin)
	handlers = append(
		handlers,
		public,
		admin,
		runner.Handler(),
	)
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
