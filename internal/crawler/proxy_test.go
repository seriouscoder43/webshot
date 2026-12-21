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

type policyFunc func(context.Context, link.Link, bool) (string, error)

func (f policyFunc) Policy(ctx context.Context, l link.Link, only bool) (string, error) {
	return f(ctx, l, only)
}

func TestProxyChecksURLBeforeDial(t *testing.T) {
	p := &proxy{
		config: config.Defaults(),
		policy: policyFunc(func(context.Context, link.Link, bool) (string, error) {
			return "link matches a denylist rule", nil
		}),
	}

	for _, tc := range []struct {
		raw, code string
	}{
		{"https://example.com/path", "denylist"},
		{"ws://example.com/path", "denylist"},
		{"wss://127.0.0.1/path", "invalid_url"},
		{"https://example.com/%zz", "invalid_url"},
		{"file:///etc/passwd", "invalid_url"},
		{"http://127.0.0.1/", "invalid_url"},
		{"https://[::1]/", "invalid_url"},
	} {
		_, rejection, err := p.check(t.Context(), tc.raw)
		if err != nil || rejection == nil || rejection.Code != tc.code {
			t.Errorf("policy for %s: rejection %v, error %v", tc.raw, rejection, err)
		}
	}

	p.config.HTTPSOnly = true
	p.policy = policyFunc(func(_ context.Context, l link.Link, _ bool) (string, error) {
		prefix := l.Prefix()
		if prefix != "com.example/path" {
			t.Errorf("policy prefix = %q", prefix)
		}

		return "", nil
	})

	for _, raw := range []string{
		"http://example.com/path?next=https://example.com",
		"ws://example.com/path",
	} {
		_, rejection, err := p.check(t.Context(), raw)
		if err != nil || rejection == nil || rejection.Code != "https_required" {
			t.Fatalf("HTTPS-only policy for %s: rejection %v, error %v", raw, rejection, err)
		}
		if _, message := capture.PublicFailure(rejection); message != "non-HTTPS fetch blocked" {
			t.Fatalf("HTTPS-only rejection message: %q", message)
		}
	}

	for _, raw := range []string{
		"https://example.com/path",
		"wss://Example.com:8443/x/../path/?q=1",
	} {
		if _, rejection, err := p.check(t.Context(), raw); err != nil || rejection != nil {
			t.Errorf("HTTPS-only policy for %s: rejection %v, error %v", raw, rejection, err)
		}
	}

	p.policy = policyFunc(func(_ context.Context, l link.Link, _ bool) (string, error) {
		prefix := l.Prefix()
		if prefix != "com.example/img/logo.svg" {
			t.Errorf("resource prefix = %q", prefix)
		}
		return "", nil
	})
	target, rejection, err := p.check(t.Context(), "https://example.com/img//logo.svg?next=//")
	if target != "https://example.com/img/logo.svg?next=//" || rejection != nil || err != nil {
		t.Fatalf("resource check: %q, %v, %v", target, rejection, err)
	}

	for _, tc := range []struct {
		detail, message string
	}{
		{"net::ERR_CONNECTION_REFUSED", "navigation: net::ERR_CONNECTION_REFUSED"},
		{"HTTP 404", "navigation: HTTP 404"},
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
