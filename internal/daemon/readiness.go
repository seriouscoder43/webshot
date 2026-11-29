package daemon

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/seriouscoder43/webshot/internal/capture"
	"github.com/seriouscoder43/webshot/internal/certificates"
	"github.com/seriouscoder43/webshot/internal/storage"
)

func waitForCredentials(ctx context.Context, objects *storage.Client) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()

	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	for {
		err := objects.CheckCredentials(ctx)
		if err == nil {
			return nil
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for S3 credentials: %w", errors.Join(err, ctx.Err()))
		case <-ticker.C:
		}
	}
}

func withReadiness(next http.Handler, c capture.Config, objects *storage.Client) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health/ready" {
			if err := objects.CheckCredentials(r.Context()); err != nil {
				http.Error(w, "S3 credentials unavailable", http.StatusServiceUnavailable)
				return
			}

			// Check the mounted files before the admin handler checks the database.
			if _, err := certificates.Load(c.TLSCert, c.TLSKey, false); err != nil {
				http.Error(w, "TLS unavailable", http.StatusServiceUnavailable)
				return
			}

			if _, err := certificates.PublicCA(c.EgressCA); err != nil {
				http.Error(w, "egress trust unavailable", http.StatusServiceUnavailable)
				return
			}
		}

		next.ServeHTTP(w, r)
	})
}
