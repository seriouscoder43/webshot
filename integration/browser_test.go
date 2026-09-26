//go:build integration && browserintegration

package integration

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/seriouscoder43/webshot/internal/config"
	"github.com/seriouscoder43/webshot/internal/crawler"
	"github.com/seriouscoder43/webshot/internal/link"
	"github.com/seriouscoder43/webshot/internal/service"
	"go.opentelemetry.io/otel/trace/noop"
)

var browserConfig = flag.String(
	"browser-config",
	"",
	"required TOML runtime configuration for browser integration tests",
)

func TestBrowserCaptures(t *testing.T) {
	if *browserConfig == "" {
		t.Fatal("-browser-config is required with browserintegration")
	}

	base, e := config.Load(*browserConfig)
	if e != nil {
		t.Fatal(e)
	}

	for _, tc := range []struct {
		name, path       string
		httpsOnly, fail  bool
		contains, absent []string
	}{
		{
			"https",
			"test-target/https-first-http-fails",
			false,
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
			false,
			[]string{"WARC-Target-URI: http://test-target/http-fallback-success"},
			nil,
		},
		{
			"https-only",
			"test-target/http-fallback-success",
			true,
			true,
			nil,
			nil,
		},
		{
			"untrusted-tls",
			"untrusted.test-target/",
			false,
			false,
			[]string{"WARC-Target-URI: http://untrusted.test-target/"},
			nil,
		},
		{
			"redirect",
			"test-target/redirect-seed",
			false,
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
			false,
			[]string{
				"WARC-Target-URI: https://test-target/style.css",
				"WARC-Target-URI: https://test-target/script.js",
			},
			nil,
		},
		{
			"post",
			"test-target/with-post-subresource",
			false,
			false,
			[]string{"POST /submit?source=page HTTP/1.1"},
			nil,
		},
		{
			"head",
			"test-target/with-head-subresource",
			false,
			false,
			[]string{"HEAD /metadata?source=page HTTP/1.1"},
			nil,
		},
		{
			"subresource-redirect",
			"test-target/with-redirected-asset",
			false,
			false,
			[]string{
				"WARC-Target-URI: https://test-target/redirect-script.js",
				"WARC-Target-URI: https://test-target/script-final.js",
			},
			nil,
		},
		{
			"https-only-assets",
			"test-target/with-http-subresource",
			true,
			false,
			nil,
			[]string{"WARC-Target-URI: http://test-target/script.js"},
		},
		{
			"private-address",
			"localhost/",
			false,
			true,
			nil,
			nil,
		},
		{
			"invalid-utf8",
			"test-target/invalid-utf8-main-document",
			false,
			true,
			nil,
			nil,
		},
		{
			"state-isolation",
			"test-target/state-read",
			false,
			false,
			nil,
			nil,
		},
		{
			"near-size-limit",
			"",
			false,
			false,
			nil,
			nil,
		},
		{
			"over-size-limit",
			"",
			false,
			true,
			nil,
			nil,
		},
		{
			"url-limit",
			"test-target/with-long-subresource",
			false,
			true,
			nil,
			nil,
		},
		{
			"http-failure",
			"test-target/http-fallback-fail",
			false,
			true,
			nil,
			nil,
		},
		{
			"allowlist-redirect",
			"test-target/redirect-seed",
			false,
			true,
			nil,
			nil,
		},
		{
			"allowlist-assets",
			"test-target/with-https-asset-subresource",
			false,
			false,
			[]string{
				"WARC-Target-URI: https://asset.test-target/asset.js",
				"HTTP/1.1 403 Forbidden",
			},
			nil,
		},
		{
			"denylist-assets",
			"test-target/with-subresource-denylist",
			false,
			false,
			[]string{
				"WARC-Target-URI: https://test-target/denylist/style.css",
				"HTTP/1.1 403 Forbidden",
			},
			nil,
		},
	} {
		t.Run(
			tc.name,
			func(t *testing.T) {
				t.Parallel()
				db, _ := database(t)
				c := base
				c.HTTPSOnly = tc.httpsOnly
				if tc.name == "url-limit" {
					c.URLBytesMax = 64
				}

				if strings.Contains(tc.name, "size-limit") {
					token := uuid.New().String()
					tc.path = "test-target/near-archive-limit?token=" + token
					payload := filepath.Join(
						filepath.Dir(base.StateDir),
						"nginx_payloads",
						token+".bin",
					)
					b := make([]byte, 5<<20)
					if _, e := rand.Read(b); e != nil {
						t.Fatal(e)
					}

					if e := os.WriteFile(
						payload,
						b,
						0644,
					); e != nil {
						t.Fatal(e)
					}

					t.Cleanup(func() {
						os.Remove(payload)
					})
					c.SizeLimitMiB = 8
					if tc.name == "over-size-limit" {
						c.SizeLimitMiB = 4
					}
				}

				if strings.HasPrefix(tc.name, "allowlist-") {
					c.AllowlistOnly = true
					l, e := link.Parse(tc.path, c.URLBytesMax)
					if e != nil {
						t.Fatal(e)
					}

					if e = db.AddPrefix(
						t.Context(),
						l.Prefix(),
						true,
					); e != nil {
						t.Fatal(e)
					}
				}

				if tc.name == "denylist-assets" {
					l, _ := link.Parse("test-target/denylist/style.css", c.URLBytesMax)
					if e := db.AddPrefix(
						t.Context(),
						l.Prefix(),
						false,
					); e != nil {
						t.Fatal(e)
					}
				}

				dir, e := os.MkdirTemp("", "ws-browser-")
				if e != nil {
					t.Fatal(e)
				}

				c.StateDir = dir
				t.Cleanup(
					func() {
						if t.Failed() {
							t.Log("browser diagnostics:", dir)
						} else {
							os.RemoveAll(dir)
						}
					},
				)
				if e = os.CopyFS(
					filepath.Join(dir, "test_pki"),
					os.DirFS(filepath.Join(base.StateDir, "test_pki")),
				); e != nil {
					t.Fatal(e)
				}

				l, e := link.Parse(tc.path, c.URLBytesMax)
				if e != nil {
					t.Fatal(e)
				}

				r := crawler.Runner{
					Tracer: noop.NewTracerProvider().Tracer("test"),
					Config: c,
					Policy: db,
				}
				if tc.name == "state-isolation" {
					first, _ := link.Parse("test-target/state-write", c.URLBytesMax)
					if _, e := r.Capture(t.Context(), first); e != nil {
						t.Fatal(e)
					}
				}

				result, e := r.Capture(t.Context(), l)
				if tc.name == "over-size-limit" && !errors.Is(e, service.ErrSizeLimit) {
					t.Fatalf("size error: %v", e)
				}

				if tc.name == "near-size-limit" &&
					(len(result.WACZ) < 5<<20 || len(result.WACZ) >= 8<<20) {
					t.Fatalf(
						"archive size: %d, error: %v",
						len(result.WACZ),
						e,
					)
				}

				if tc.fail {
					if e == nil {
						t.Fatal("capture unexpectedly succeeded")
					}

					return
				}

				if e != nil {
					t.Fatal(e)
				}

				z, e := zip.NewReader(bytes.NewReader(result.WACZ), int64(len(result.WACZ)))
				if e != nil {
					t.Fatal(e)
				}

				var warc []byte

				for _, f := range z.File {
					if tc.name == "state-isolation" && f.Name == "pages/pages.jsonl" {
						rc, e := f.Open()
						if e != nil {
							t.Fatal(e)
						}

						b, e := io.ReadAll(rc)
						rc.Close()
						if e != nil || !bytes.Contains(b, []byte(`"title":"clean state"`)) {
							t.Fatalf(
								"browser state isolation: %s, %v",
								b,
								e,
							)
						}
					}

					if strings.HasSuffix(f.Name, ".warc.gz") {
						rc, e := f.Open()
						if e != nil {
							t.Fatal(e)
						}

						gz, e := gzip.NewReader(rc)
						if e != nil {
							t.Fatal(e)
						}

						b, e := io.ReadAll(gz)
						gz.Close()
						rc.Close()
						if e != nil {
							t.Fatal(e)
						}

						warc = append(warc, b...)
					}
				}

				for _, text := range tc.contains {
					if !bytes.Contains(warc, []byte(text)) {
						_ = os.WriteFile(
							filepath.Join(dir, "capture.warc"),
							warc,
							0600,
						)
						t.Errorf("archive missing %q", text)
					}
				}

				for _, text := range tc.absent {
					if bytes.Contains(warc, []byte(text)) {
						t.Errorf("archive unexpectedly contains %q", text)
					}
				}
			},
		)
	}
}
