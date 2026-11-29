// Package certificates reads one complete revision of a projected TLS Secret.
package certificates

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Load pins the certificate and key to the same projected Secret revision so
// rotation cannot mix them. It requires a current certificate whose IsCA
// value matches ca.
func Load(certPath, keyPath string, ca bool) (tls.Certificate, error) {
	if filepath.Dir(certPath) != filepath.Dir(keyPath) {
		return tls.Certificate{}, fmt.Errorf("TLS certificate and key must share a directory")
	}

	resolved, err := filepath.EvalSymlinks(certPath)
	if err != nil {
		return tls.Certificate{}, err
	}

	cert, err := tls.LoadX509KeyPair(
		resolved,
		filepath.Join(filepath.Dir(resolved), filepath.Base(keyPath)),
	)
	if err != nil {
		return cert, err
	}

	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return cert, err
	}

	if time.Now().Before(leaf.NotBefore) || !time.Now().Before(leaf.NotAfter) || leaf.IsCA != ca {
		return cert, fmt.Errorf("TLS certificate validity or purpose mismatch")
	}

	cert.Leaf = leaf

	return cert, nil
}

// PublicCA checks the PEM certificates and their validity before returning
// the bundle as a worker trust snapshot.
func PublicCA(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	remaining := data
	count := 0

	for len(remaining) > 0 {
		block, rest := pem.Decode(remaining)
		if block == nil {
			return nil, fmt.Errorf("invalid public CA bundle")
		}

		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil || block.Type != "CERTIFICATE" {
			return nil, fmt.Errorf("invalid public CA certificate")
		}

		if !cert.IsCA || time.Now().Before(cert.NotBefore) || !time.Now().Before(cert.NotAfter) {
			return nil, fmt.Errorf("public CA validity or purpose mismatch")
		}

		remaining = bytes.TrimSpace(rest)
		count++
	}

	if count == 0 {
		return nil, fmt.Errorf("empty public CA bundle")
	}

	return data, nil
}
