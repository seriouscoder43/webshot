//go:build integration && browserintegration

package integration

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"flag"
	"io"
	"io/fs"
	"net/http"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/seriouscoder43/webshot/internal/api"
)

var browserConfig = flag.String(
	"browser-config",
	"",
	"host YAML for S3 tests; empty generates suite-local configuration",
)

var browserURL = flag.String(
	"browser-url",
	"http://127.0.0.1:8080",
	"forwarded dev public API",
)

var browserAdmin = flag.String(
	"browser-admin",
	"http://127.0.0.1:8081",
	"forwarded dev admin API",
)

func clusterCapture(t *testing.T, path string) api.CaptureJob {
	t.Helper()
	job := submitCapture(t, *browserURL, path)
	until := time.Now().Add(90 * time.Second)

	for time.Now().Before(until) {
		job = getPublic[api.CaptureJob](t, *browserURL, "/v1/capture/jobs/"+job.Uuid.String())
		if job.Status == api.Succeeded || job.Status == api.Failed {
			return job
		}

		time.Sleep(200 * time.Millisecond)
	}

	t.Fatal("capture job did not finish within the 90-second polling timeout")

	return job
}

func clusterArchive(t *testing.T, id uuid.UUID) []byte {
	t.Helper()
	c := getPublic[api.CaptureDetails](t, *browserURL, "/v1/capture/"+id.String())
	resp, err := http.Get(c.StorageUrl)
	if err != nil {
		t.Fatal(err)
	}

	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		t.Fatalf("object storage: HTTP %d", resp.StatusCode)
	}

	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}

	return b
}

func TestBrowserCaptures(t *testing.T) {
	for _, tc := range []struct {
		name, path       string
		fail             bool
		contains, absent []string
	}{
		{
			"https",
			"test-target/https-first-http-fails",
			false,
			[]string{
				"WARC-Target-URI: https://test-target/https-first-http-fails",
				"HTTP/1.1 200",
			},
			nil,
		},
		{
			"http-fallback",
			"test-target/http-fallback-success",
			false,
			[]string{"WARC-Target-URI: http://test-target/http-fallback-success"},
			nil,
		},
		{
			"untrusted-tls",
			"untrusted.test-target/",
			false,
			[]string{"WARC-Target-URI: http://untrusted.test-target/"},
			nil,
		},
		{
			"redirect",
			"test-target/redirect-seed",
			false,
			[]string{
				"HTTP/1.1 302",
				"WARC-Target-URI: https://test-target/redirect-final",
			},
			nil,
		},
		{
			"resources",
			"test-target/with-subresource",
			false,
			[]string{
				"WARC-Target-URI: https://test-target/style.css",
				"WARC-Target-URI: https://test-target/script.js",
			},
			nil,
		},
		{
			"lazy-resources",
			"test-target/lazy-page",
			false,
			[]string{
				"WARC-Target-URI: https://test-target/seen/top",
				"WARC-Target-URI: https://test-target/seen/middle",
				"WARC-Target-URI: https://test-target/lazy.svg\r\n",
				"WARC-Target-URI: https://test-target/collapsed.svg\r\n",
				"WARC-Target-URI: https://asset.test-target/frame",
				"WARC-Target-URI: https://asset.test-target/lazy-worker.js",
				"WARC-Target-URI: https://asset.test-target/inside",
				"WARC-Target-URI: https://test-target/seen/bottom",
				"WARC-Target-URI: https://test-target/poll",
			},
			[]string{
				"WARC-Target-URI: https://test-target/seen/appended",
				"WARC-Target-URI: https://test-target/lazy.svg?",
				"WARC-Target-URI: https://test-target/collapsed.svg?",
			},
		},
		{
			"post",
			"test-target/with-post-subresource",
			false,
			[]string{"POST /submit?source=page HTTP/1.1"},
			nil,
		},
		{
			"head",
			"test-target/with-head-subresource",
			false,
			[]string{"HEAD /metadata?source=page HTTP/1.1"},
			nil,
		},
		{
			"subresource-redirect",
			"test-target/with-redirected-asset",
			false,
			[]string{
				"WARC-Target-URI: https://test-target/redirect-script.js",
				"WARC-Target-URI: https://test-target/script-final.js",
			},
			nil,
		},
		{
			"private-address",
			"localhost/",
			true,
			nil,
			nil,
		},
		{
			"invalid-utf8",
			"test-target/invalid-utf8-main-document",
			true,
			nil,
			nil,
		},
		{
			"state-isolation",
			"test-target/state-read",
			false,
			nil,
			nil,
		},
		{
			"http-failure",
			"test-target/http-fallback-fail",
			true,
			nil,
			nil,
		},
		{
			"denylist-assets",
			"test-target/with-subresource-denylist",
			false,
			[]string{
				"WARC-Target-URI: https://test-target/denylist/script.js",
				"WARC-Target-URI: https://test-target/origin-forbidden",
				"HTTP/1.1 403 Forbidden",
				"Denied by test-target",
			},
			[]string{
				"WARC-Target-URI: https://test-target/denylist/style.css",
				"link matches a denylist rule",
			},
		},
	} {
		t.Run(
			tc.name,
			func(t *testing.T) {
				if tc.name == "denylist-assets" {
					request(
						t,
						adminAPI, *browserAdmin,
						"POST",
						"/v1/denylist/deny-and-purge",
						api.DenyAndPurgePrefixJSONRequestBody{Link: "test-target/denylist/style.css"},
						202,
					)
				}

				if tc.name == "state-isolation" {
					first := clusterCapture(t, "test-target/state-write")
					if first.Result == nil {
						t.Fatalf("first capture: %+v", first.Error)
					}
				}

				j := clusterCapture(t, tc.path)

				if tc.fail {
					if j.Status != api.Failed {
						t.Fatalf("capture unexpectedly succeeded: %+v", j)
					}

					return
				}

				if j.Result == nil {
					t.Fatalf("capture failed: %+v", j.Error)
				}

				wacz := clusterArchive(t, j.Result.Uuid)
				z, err := zip.NewReader(bytes.NewReader(wacz), int64(len(wacz)))
				if err != nil {
					t.Fatal(err)
				}

				pages, err := fs.ReadFile(z, "pages/pages.jsonl")
				if err != nil {
					t.Fatal(err)
				}

				switch tc.name {
				case "lazy-resources":
					if !bytes.Contains(pages, []byte(`"title":"visited"`)) {
						t.Fatalf("missed the final viewport: %s", pages)
					}
				case "state-isolation":
					if !bytes.Contains(pages, []byte(`"title":"clean state"`)) {
						t.Fatalf("state leaked: %s", pages)
					}
				case "denylist-assets":
					if !bytes.Contains(pages, []byte(`"title":"403 with 0 bytes"`)) {
						t.Fatalf("unexpected policy response in Chromium: %s", pages)
					}

					index, err := fs.ReadFile(z, "indexes/index.cdx")
					if err != nil {
						t.Fatal(err)
					}

					if bytes.Contains(index, []byte("https://test-target/denylist/style.css")) ||
						!bytes.Contains(index, []byte("https://test-target/origin-forbidden")) {
						t.Fatalf("unexpected indexed responses: %s", index)
					}
				}

				var warc []byte
				for _, f := range z.File {
					if strings.HasSuffix(f.Name, ".warc.gz") {
						rc, err := f.Open()
						if err != nil {
							t.Fatal(err)
						}

						gz, err := gzip.NewReader(rc)
						if err != nil {
							t.Fatal(err)
						}

						b, err := io.ReadAll(gz)
						gz.Close()
						rc.Close()
						if err != nil {
							t.Fatal(err)
						}

						warc = append(warc, b...)
					}
				}

				for _, text := range tc.contains {
					if !bytes.Contains(warc, []byte(text)) {
						t.Errorf("archive missing %q", text)
					}
				}

				for _, text := range tc.absent {
					if bytes.Contains(warc, []byte(text)) {
						t.Errorf("archive contains %q", text)
					}
				}
			},
		)
	}
}
