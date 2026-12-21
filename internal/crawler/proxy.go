package crawler

import (
	"context"
	"net/url"

	"github.com/seriouscoder43/webshot/internal/capture"
	"github.com/seriouscoder43/webshot/internal/config"
	"github.com/seriouscoder43/webshot/internal/link"
)

type Policy interface {
	Policy(context.Context, link.Link, bool) (string, error)
}

type proxy struct {
	config config.Config
	policy Policy
}

// check returns the URL approved for the browser to fetch. A rejection
// gives the user-visible reason. An error means the policy lookup failed.
func (p *proxy) check(
	ctx context.Context,
	raw string,
) (target string, rejection *capture.Failure, err error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return "", &capture.Failure{Code: "invalid_url", Cause: link.ErrInvalid}, nil
	}

	// Check WebSocket handshakes against the corresponding HTTP policy.
	scheme := u.Scheme
	switch scheme {
	case "ws":
		u.Scheme = "http"
		raw = u.String()
	case "wss":
		u.Scheme = "https"
		raw = u.String()
	}

	if p.config.HTTPSOnly && u.Scheme != "https" {
		return "", &capture.Failure{Code: "https_required"}, nil
	}

	request, err := link.ParseRequest(raw)
	if err != nil {
		return "", &capture.Failure{Code: "invalid_url", Cause: err}, nil
	}

	reason, err := p.policy.Policy(
		ctx,
		request.Link,
		p.config.AllowlistOnly,
	)
	if err != nil {
		return "", nil, err
	}

	if reason != "" {
		return "", capture.PolicyFailure(reason), nil
	}

	request.Scheme = scheme
	return request.Href(), nil, nil
}
