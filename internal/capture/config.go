package capture

import (
	"fmt"
	"net/url"
	"regexp"
	"slices"

	"github.com/BurntSushi/toml"
)

type Config struct {
	ProtocolIP     string `toml:"-"`
	ProtocolCA     string `toml:"protocol_ca"`
	EgressCA       string `toml:"egress_ca"`
	Generation     string `toml:"generation"`
	Namespace      string `toml:"namespace"`
	Image          string `toml:"image"`
	API            string `toml:"kubernetes_api"`
	TokenFile      string `toml:"kubernetes_token_file"`
	CAFile         string `toml:"kubernetes_ca_file"`
	ProtocolURL    string `toml:"protocol_url"`
	ProtocolListen string `toml:"protocol_listen"`
	TLSCert        string `toml:"tls_cert"`
	TLSKey         string `toml:"tls_key"`
	ProxyURL       string `toml:"proxy_url"`
	SeccompProfile string `toml:"seccomp_profile"`
	ScratchMiB     int64  `toml:"scratch_mib"`
}

func LoadConfig(path string) (Config, error) {
	var s Config
	md, err := toml.DecodeFile(path, &s)
	if err != nil {
		return s, err
	}

	if len(md.Undecoded()) != 0 {
		return s, fmt.Errorf("unknown capture configuration: %v", md.Undecoded())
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
