//go:build integration && browserintegration

package integration

import (
	"context"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
	"uuid"

	"github.com/seriouscoder43/webshot/internal/archive"
	"github.com/seriouscoder43/webshot/internal/config"
	"github.com/seriouscoder43/webshot/internal/link"
	"github.com/seriouscoder43/webshot/internal/service"
	"github.com/seriouscoder43/webshot/internal/storage"
	"github.com/seriouscoder43/webshot/internal/testsupport"
	"go.opentelemetry.io/otel/trace/noop"
)

func TestBrowserS3FaultRecovery(t *testing.T) {
	c, e := config.Load(*browserConfig)
	if e != nil {
		t.Fatal(e)
	}

	db, isolated := database(t)
	c.CaptureDSN, c.SharedDSN = isolated.CaptureDSN, isolated.SharedDSN
	c.LinkRatelimit = 60 * time.Second
	c.S3Bucket = "ws-" + uuid.New().String()
	objects, e := storage.New(
		t.Context(),
		c,
		noop.NewTracerProvider().Tracer("test"),
	)
	if e != nil {
		t.Fatal(e)
	}

	if e = objects.EnsureBucket(t.Context()); e != nil {
		t.Fatal(e)
	}

	t.Cleanup(
		func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			if e := objects.DeleteTestBucket(ctx); e != nil {
				t.Error(e)
			}
		},
	)
	u, e := url.Parse(c.S3Endpoint)
	if e != nil {
		t.Fatal(e)
	}

	gate, e := testsupport.NewGate(t.Context(), u.Host)
	if e != nil {
		t.Fatal(e)
	}

	t.Cleanup(gate.Close)
	u.Host = gate.Address()
	c.S3Endpoint = u.String()
	c.S3Timeout = 250 * time.Millisecond
	faulted, e := storage.New(
		t.Context(),
		c,
		noop.NewTracerProvider().Tracer("test"),
	)
	if e != nil {
		t.Fatal(e)
	}

	crawl := captureFunc(
		func(_ context.Context, l link.Link) (archive.Result, error) {
			return archive.Result{
				WACZ:      []byte("archive"),
				Hash:      make([]byte, 32),
				ReplayURL: l.URL(true),
			}, nil
		},
	)
	s := service.New(
		t.Context(),
		c,
		db,
		faulted,
		crawl,
		noop.NewTracerProvider().Tracer("test"),
	)
	t.Cleanup(s.Stop)
	pub, adm := s.Handlers()
	f := &fixture{
		db:     db,
		svc:    s,
		public: httptest.NewServer(pub),
		admin:  httptest.NewServer(adm),
	}
	t.Cleanup(f.public.Close)
	t.Cleanup(f.admin.Close)
	gate.Refuse(true)
	gate.Disconnect()
	failed := terminal(
		t,
		f,
		create(
			t,
			f,
			"example.com/outage",
		).ID,
	)
	if failed.Status != "failed" ||
		failed.Error.Error.Message != "internal server error" {
		t.Fatalf("%+v", failed)
	}

	if c, e := db.ByID(t.Context(), failed.ID); e != nil || c != nil {
		t.Fatalf(
			"failed upload stored capture: %+v %v",
			c,
			e,
		)
	}

	gate.Refuse(false)
	reused := create(
		t,
		f,
		"example.com/outage",
	)
	if reused.ID != failed.ID || reused.Status != "failed" {
		t.Fatal("failed job was not reused within the rate limit")
	}

	recovered := terminal(
		t,
		f,
		create(
			t,
			f,
			"example.com/recovery",
		).ID,
	)
	if recovered.Status != "succeeded" {
		t.Fatalf("%+v", recovered)
	}
}
