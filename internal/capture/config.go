package capture

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"slices"

	"github.com/seriouscoder43/webshot/internal/config"
)

// Config holds the Kubernetes and capture protocol settings for webshotd.
type Config struct {
	EgressCA       string `yaml:"egress_ca"`
	Generation     string `yaml:"generation"`
	Namespace      string `yaml:"namespace"`
	Image          string `yaml:"image"`
	API            string `yaml:"kubernetes_api"`
	TokenFile      string `yaml:"kubernetes_token_file"`
	CAFile         string `yaml:"kubernetes_ca_file"`
	ProtocolURL    string `yaml:"protocol_url"`
	ProtocolListen string `yaml:"protocol_listen"`
	ProxyURL       string `yaml:"proxy_url"`
	SeccompProfile string `yaml:"seccomp_profile"`
	ScratchMiB     int64  `yaml:"scratch_mib"`
}

// LoadConfig checks the captured image digest, node verification generation,
// required file paths and Service endpoints.
func LoadConfig(path string) (Config, error) {
	var s Config
	if err := config.DecodeFile(path, &s); err != nil {
		return s, err
	}

	if slices.Contains(
		[]string{
			s.Namespace,
			s.Image,
			s.TokenFile,
			s.CAFile,
			s.EgressCA,
			s.ProtocolListen,
			s.SeccompProfile,
		},
		"",
	) {
		return s, fmt.Errorf("missing capture deployment setting")
	}

	api, err := url.Parse(s.API)
	if err != nil || api.Scheme != "https" || api.Hostname() == "" || api.User != nil {
		return s, fmt.Errorf("Kubernetes API endpoint must be HTTPS")
	}

	if _, err := serviceURL(s.ProtocolURL); err != nil {
		return s, fmt.Errorf("webshotd capture endpoint: %w", err)
	}
	if _, err := serviceURL(s.ProxyURL); err != nil {
		return s, fmt.Errorf("egressd proxy endpoint: %w", err)
	}

	if !regexp.MustCompile(`^[^@\s]+@sha256:[a-f0-9]{64}$`).MatchString(s.Image) || s.ScratchMiB <= 0 || s.ScratchMiB > 4096 {
		return s, fmt.Errorf("captured image digest and scratch size of 1 to 4096 MiB required")
	}

	if !regexp.MustCompile(`^[a-f0-9]{40}$`).MatchString(s.Generation) {
		return s, fmt.Errorf("invalid verification generation")
	}

	return s, nil
}

func serviceURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || raw != "http://"+u.Host {
		return nil, fmt.Errorf("expected an HTTP URL with only a host and optional port")
	}

	return u, nil
}

// ResolveServiceURL gives a capture Pod a literal Service IP because the Pod
// cannot query DNS. Both webshotd and egressd have one IPv4 Service address.
func ResolveServiceURL(ctx context.Context, raw string) (string, error) {
	u, err := serviceURL(raw)
	if err != nil {
		return "", err
	}

	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip4", u.Hostname())
	if err != nil {
		return "", err
	}
	if len(ips) != 1 {
		return "", fmt.Errorf("expected one IPv4 address for %s", u.Hostname())
	}

	host := ips[0].String()
	if port := u.Port(); port != "" {
		host = net.JoinHostPort(host, port)
	}
	u.Host = host

	return u.String(), nil
}
