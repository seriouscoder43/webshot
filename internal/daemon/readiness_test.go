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

	"github.com/seriouscoder43/webshot/internal/capture"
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
	key, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	writePEM := func(name, kind string, data []byte) string {
		t.Helper()
		path := filepath.Join(dir, name)
		block := &pem.Block{Type: kind, Bytes: data}
		if err := os.WriteFile(path, pem.EncodeToMemory(block), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	writeCertificate := func(name string, ca bool) string {
		t.Helper()
		tmpl := &x509.Certificate{
			SerialNumber:          big.NewInt(1),
			NotBefore:             now.Add(-time.Hour),
			NotAfter:              now.Add(time.Hour),
			BasicConstraintsValid: true,
			IsCA:                  ca,
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, public, private)
		if err != nil {
			t.Fatal(err)
		}
		return writePEM(name, "CERTIFICATE", der)
	}

	c := config.Defaults()
	c.S3.CredentialsFile = filepath.Join(dir, "credentials.json")
	objects := storage.New(c, noop.NewTracerProvider().Tracer("test"))
	admin := withReadiness(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}), capture.Config{
		TLSCert:  writeCertificate("tls.crt", false),
		TLSKey:   writePEM("tls.key", "PRIVATE KEY", key),
		EgressCA: writeCertificate("egress-ca.crt", true),
	}, objects)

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
