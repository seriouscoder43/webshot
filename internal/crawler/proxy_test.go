package crawler

import (
	"context"
	"errors"
	"testing"

	"github.com/seriouscoder43/webshot/internal/capture"
	"github.com/seriouscoder43/webshot/internal/config"
	"github.com/seriouscoder43/webshot/internal/link"
)

func TestMain(m *testing.M) {
	if err := link.Init(config.Defaults().URLBytesMax); err != nil {
		panic(err)
	}

	m.Run()
}

type policyFunc func(
	context.Context,
	string,
	bool,
) (string, error)

func (f policyFunc) Policy(
	ctx context.Context,
	prefix string,
	only bool,
) (string, error) {
	return f(
		ctx,
		prefix,
		only,
	)
}

func TestProxyChecksURLBeforeDial(t *testing.T) {
	p := &proxy{
		config: config.Defaults(),
		policy: policyFunc(
			func(
				context.Context,
				string,
				bool,
			) (string, error) {
				return "link prefix in denylist", nil
			},
		),
	}

	for _, tc := range []struct {
		raw, code string
	}{
		{"https://example.com/path", "denylist"},
		{"file:///etc/passwd", "invalid_url"},
		{"http://127.0.0.1/", "invalid_url"},
		{"https://[::1]/", "invalid_url"},
	} {
		err := p.allowed(t.Context(), tc.raw)
		code, _ := capture.PublicFailure(err)
		if err == nil || code != tc.code {
			t.Errorf("policy for %s: %q, %v", tc.raw, code, err)
		}
	}

	p.config.HTTPSOnly = true
	p.policy = policyFunc(
		func(
			context.Context,
			string,
			bool,
		) (string, error) {
			return "", nil
		},
	)

	err := p.allowed(t.Context(), "http://example.com")
	code, message := capture.PublicFailure(err)
	if err == nil || code != "https_required" || message != "non-HTTPS fetch blocked" {
		t.Fatalf("HTTPS-only policy reason: %q, %v", message, err)
	}

	for _, tc := range []struct {
		detail, message string
	}{
		{"net::ERR_CONNECTION_REFUSED", "navigation: net::ERR_CONNECTION_REFUSED"},
		{"seed returned HTTP 404", "navigation: seed returned HTTP 404"},
		{"https://user:password@private.internal/?token=secret", "page navigation failed"},
	} {
		err := &navigationError{detail: tc.detail, noResponse: true}
		code, message := capture.PublicFailure(err)
		if code != "navigation_failed" || message != tc.message {
			t.Fatalf("navigation reason: %q %q", code, message)
		}

		if nav, ok := errors.AsType[*navigationError](err); !ok || !nav.noResponse {
			t.Fatal("navigation lost its response state")
		}
	}
}
