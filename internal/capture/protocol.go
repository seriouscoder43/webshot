// Package capture defines the capability-scoped protocol for disposable workers.
package capture

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/seriouscoder43/webshot/internal/archive"
	"github.com/seriouscoder43/webshot/internal/config"
	"github.com/seriouscoder43/webshot/internal/link"
)

type jobKey struct{}

func WithJob(ctx context.Context, id uuid.UUID) context.Context {
	return context.WithValue(ctx, jobKey{}, id)
}

func Job(ctx context.Context) (uuid.UUID, bool) {
	id, ok := ctx.Value(jobKey{}).(uuid.UUID)
	return id, ok
}

// OptionsFrom sends only browser settings to the worker. Durations travel as
// whole seconds and size limits remain in bytes.
func OptionsFrom(c config.Config) Options {
	return Options{
		HTTPSOnly:      c.HTTPSOnly,
		URLBytesMax:    c.URLBytesMax,
		SizeLimitBytes: c.Crawler.SizeLimitBytes,
		RunSeconds:     int64(c.Crawler.RunTimeout / time.Second),
		StartupSeconds: int64(c.Crawler.DevtoolsStartup / time.Second),
		SettleSeconds:  int64(c.Crawler.Settle / time.Second),
		AssertText:     c.Crawler.AssertTextPage,
	}
}

// Config converts the assignment's protocol units to the crawler's runtime
// types and puts browser scratch data on the Pod's mounted work volume.
func (o Options) Config() config.Config {
	c := config.Defaults()
	c.HTTPSOnly = o.HTTPSOnly
	c.URLBytesMax = o.URLBytesMax
	c.Crawler.SizeLimitBytes = o.SizeLimitBytes
	c.Crawler.RunTimeout = time.Duration(o.RunSeconds) * time.Second
	c.Crawler.DevtoolsStartup = time.Duration(o.StartupSeconds) * time.Second
	c.Crawler.Settle = time.Duration(o.SettleSeconds) * time.Second
	c.Crawler.AssertTextPage = o.AssertText
	c.StateDir = "/work"

	return c
}

// HTTPClient uses the supplied CA for internal TLS and returns redirect
// responses directly so authenticated requests stay on the configured endpoint.
func HTTPClient(ca string) (*http.Client, error) {
	b, err := os.ReadFile(ca)
	if err != nil {
		return nil, err
	}

	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(b) {
		return nil, fmt.Errorf("invalid internal CA")
	}

	return &http.Client{
		Transport: &http.Transport{
			Proxy: nil,
			TLSClientConfig: &tls.Config{
				RootCAs:    pool,
				MinVersion: tls.VersionTLS12,
			},
		},
		Timeout: 80 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}, nil
}

type Client struct {
	HTTP        *http.Client
	Base, Token string
}

// Request sends a capability-scoped protocol request. The caller owns the
// response body on success. Non-2xx responses are closed here.
func (c Client) Request(
	ctx context.Context,
	method, path string,
	body io.Reader,
) (*http.Response, error) {
	r, err := http.NewRequestWithContext(ctx, method, c.Base+path, body)
	if err != nil {
		return nil, err
	}

	r.Header.Set("Authorization", "Bearer "+c.Token)
	r.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(r)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		resp.Body.Close()
		return nil, fmt.Errorf("capture protocol: HTTP %d", resp.StatusCode)
	}

	return resp, nil
}

// Policy asks the trusted daemon to check a normalized prefix. Allowlist mode
// comes from the daemon's configuration.
func (c Client) Policy(
	ctx context.Context,
	prefix string,
	_ bool,
) (string, error) {
	b, err := json.Marshal(PolicyRequest{Prefix: prefix})
	if err != nil {
		return "", err
	}

	r, err := c.Request(
		ctx,
		"POST",
		"/v1/policy",
		strings.NewReader(string(b)),
	)
	if err != nil {
		return "", err
	}

	defer r.Body.Close()

	var result PolicyResponse
	err = json.UnmarshalRead(
		io.LimitReader(r.Body, 65536),
		&result,
		json.RejectUnknownMembers(true),
	)

	return result.Reason, err
}

// Validate bounds untrusted payloads before storage and archive construction.
// Failure results carry a recognized code and bounded diagnostic text.
func Validate(r Result, c config.Config) error {
	if len(r.Error) > 4096 {
		return fmt.Errorf("worker error too long")
	}

	if r.Error != "" {
		if _, ok := FailureMessage(r.ErrorCode, r.Error); !ok {
			return fmt.Errorf("invalid worker error code")
		}

		return nil
	}

	if r.ErrorCode != "" {
		return fmt.Errorf("error code without error")
	}

	e := r.Exchange
	if len(e.Resources)+len(e.Redirects) > 4096 || len(e.Title) > 65536 {
		return &Failure{Code: "metadata_limit"}
	}

	if _, err := link.Parse(e.SeedURL, c.URLBytesMax); err != nil {
		return &Failure{Code: "invalid_url", Cause: err}
	}

	if _, err := uuid.Parse(e.PageID); err != nil {
		return fmt.Errorf("invalid page identity")
	}

	var size int64
	responses := append([]archive.Response{e.Main}, e.Redirects...)
	responses = append(responses, e.Resources...)

	for _, v := range responses {
		if strings.ContainsAny(v.URL, "\r\n\x00") {
			return &Failure{Code: "invalid_url"}
		}

		if _, err := link.Parse(v.URL, c.URLBytesMax); err != nil {
			return &Failure{Code: "invalid_url", Cause: err}
		}

		// Status and header fields become WARC text. Reject line breaks and NUL
		// before these values can become part of the record framing.
		if strings.ContainsAny(
			v.Method+v.StatusText+v.ResourceType,
			"\r\n\x00",
		) || len(v.Method) > 32 || len(v.StatusText) > 1024 || len(v.ResourceType) > 128 || v.Status < 0 || v.Status > 599 {
			return &Failure{Code: "invalid_metadata"}
		}

		var headers int

		for k, v := range v.Headers {
			headers += len(k) + len(v)

			if strings.ContainsAny(k+v, "\r\n\x00") {
				return &Failure{Code: "invalid_metadata"}
			}
		}

		if headers > 65536 {
			return &Failure{Code: "metadata_limit"}
		}

		// This budget counts decoded bodies and header bytes before compression.
		size += int64(len(v.Body) + headers)
		if size > c.Crawler.SizeLimitBytes {
			return ErrSizeLimit
		}
	}

	if c.Crawler.AssertTextPage && !utf8.Valid(e.Main.Body) {
		return &Failure{Code: "invalid_utf8"}
	}

	return nil
}
