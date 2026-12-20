package crawler

import (
	"context"
	"net/url"

	"github.com/seriouscoder43/webshot/internal/capture"
	"github.com/seriouscoder43/webshot/internal/config"
	"github.com/seriouscoder43/webshot/internal/link"
)

type Policy interface {
	Policy(context.Context, string, bool) (string, error)
}

type proxy struct {
	config config.Config
	policy Policy
}

// check returns a rejection with the reason to report for a blocked main
// document. An error means the policy lookup itself failed.
func (p *proxy) check(
	ctx context.Context,
	raw string,
) (rejection *capture.Failure, err error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return &capture.Failure{Code: "invalid_url", Cause: link.ErrInvalid}, nil
	}

	// Check WebSocket handshakes against the corresponding HTTP policy.
	switch u.Scheme {
	case "ws":
		u.Scheme = "http"
		raw = u.String()
	case "wss":
		u.Scheme = "https"
		raw = u.String()
	}

	if p.config.HTTPSOnly && u.Scheme != "https" {
		return &capture.Failure{Code: "https_required"}, nil
	}

	l, err := link.Parse(raw)
	if err != nil {
		return &capture.Failure{Code: "invalid_url", Cause: err}, nil
	}

	reason, err := p.policy.Policy(
		ctx,
		l.Prefix(),
		p.config.AllowlistOnly,
	)
	if err != nil {
		return nil, err
	}

	if reason != "" {
		return capture.PolicyFailure(reason), nil
	}

	return nil, nil
}
