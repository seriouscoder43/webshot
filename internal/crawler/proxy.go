package crawler

import (
	"context"
	"errors"
	"strings"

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

func (p *proxy) allowed(ctx context.Context, raw string) error {
	normalized := raw

	if suffix, ok := strings.CutPrefix(raw, "ws://"); ok {
		normalized = "http://" + suffix
	}

	if suffix, ok := strings.CutPrefix(raw, "wss://"); ok {
		normalized = "https://" + suffix
	}

	if p.config.HTTPSOnly && !strings.HasPrefix(normalized, "https://") {
		return errors.New("non-HTTPS fetch blocked")
	}

	l, err := link.Parse(normalized, p.config.URLBytesMax)
	if err != nil {
		return err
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
		return errors.New(reason)
	}

	return nil
}
