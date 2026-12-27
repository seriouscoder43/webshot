// Package capture defines the capture protocol between webshotd and captured.
package capture

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net"
	"net/http"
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

// OptionsFrom selects browser settings for captured. The capture protocol
// uses whole seconds for durations and bytes for size limits.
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

type Client struct {
	HTTP        *http.Client
	Base, Token string
}

// NewClient connects directly to the resolved webshotd Service. Never send
// the attempt token through a proxy or follow a redirect.
func NewClient(server, token string) (*Client, error) {
	endpoint, err := serviceURL(server)
	if err != nil || net.ParseIP(endpoint.Hostname()).To4() == nil {
		return nil, fmt.Errorf("capture endpoint must be an HTTP URL with a Service IPv4 address")
	}

	const timeout = 80 * time.Second
	return &Client{
		Base:  server,
		Token: token,
		HTTP: &http.Client{
			Transport: &http.Transport{ExpectContinueTimeout: timeout},
			Timeout:   timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

// Request authenticates to webshotd with the attempt token. The caller closes
// the response body on success. Request closes it for non-2xx responses.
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
	if method == http.MethodPut && path == "/v1/result" {
		// Keep the body in the Pod until webshotd starts reading the upload.
		r.Header.Set("Expect", "100-continue")
	}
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

// Policy asks webshotd to check a link using its own allowlist mode.
func (c Client) Policy(
	ctx context.Context,
	l link.Link,
	_ bool,
) (string, error) {
	b, err := json.Marshal(PolicyRequest{Link: l.Host + l.Path})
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

// ValidateSubmission checks the timings that travel only with the upload.
// A browser can fail before reaching navigation, or retry once over HTTP.
func ValidateSubmission(r Result, c config.Config) error {
	if len(r.Startups) == 0 && r.Error == "" || len(r.Startups) > 2 || c.HTTPSOnly && len(r.Startups) > 1 {
		return fmt.Errorf("invalid browser startup count")
	}
	for _, s := range r.Startups {
		if !(s.Chromium > 0 && s.Devtools > 0 && s.Chromium+s.Devtools <= c.Crawler.RunTimeout.Seconds()) {
			return fmt.Errorf("invalid browser startup durations")
		}
	}
	return Validate(r, c)
}

// Validate checks the attempt result before storage and WACZ creation.
// A failure must have a recognized code and at most 4096 bytes of error text.
func Validate(r Result, c config.Config) error {
	if len(r.Error) > 4096 {
		return fmt.Errorf("attempt error message exceeds 4096 bytes")
	}

	if r.Error != "" {
		if _, ok := FailureMessage(r.ErrorCode, r.Error); !ok {
			return fmt.Errorf("invalid attempt error code")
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

	if _, err := link.ParseRequest(e.SeedURL); err != nil {
		return &Failure{Code: "invalid_url", Cause: err}
	}

	if _, err := uuid.Parse(e.PageID); err != nil {
		return fmt.Errorf("invalid page UUID")
	}

	var size int64
	responses := append([]archive.Response{e.Main}, e.Redirects...)
	responses = append(responses, e.Resources...)

	for _, v := range responses {
		if strings.ContainsAny(v.URL, "\r\n\x00") {
			return &Failure{Code: "invalid_url"}
		}

		if _, err := link.ParseRequest(v.URL); err != nil {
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

		// Count decoded response bodies and headers before WACZ compression.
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
