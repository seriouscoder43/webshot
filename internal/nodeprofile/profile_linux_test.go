package nodeprofile

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func profile(t *testing.T) Profile {
	t.Helper()
	data := []byte(`{"defaultAction":"SCMP_ACT_ALLOW"}`)
	path := filepath.Join(t.TempDir(), "source")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	p, err := Load(path, fmt.Sprintf("%x", sha256.Sum256(data)))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestInstallImmutable(t *testing.T) {
	p := profile(t)
	dir := t.TempDir()
	for range 2 {
		if err := p.Install(dir); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.Check(dir); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, p.name())
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("corrupted"), 0444); err != nil {
		t.Fatal(err)
	}
	if err := p.Install(dir); err == nil {
		t.Fatal("installer replaced a differing profile")
	}
	if err := p.Check(dir); err == nil {
		t.Fatal("corrupted profile passed readiness")
	}
}

func TestInstallRejectsSymlink(t *testing.T) {
	p := profile(t)
	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(target, p.Data, 0444); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, p.name())); err != nil {
		t.Fatal(err)
	}
	if err := p.Install(dir); err == nil {
		t.Fatal("installer followed a profile symlink")
	}
	if err := p.Install(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("installer created an unmounted directory")
	}
	if _, err := Load(target, "invalid"); err == nil {
		t.Fatal("invalid digest accepted")
	}
	if _, err := Load(target, fmt.Sprintf("%064x", 0)); err == nil {
		t.Fatal("differing digest accepted")
	}
}
