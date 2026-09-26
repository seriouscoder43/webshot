//go:build integration && browserintegration

package integration

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/seriouscoder43/webshot/internal/config"
	"github.com/seriouscoder43/webshot/internal/crawler"
	"github.com/seriouscoder43/webshot/internal/daemon"
	"github.com/seriouscoder43/webshot/internal/storage"
	"github.com/seriouscoder43/webshot/internal/store"
	"go.opentelemetry.io/otel/trace/noop"
)

func TestBrowserEndToEndReplay(t *testing.T) {
	if *browserConfig == "" {
		t.Fatal("-browser-config is required")
	}

	c, err := config.Load(*browserConfig)
	if err != nil {
		t.Fatal(err)
	}

	db, isolated := database(t)
	c.CaptureDSN, c.SharedDSN = isolated.CaptureDSN, isolated.SharedDSN
	dir, err := os.MkdirTemp("", "ws-e2e-")
	if err != nil {
		t.Fatal(err)
	}

	defer func() {
		if t.Failed() {
			t.Log("diagnostics:", dir)
		} else {
			os.RemoveAll(dir)
		}
	}()
	if err = os.CopyFS(
		filepath.Join(dir, "test_pki"),
		os.DirFS(filepath.Join(c.StateDir, "test_pki")),
	); err != nil {
		t.Fatal(err)
	}

	c.StateDir = dir
	c.Listen = "127.0.0.1:0"
	c.AdminListen = "127.0.0.1:0"
	c.S3Bucket = "ws-" + uuid.New().String()
	c.PublicBaseURL = c.S3Endpoint + "/" + c.S3Bucket
	objects, err := storage.New(t.Context(), c, noop.NewTracerProvider().Tracer("test"))
	if err != nil {
		t.Fatal(err)
	}

	if err = objects.EnsureBucket(t.Context()); err != nil {
		t.Fatal(err)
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
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- daemon.Run(ctx, c)
	}()
	defer func() {
		cancel()

		select {
		case e := <-done:
			if e != nil {
				t.Error(e)
			}
		case <-time.After(10 * time.Second):
			t.Error("service did not stop")
		}
	}()
	var ready daemon.Ready
	until := time.Now().Add(10 * time.Second)

	for time.Now().Before(until) {
		b, e := os.ReadFile(filepath.Join(dir, "ready.json"))
		if e == nil && json.Unmarshal(b, &ready) == nil {
			break
		}

		select {
		case e := <-done:
			done <- e
			t.Fatalf("startup failed: %v", e)
		case <-time.After(20 * time.Millisecond):
		}
	}

	if ready.Public == "" {
		t.Fatal("service not ready")
	}

	base := "http://" + ready.Public
	var job store.Job
	if err = json.Unmarshal(
		request(
			t,
			base,
			"POST",
			"/v1/capture",
			map[string]string{"link": "test-target/with-subresource"},
			202,
		),
		&job,
	); err != nil {
		t.Fatal(err)
	}

	until = time.Now().Add(40 * time.Second)

	for time.Now().Before(until) {
		j, e := db.Job(t.Context(), job.ID)
		if e != nil {
			t.Fatal(e)
		}

		job = *j
		if job.Status == "failed" {
			t.Fatalf("capture: %+v", job.Error)
		}

		if job.Status == "succeeded" {
			break
		}

		time.Sleep(50 * time.Millisecond)
	}

	if job.Result == nil {
		t.Fatal("capture did not complete")
	}

	var capture struct {
		StorageURL string `json:"storage_url"`
	}
	if err = json.Unmarshal(
		request(
			t,
			base,
			"GET",
			"/v1/capture/"+job.Result.ID.String(),
			nil,
			200,
		),
		&capture,
	); err != nil {
		t.Fatal(err)
	}

	r, err := http.NewRequest(
		"GET",
		capture.StorageURL,
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}

	r.Header.Set("Range", "bytes=0-3")
	r.Header.Set("Origin", base)
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}

	resp.Body.Close()
	if resp.StatusCode != 206 ||
		resp.Header.Get("Access-Control-Allow-Origin") == "" {
		t.Fatalf(
			"S3 replay range/CORS: %d %v",
			resp.StatusCode,
			resp.Header,
		)
	}

	probeCtx, probeCancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer probeCancel()
	expression := `(() => {
        const replayRoot = document.querySelector("replay-app-main");
        const item = replayRoot?.shadowRoot?.querySelector("wr-item");
        const replay = item?.shadowRoot?.querySelector("wr-coll-replay");
        const frame = replay?.shadowRoot?.querySelector("iframe");
        const doc = frame?.contentDocument;

        return frame?.src.includes("/vendor/replaywebpage/w/") &&
            doc?.readyState === "complete" &&
            !!doc.body && {
                text: doc.body.innerText,
                html: doc.documentElement.outerHTML,
            };
    })()`
	value, err := crawler.ProbeReplay(
		probeCtx,
		c,
		base+"/vendor/replaywebpage/replay/"+job.Result.ID.String(),
		expression,
		c.S3Endpoint,
	)
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Contains(value, []byte("text")) ||
		strings.Contains(string(value), "Sorry, the page") {
		t.Fatalf("replay failed: %s", value)
	}
}
