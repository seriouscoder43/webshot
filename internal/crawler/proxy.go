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

// allowed checks browser requests early so denied subresources can be recorded.
// egressd checks policy independently before forwarding each request.
func (p *proxy) allowed(ctx context.Context, raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return &capture.Failure{Code: "invalid_url", Cause: link.ErrInvalid}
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
		return &capture.Failure{Code: "https_required"}
	}

	l, err := link.Parse(raw)
	if err != nil {
		return &capture.Failure{Code: "invalid_url", Cause: err}
	}

	reason, err := p.policy.Policy(
		ctx,
		l.Prefix(),
		p.config.AllowlistOnly,
	)
	if err != nil {
		return err
	}

	if reason != "" {
		return capture.PolicyFailure(reason)
	}

	return nil
}
