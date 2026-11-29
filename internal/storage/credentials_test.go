package storage

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/seriouscoder43/webshot/internal/config"
	"github.com/seriouscoder43/webshot/internal/testsupport"
	"go.opentelemetry.io/otel/trace/noop"
)

func TestS3SignsWithCurrentCredentials(t *testing.T) {
	type signature struct {
		authorization string
		token         string
	}
	requests := make(chan signature, 8)
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- signature{
			authorization: r.Header.Get("Authorization"),
			token:         r.Header.Get("X-Amz-Security-Token"),
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer endpoint.Close()

	c := config.Defaults()
	c.S3.Endpoint = endpoint.URL
	c.S3.CredentialsFile = filepath.Join(t.TempDir(), "credentials.json")
	client := New(c, noop.NewTracerProvider().Tracer("test"))
	replace := func(key, token string, expires time.Time) {
		t.Helper()
		draft := c.S3.CredentialsFile + ".next"
		if err := testsupport.WriteS3Credentials(draft, key, "secret", token, expires); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(draft, c.S3.CredentialsFile); err != nil {
			t.Fatal(err)
		}
	}
	checkSignature := func(key, token string) {
		t.Helper()
		select {
		case signed := <-requests:
			if !strings.Contains(signed.authorization, "Credential="+key+"/") || signed.token != token {
				t.Fatal("request signed with the wrong credentials")
			}
		default:
			t.Fatal("no request was signed")
		}
	}

	id := uuid.New()
	validUntil := time.Now().Add(time.Hour)
	replace("first", "first-token", validUntil)
	if err := client.Put(t.Context(), id, []byte("archive")); err != nil {
		t.Fatal(err)
	}
	checkSignature("first", "first-token")

	replace("second", "second-token", validUntil)
	if err := client.Delete(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	checkSignature("second", "second-token")

	replace("expired", "expired-token", time.Now().Add(-time.Minute))
	if err := client.Put(t.Context(), id, []byte("archive")); err == nil ||
		!strings.Contains(err.Error(), "credentials expired") {
		t.Fatalf("expected expired credentials error, got %v", err)
	}
	if len(requests) != 0 {
		t.Fatal("request reached S3 with expired credentials")
	}

	replace("third", "third-token", validUntil)
	if err := client.Put(t.Context(), id, []byte("archive")); err != nil {
		t.Fatal(err)
	}
	checkSignature("third", "third-token")
}

func TestS3RejectsUnusableCredentialFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "credentials.json")
	provider := fileCredentialsProvider{path: path}
	if _, err := provider.Retrieve(t.Context()); err == nil {
		t.Fatal("accepted missing file")
	}

	for _, data := range []string{
		`{"Version":1,"AccessKeyId":"key","SecretAccessKey":"test-secret"}`,
		`{"Version":1,"AccessKeyId":"key","SecretAccessKey":"test-secret","Expiration":"broken"}`,
		`{"Version":2,"AccessKeyId":"key","SecretAccessKey":"test-secret","Expiration":"2099-01-01T00:00:00Z"}`,
	} {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := provider.Retrieve(t.Context()); err == nil ||
			strings.Contains(err.Error(), "test-secret") {
			t.Fatal("accepted unusable credentials or exposed secret values")
		}
	}
}
