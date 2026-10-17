package storage

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/seriouscoder43/webshot/internal/config"
	"go.opentelemetry.io/otel/trace/noop"
)

func TestSTSCredentialsAndFailedRefresh(t *testing.T) {
	var fail atomic.Bool
	endpoint := httptest.NewServer(
		http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				if !strings.Contains(
					r.Header.Get("Authorization"),
					"Credential=source/",
				) ||
					r.Header.Get("X-Amz-Security-Token") != "" {
					t.Error(
						"STS must use the explicit source key without its session token",
					)
				}

				if err := r.ParseForm(); err != nil {
					t.Error(err)
				}

				if r.Form.Get("Action") != "AssumeRole" ||
					r.Form.Get("DurationSeconds") != "3600" {
					t.Error("invalid STS request", r.Form)
				}

				if fail.Load() {
					http.Error(
						w,
						"unavailable",
						503,
					)

					return
				}

				w.Header().Set("Content-Type", "text/xml")
				fmt.Fprintf(
					w,
					`<AssumeRoleResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/">`+
						`<AssumeRoleResult><Credentials><AccessKeyId>temporary</AccessKeyId>`+
						`<SecretAccessKey>secret</SecretAccessKey><SessionToken>token</SessionToken>`+
						`<Expiration>%s</Expiration></Credentials></AssumeRoleResult>`+
						`<ResponseMetadata><RequestId>test</RequestId></ResponseMetadata>`+
						`</AssumeRoleResponse>`,
					time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
				)
			},
		),
	)
	defer endpoint.Close()

	c := config.Defaults()
	c.S3.UseSTS = true
	c.S3.CredentialsEndpoint = endpoint.URL
	c.SecdistPath = filepath.Join(t.TempDir(), "secdist.json")

	if err := os.WriteFile(
		c.SecdistPath,
		[]byte(
			`{"s3_credentials":{"access_key_id":"source",`+
				`"secret_access_key":"secret","session_token":"ignored-for-sts"}}`,
		),
		0600,
	); err != nil {
		t.Fatal(err)
	}

	client, err := New(
		t.Context(),
		c,
		noop.NewTracerProvider().Tracer("test"),
	)
	if err != nil {
		t.Fatal(err)
	}

	got, err := client.provider.Retrieve(t.Context())
	if err != nil || got.AccessKeyID != "temporary" ||
		got.SessionToken != "token" {
		t.Fatalf(
			"credentials: %+v, %v",
			got,
			err,
		)
	}

	fail.Store(true)

	if err = client.refresh(t.Context()); err == nil {
		t.Fatal("refresh unexpectedly succeeded")
	}

	retained, err := client.provider.Retrieve(t.Context())
	if err != nil || retained != got {
		t.Fatal("failed refresh replaced valid credentials")
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		client.RefreshLoop(ctx)
		close(done)
	}()
	cancel()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("refresh loop did not stop")
	}

	got.Expires = time.Now().Add(-time.Second)
	client.provider.set(got)

	if _, err := client.provider.Retrieve(t.Context()); err == nil {
		t.Fatal("expired credentials accepted")
	}
}
