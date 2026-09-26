package runtime

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/seriouscoder43/webshot/internal/config"
)

func certificate(
	dir, name string,
	hosts []string,
	parent *x509.Certificate,
	signer *ecdsa.PrivateKey,
) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}

	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, nil, err
	}

	t := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: name},
		DNSNames:     hosts,
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter: time.Now().AddDate(
			1,
			0,
			0,
		),
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	if len(hosts) == 0 {
		t.IsCA = true
		t.KeyUsage |= x509.KeyUsageCertSign
		t.ExtKeyUsage = nil
	}

	if parent == nil {
		parent, signer = t, key
	}

	der, err := x509.CreateCertificate(
		rand.Reader,
		t,
		parent,
		&key.PublicKey,
		signer,
	)
	if err != nil {
		return nil, nil, err
	}

	encoded, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, err
	}

	if err = os.WriteFile(
		filepath.Join(dir, name+".key"),
		pem.EncodeToMemory(
			&pem.Block{
				Type:  "EC PRIVATE KEY",
				Bytes: encoded,
			},
		),
		0600,
	); err != nil {
		return nil, nil, err
	}

	if err = os.WriteFile(
		filepath.Join(dir, name+".crt"),
		pem.EncodeToMemory(
			&pem.Block{
				Type:  "CERTIFICATE",
				Bytes: der,
			},
		),
		0600,
	); err != nil {
		return nil, nil, err
	}

	cert, err := x509.ParseCertificate(der)

	return cert, key, err
}

// PrepareFixtures creates a test-only CA trusted exclusively by capture browsers.
func PrepareFixtures(
	ctx context.Context,
	c config.Config,
	state string,
) (string, error) {
	dir := filepath.Join(c.StateDir, "test_pki")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}

	ca, key, err := certificate(
		dir,
		"trusted_root_ca",
		nil,
		nil,
		nil,
	)
	if err != nil {
		return "", err
	}

	if _, _, err = certificate(
		dir,
		"trusted_test_target",
		[]string{
			"test-target",
			"asset.test-target",
		},
		ca,
		key,
	); err != nil {
		return "", err
	}

	if _, _, err = certificate(
		dir,
		"untrusted_test_target",
		[]string{"untrusted.test-target"},
		nil,
		nil,
	); err != nil {
		return "", err
	}

	nss := filepath.Join(dir, "chromium_nssdb")
	if err = os.RemoveAll(nss); err != nil {
		return "", err
	}

	if err = os.MkdirAll(nss, 0700); err != nil {
		return "", err
	}

	if err = command(
		ctx,
		"certutil",
		"-N",
		"-d",
		"sql:"+nss,
		"--empty-password",
	); err != nil {
		return "", err
	}

	if err = command(
		ctx,
		"certutil",
		"-A",
		"-d",
		"sql:"+nss,
		"-n",
		"webshot_test_target_origin_ca",
		"-t",
		"C,,",
		"-i",
		filepath.Join(dir, "trusted_root_ca.crt"),
	); err != nil {
		return "", err
	}

	payload := filepath.Join(state, "nginx_payloads")
	if err = os.MkdirAll(payload, 0755); err != nil {
		return "", err
	}

	if err = os.WriteFile(
		filepath.Join(payload, "invalid-utf8-main-document"),
		[]byte{
			'<',
			'p',
			'>',
			0xff,
			'<',
			'/',
			'p',
			'>',
		},
		0644,
	); err != nil {
		return "", err
	}

	b, err := os.ReadFile(
		filepath.Join(
			c.AssetsDir,
			"nginx",
			"nginx_test.conf",
		),
	)
	if err != nil {
		return "", err
	}

	if c.FixtureUntrustedHTTPSPort != c.FixtureHTTPSPort {
		return "", fmt.Errorf(
			"nginx fixtures use the same port for trusted and untrusted TLS virtual hosts",
		)
	}

	replacer := strings.NewReplacer(
		"__PAYLOAD_DIR__",
		payload,
		"__TRUSTED_CERT__",
		filepath.Join(dir, "trusted_test_target.crt"),
		"__TRUSTED_KEY__",
		filepath.Join(dir, "trusted_test_target.key"),
		"__UNTRUSTED_CERT__",
		filepath.Join(dir, "untrusted_test_target.crt"),
		"__UNTRUSTED_KEY__",
		filepath.Join(dir, "untrusted_test_target.key"),
		"18080",
		strconv.Itoa(c.FixtureHTTPPort),
		"18443",
		strconv.Itoa(c.FixtureHTTPSPort),
	)
	path := filepath.Join(state, "nginx.conf")

	return path, os.WriteFile(
		path,
		[]byte(replacer.Replace(string(b))),
		0600,
	)
}
