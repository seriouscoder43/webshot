package daemon

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/seriouscoder43/webshot/internal/config"
	"github.com/seriouscoder43/webshot/internal/storage"
	"github.com/seriouscoder43/webshot/internal/testsupport"
	"go.opentelemetry.io/otel/trace/noop"
)

func TestReadinessTracksCredentialFile(t *testing.T) {
	dir := t.TempDir()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, public, private)
	if err != nil {
		t.Fatal(err)
	}
	egressCA := filepath.Join(dir, "egress-ca.crt")
	block := &pem.Block{Type: "CERTIFICATE", Bytes: der}
	if err := os.WriteFile(egressCA, pem.EncodeToMemory(block), 0600); err != nil {
		t.Fatal(err)
	}

	c := config.Defaults()
	c.S3.CredentialsFile = filepath.Join(dir, "credentials.json")
	objects := storage.New(c, noop.NewTracerProvider().Tracer("test"))
	admin := withReadiness(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}), egressCA, objects)

	check := func(want int) {
		t.Helper()
		response := httptest.NewRecorder()
		admin.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/health/ready", nil))
		if response.Code != want {
			t.Fatalf("readiness = %d, want %d", response.Code, want)
		}
	}
	writeCredentials := func(expires time.Time) {
		t.Helper()
		if err := testsupport.WriteS3Credentials(
			c.S3.CredentialsFile, "key", "secret", "token", expires,
		); err != nil {
			t.Fatal(err)
		}
	}

	check(http.StatusServiceUnavailable)
	writeCredentials(now.Add(time.Hour))
	check(http.StatusNoContent)
	writeCredentials(now.Add(-time.Minute))
	check(http.StatusServiceUnavailable)
	writeCredentials(now.Add(time.Hour))
	check(http.StatusNoContent)
}
