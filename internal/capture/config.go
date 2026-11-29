package capture

import (
	"fmt"
	"net/url"
	"regexp"
	"slices"

	"github.com/seriouscoder43/webshot/internal/config"
)

// Config carries trusted orchestration settings for Kubernetes and the worker
// protocol. ProtocolIP is resolved by the controller for each Pod creation.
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

// LoadConfig requires a digest-pinned worker image, a generation for node
// selection, and explicit trust and endpoint settings.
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
		return s, fmt.Errorf("invalid capture proxy endpoint")
	}

	if !regexp.MustCompile(`^[^@\s]+@sha256:[a-f0-9]{64}$`).MatchString(s.Image) || s.ScratchMiB <= 0 || s.ScratchMiB > 4096 {
		return s, fmt.Errorf("capture image digest and bounded scratch size required")
	}

	if !regexp.MustCompile(`^[a-f0-9]{40}$`).MatchString(s.Generation) || s.ProtocolCA == "" || s.EgressCA == "" {
		return s, fmt.Errorf("public trust files and verified generation required")
	}

	return s, nil
}
