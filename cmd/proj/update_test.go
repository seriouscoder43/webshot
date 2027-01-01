package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/seriouscoder43/webshot/internal/webdeps"
)

func TestPrefetchedSource(t *testing.T) {
	const hash = "sha256-kULFYzvziQrt8i0N6UyigzaQktFcq+sHKMBZXafnFy8="
	data := `{"hash":"` + hash + `","locked":{"type":"github","owner":"webrecorder","repo":"wabac.js","rev":"8dd8b4ec2f8cd73a6ac204999ad16c81340c8218","lastModified":1798599301}}`
	got, err := prefetchedSource([]byte(data))
	want := webdeps.Source{
		Type: "github", Owner: "webrecorder", Repo: "wabac.js",
		Rev: "8dd8b4ec2f8cd73a6ac204999ad16c81340c8218", NarHash: hash,
	}
	if err != nil || got != want {
		t.Fatalf("GitHub source = %+v, %v", got, err)
	}
	for _, invalid := range []string{
		`{"locked":{"type":"github"}}`,
		`{"hash":"one","locked":{"type":"tarball","narHash":"another"}}`,
	} {
		if _, err := prefetchedSource([]byte(invalid)); err == nil {
			t.Fatalf("accepted invalid prefetch result %s", invalid)
		}
	}
}

// Exercise the same declarations, pins and JSON formatting used by the task.
func TestWebLock(t *testing.T) {
	root := filepath.Join("..", "..")
	config, err := webInputs(root)
	if err != nil {
		t.Fatal(err)
	}
	var lock webdeps.Lock
	if err := readJSON(filepath.Join(root, webLock), &lock); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Packages(lock); err != nil {
		t.Fatalf("%s: %v", webLock, err)
	}
	path := filepath.Join(t.TempDir(), webLock)
	if err := writeSortedJSON(path, lock); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(filepath.Join(root, webLock))
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("re-encoding %s changed its contents: %v", webLock, err)
	}
}

func TestStageUpdate(t *testing.T) {
	root := t.TempDir()
	pins := []string{"devenv.lock", webLock}
	write := func(dir, name, value string) {
		t.Helper()
		if err := atomicWrite(filepath.Join(dir, name), []byte(value), 0644); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"devenv.yaml", "devenv.nix", "deploy/build.nix", "patches/worker.patch", "web_ui/index.html", "sql/schema/migration.sql", "schema/api.yaml"} {
		write(root, name, "source")
	}
	check := func(name, want string) {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(root, name))
		if err != nil || string(data) != want {
			t.Fatalf("%s = %q, %v, want %q", name, data, err, want)
		}
	}
	// A checkout with only the declarations can create both locks.
	if err := stageUpdate(root, func(dir string) error {
		for _, name := range pins {
			write(dir, name, "original")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	stage := func(dir string) {
		for _, name := range pins {
			write(dir, name, "updated")
			check(name, "original")
		}
	}

	failure := errors.New("worker build failed")
	if err := stageUpdate(root, func(dir string) error {
		stage(dir)
		return failure
	}); !errors.Is(err, failure) {
		t.Fatalf("build failure = %v", err)
	}
	if err := stageUpdate(root, func(dir string) error {
		stage(dir)
		return os.Remove(filepath.Join(dir, webLock))
	}); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing staged lock = %v", err)
	}
	for _, name := range pins {
		check(name, "original")
	}
	for name, original := range map[string]string{"devenv.yaml": "source", "devenv.lock": "original", webLock: "original"} {
		err := stageUpdate(root, func(dir string) error {
			stage(dir)
			write(root, name, "edited")
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Fatalf("concurrent edit to %s: %v", name, err)
		}
		check(name, "edited")
		write(root, name, original)
		for _, pin := range pins {
			check(pin, "original")
		}
	}

	if err := stageUpdate(root, func(dir string) error {
		stage(dir)
		write(dir, "devenv.nix", "temporary")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	check("devenv.nix", "source")
	check("devenv.yaml", "source")
	for _, name := range pins {
		check(name, "updated")
	}

	before := make(map[string]os.FileInfo)
	for _, name := range pins {
		info, err := os.Stat(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		before[name] = info
	}
	if err := stageUpdate(root, func(string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	for _, name := range pins {
		info, err := os.Stat(filepath.Join(root, name))
		if err != nil || !os.SameFile(info, before[name]) {
			t.Fatalf("replaced unchanged %s: %v", name, err)
		}
	}
}
