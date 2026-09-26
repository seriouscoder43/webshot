package storage

import (
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"uuid"

	"github.com/seriouscoder43/webshot/internal/config"
)

// DownloadURL points directly to object storage, including when behind a TLS proxy.
func DownloadURL(
	c config.Config,
	r *http.Request,
	id uuid.UUID,
) (string, error) {
	if c.S3Mode == "external" {
		return c.PublicBaseURL + "/" + id.String() + ".wacz", nil
	}

	u, err := url.Parse(c.PublicBaseURL)
	if err != nil {
		return "", err
	}

	u.Path = strings.TrimRight(u.Path, "/") + "/" + id.String() + ".wacz"
	u.RawPath = ""
	u.RawQuery = ""
	u.Fragment = ""
	first := func(s string) string {
		v, _, _ := strings.Cut(s, ",")

		return strings.TrimSpace(v)
	}
	header := r.Host
	forwarded, hasForwarded := r.Header["X-Forwarded-Host"]
	if hasForwarded {
		header = strings.Join(forwarded, ",")
	}

	header = first(header)
	h, err := url.Parse("http://" + header)
	if err != nil || header == "" || h.Hostname() == "" || h.Path != "" ||
		h.RawQuery != "" ||
		h.Fragment != "" ||
		h.User != nil {
		return "", fmt.Errorf("invalid request host")
	}

	port := u.Port()
	if hasForwarded {
		port = h.Port()
	}

	u.Host = h.Hostname()
	if strings.Contains(u.Host, ":") {
		u.Host = "[" + u.Host + "]"
	}

	if port != "" {
		u.Host = net.JoinHostPort(h.Hostname(), port)
	}

	if values, ok := r.Header["X-Forwarded-Proto"]; ok {
		proto := strings.ToLower(first(strings.Join(values, ",")))
		if proto != "http" && proto != "https" {
			return "", fmt.Errorf("invalid forwarded protocol")
		}

		u.Scheme = proto
	} else if hasForwarded && c.HTTPSOnly {
		u.Scheme = "https"
	}

	return u.String(), nil
}
