package crawler

import (
	"context"
	"testing"

	"github.com/seriouscoder43/webshot/internal/config"
)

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
				return "blocked", nil
			},
		),
	}

	for _, raw := range []string{
		"https://example.com/path",
		"file:///etc/passwd",
		"http://127.0.0.1/",
		"https://[::1]/",
	} {
		if e := p.allowed(t.Context(), raw); e == nil {
			t.Errorf("allowed %s", raw)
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

	if e := p.allowed(t.Context(), "http://example.com"); e == nil {
		t.Fatal("HTTP allowed in HTTPS-only mode")
	}
}
