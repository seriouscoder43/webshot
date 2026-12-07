package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/seriouscoder43/webshot/internal/certificates"
	"github.com/seriouscoder43/webshot/internal/config"
	"github.com/seriouscoder43/webshot/internal/egress"
	"github.com/seriouscoder43/webshot/internal/link"
	"github.com/seriouscoder43/webshot/internal/store"
)

type Config struct {
	Listen        string            `yaml:"listen"`
	DSNFile       string            `yaml:"shared_state_dsn_file"`
	CACert        string            `yaml:"ca_cert"`
	CAKey         string            `yaml:"ca_key"`
	UpstreamCA    string            `yaml:"upstream_ca"`
	AllowlistOnly bool              `yaml:"allowlist_only"`
	HTTPSOnly     bool              `yaml:"https_only"`
	URLBytesMax   int               `yaml:"url_bytes_max"`
	SizeMiB       int64             `yaml:"size_limit_mib"`
	NetworkRatio  int64             `yaml:"network_ratio"`
	Fixtures      map[string]string `yaml:"fixtures"`
}

func run() error {
	path := flag.String(
		"config",
		"/config/egress.yaml",
		"gateway YAML configuration",
	)
	flag.Parse()
	var s Config
	if err := config.DecodeFile(*path, &s); err != nil {
		return err
	}

	if s.Listen == "" || s.DSNFile == "" || s.SizeMiB <= 0 || s.SizeMiB > 1024 || s.NetworkRatio <= 0 || s.NetworkRatio > 1000 {
		return fmt.Errorf("invalid gateway limits or endpoints")
	}

	if err := link.Init(s.URLBytesMax); err != nil {
		return err
	}

	for k, v := range s.Fixtures {
		if err := egress.ValidateFixture(k, v); err != nil {
			return err
		}
	}

	ca, err := certificates.Load(s.CACert, s.CAKey, true)
	if err != nil {
		return err
	}

	cert, err := x509.ParseCertificate(ca.Certificate[0])
	if err != nil {
		return err
	}

	if !cert.IsCA || time.Now().After(cert.NotAfter) {
		return fmt.Errorf("valid signing CA required")
	}

	var roots *x509.CertPool

	if s.UpstreamCA != "" {
		// Extend trust for upstream HTTPS independently of the CA used to
		// present certificates to capture workers.
		roots, err = x509.SystemCertPool()
		if err != nil {
			return err
		}

		b, err := os.ReadFile(s.UpstreamCA)
		if err != nil {
			return err
		}

		if !roots.AppendCertsFromPEM(b) {
			return fmt.Errorf("invalid upstream CA")
		}
	}

	ctx, cancel := signal.NotifyContext(
		context.Background(),
		syscall.SIGINT,
		syscall.SIGTERM,
	)
	defer cancel()

	dsn, err := config.ReadCredential(s.DSNFile)
	if err != nil {
		return err
	}

	pc, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return err
	}

	pc.MaxConns = 8
	pc.ConnConfig.ConnectTimeout = 5 * time.Second
	db, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		return err
	}

	defer db.Close()

	if err = db.Ping(ctx); err != nil {
		return err
	}

	if err := store.CheckSchema(ctx, db, store.SharedSchemaVersion); err != nil {
		return err
	}

	c := config.Config{
		AllowlistOnly: s.AllowlistOnly,
		HTTPSOnly:     s.HTTPSOnly,
		URLBytesMax:   s.URLBytesMax,
		Crawler: config.Crawler{
			SizeLimitBytes: s.SizeMiB << 20,
			NetworkRatio:   s.NetworkRatio,
		},
	}
	g := &egress.Gateway{
		Config: c,
		DB:     &store.Store{Shared: db},
		CA:     ca,
		LoadCA: func() (tls.Certificate, error) {
			return certificates.Load(
				s.CACert,
				s.CAKey,
				true,
			)
		},
		Instance: uuid.New().String(),
		Roots:    roots,
		Fixtures: s.Fixtures,
	}
	server := &http.Server{
		Addr: s.Listen,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, err := certificates.Load(s.CACert, s.CAKey, true); err != nil {
				http.Error(w, "CA unavailable", 503)
				return
			}

			// Match readiness only for origin-form requests. A browser fetching
			// the same path through the proxy still goes through policy.
			if r.URL.Path == "/health/ready" && r.Method == "GET" && r.URL.Host == "" {
				w.WriteHeader(200)
				return
			}

			g.ServeHTTP(w, r)
		}),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       75 * time.Second,
		WriteTimeout:      75 * time.Second,
		IdleTimeout:       5 * time.Second,
		MaxHeaderBytes:    65536,
	}
	go func() {
		<-ctx.Done()
		_ = server.Close()
	}()
	err = server.ListenAndServe()
	if err == http.ErrServerClosed {
		return nil
	}

	return err
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
