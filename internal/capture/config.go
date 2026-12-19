package capture

import (
	"fmt"
	"net/url"
	"regexp"
	"slices"

	"github.com/seriouscoder43/webshot/internal/config"
)

// Config holds the Kubernetes and capture protocol settings for webshotd.
// Before creating each Pod, webshotd resolves its Service IP into ProtocolIP.
type Config struct {
	ProtocolIP     string `yaml:"-"`
	ProtocolCA     string `yaml:"protocol_ca"`
	EgressCA       string `yaml:"egress_ca"`
	Generation     string `yaml:"generation"`
	Namespace      string `yaml:"namespace"`
	Image          string `yaml:"image"`
	API            string `yaml:"kubernetes_api"`
	TokenFile      string `yaml:"kubernetes_token_file"`
	CAFile         string `yaml:"kubernetes_ca_file"`
	ProtocolURL    string `yaml:"protocol_url"`
	ProtocolListen string `yaml:"protocol_listen"`
	TLSCert        string `yaml:"tls_cert"`
	TLSKey         string `yaml:"tls_key"`
	ProxyURL       string `yaml:"proxy_url"`
	SeccompProfile string `yaml:"seccomp_profile"`
	ScratchMiB     int64  `yaml:"scratch_mib"`
}

// LoadConfig checks the captured image digest, node verification generation,
// CA certificates and Service endpoints.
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
			s.ProtocolListen,
			s.TLSCert,
			s.TLSKey,
			s.SeccompProfile,
		},
		"",
	) {
		return s, fmt.Errorf("missing capture deployment setting")
	}

	for _, v := range []string{s.API, s.ProtocolURL} {
		u, e := url.Parse(v)
		if e != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
			return s, fmt.Errorf("internal endpoints must be HTTPS")
		}
	}

	u, e := url.Parse(s.ProxyURL)
	if e != nil || u.Scheme != "http" || u.Host == "" || u.User != nil {
		return s, fmt.Errorf("invalid egressd proxy endpoint")
	}

	if !regexp.MustCompile(`^[^@\s]+@sha256:[a-f0-9]{64}$`).MatchString(s.Image) || s.ScratchMiB <= 0 || s.ScratchMiB > 4096 {
		return s, fmt.Errorf("captured image digest and scratch size of 1 to 4096 MiB required")
	}

	if !regexp.MustCompile(`^[a-f0-9]{40}$`).MatchString(s.Generation) || s.ProtocolCA == "" || s.EgressCA == "" {
		return s, fmt.Errorf("webshotd and egressd CA files and verification generation required")
	}

	return s, nil
}
