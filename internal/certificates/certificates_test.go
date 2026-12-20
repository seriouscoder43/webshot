package certificates

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestProjectedRenewal(t *testing.T) {
	dir := t.TempDir()
	write := func(revision string, serial int64, expires time.Time) {
		t.Helper()
		target := filepath.Join(dir, revision)

		if err := os.Mkdir(target, 0700); err != nil {
			t.Fatal(err)
		}

		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}

		cert := &x509.Certificate{
			SerialNumber:          big.NewInt(serial),
			NotBefore:             time.Now().Add(-time.Hour),
			NotAfter:              expires,
			BasicConstraintsValid: true,
			IsCA:                  true,
		}
		der, err := x509.CreateCertificate(
			rand.Reader,
			cert,
			cert,
			&key.PublicKey,
			key,
		)
		if err != nil {
			t.Fatal(err)
		}

		private, err := x509.MarshalECPrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}

		for name, data := range map[string][]byte{
			"tls.crt": pem.EncodeToMemory(&pem.Block{
				Type:  "CERTIFICATE",
				Bytes: der,
			}),
			"tls.key": pem.EncodeToMemory(&pem.Block{
				Type:  "EC PRIVATE KEY",
				Bytes: private,
			}),
		} {
			if err := os.WriteFile(filepath.Join(target, name), data, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	activate := func(revision string) {
		t.Helper()

		if err := os.Symlink(revision, filepath.Join(dir, "..next")); err != nil {
			t.Fatal(err)
		}

		if err := os.Rename(
			filepath.Join(dir, "..next"),
			filepath.Join(dir, "..data"),
		); err != nil {
			t.Fatal(err)
		}
	}
	write("one", 1, time.Now().Add(time.Hour))
	write("two", 2, time.Now().Add(time.Hour))
	write("expired", 3, time.Now().Add(-time.Minute))

	for _, name := range []string{"tls.crt", "tls.key"} {
		if err := os.Symlink("..data/"+name, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}

	activate("one")
	load := func() int64 {
		t.Helper()
		cert, err := LoadCA(
			filepath.Join(dir, "tls.crt"),
			filepath.Join(dir, "tls.key"),
		)
		if err != nil {
			t.Fatal(err)
		}

		return cert.Leaf.SerialNumber.Int64()
	}
	if load() != 1 {
		t.Fatal("initial revision")
	}

	activate("two")

	if load() != 2 {
		t.Fatal("replacement revision was not loaded")
	}

	activate("expired")

	if _, err := LoadCA(
		filepath.Join(dir, "tls.crt"),
		filepath.Join(dir, "tls.key"),
	); err == nil {
		t.Fatal("expired replacement used stale material")
	}

	activate("two")

	if err := os.WriteFile(
		filepath.Join(dir, "two/tls.key"),
		[]byte("broken"),
		0600,
	); err != nil {
		t.Fatal(err)
	}

	if _, err := LoadCA(
		filepath.Join(dir, "tls.crt"),
		filepath.Join(dir, "tls.key"),
	); err == nil {
		t.Fatal("invalid replacement used stale material")
	}
}
