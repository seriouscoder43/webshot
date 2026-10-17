package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestGuestArgumentsRemainLiteral(t *testing.T) {
	args := []string{
		"", "a b", "a'b", "line\nbreak", "$HOME", "$(exit 9)", "`exit 9`", "; exit 9", "--name=hello",
	}
	cmd := exec.CommandContext(
		t.Context(),
		"bash",
		"--noprofile",
		"--norc",
		"-c",
		"printf '%s\\0' "+shellQuote(args...),
	)
	data, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Join(args, "\x00") + "\x00"
	if string(data) != want {
		t.Fatalf("guest arguments changed: %q", data)
	}
}

func TestLockCancellationAndRelease(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry.lock")
	first, err := lockFile(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if second, err := lockFile(ctx, path); !errors.Is(err, context.DeadlineExceeded) {
		if second != nil {
			second.Close()
		}
		t.Fatalf("contended lock did not honor cancellation: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second, err := lockFile(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	second.Close()
}

func TestCleanupRetainsReferencedAndCurrentImages(t *testing.T) {
	ref := func(name string) string {
		return "localhost:5001/webshot/" + name + "@sha256:" + strings.Repeat("a", 64)
	}
	values := imageValues{Images: map[string]string{"webshotd": ref("webshotd")}}
	var pods podImages
	data := []byte(`{"items":[{"spec":{"containers":[{"image":"localhost:5001/webshot/captured@sha256:pod"}],"initContainers":[{"image":"localhost:5001/webshot/prepare-node@sha256:init"}],"ephemeralContainers":[{"image":"localhost:5001/webshot/replayprobe@sha256:debug"}]}}]}`)
	if err := json.Unmarshal(data, &pods); err != nil {
		t.Fatal(err)
	}
	containers := []criContainer{
		{ImageRef: "running-id"},
		{ImageRef: "localhost:5001/webshot/egressd:stopped"},
	}
	images := []criImage{
		{
			ID:          "running-id",
			RepoTags:    []string{"localhost:5001/webshot/captured:old"},
			RepoDigests: []string{ref("captured")},
		},
		{
			ID:          "stopped-id",
			RepoTags:    []string{"localhost:5001/webshot/egressd:stopped"},
			RepoDigests: []string{ref("egressd")},
		},
		{
			ID:          "current-id",
			RepoTags:    []string{"localhost:5001/webshot/migrate:current"},
			RepoDigests: []string{ref("migrate")},
		},
		{
			ID:          "obsolete-id",
			RepoTags:    []string{"localhost:5001/webshot/fixtures:old"},
			RepoDigests: []string{ref("fixtures")},
		},
		{
			ID:       "foreign-id",
			RepoTags: []string{"localhost:5001/webshot/fixtures:shared", "other/fixtures:latest"},
		},
		{ID: "untagged-id"},
	}
	registry := []registryImage{
		{Ref: ref("webshotd"), Tag: "old"},
		{Ref: ref("captured"), Tag: "old"},
		{Ref: ref("egressd"), Tag: "old"},
		{Ref: ref("migrate"), Tag: "old"},
		{Ref: ref("migrate"), Tag: "current"},
		{Ref: ref("fixtures"), Tag: "old"},
		{Ref: ref("fixtures"), Tag: "older"},
	}
	protected := protectedImages(values, pods, containers, images)
	obsolete, ids := obsoleteImages(
		protected,
		map[string]imageSource{"migrate": {Tag: "current"}},
		registry,
		images,
	)
	if len(obsolete) != 1 || obsolete[0].Ref != ref("fixtures") || !slices.Equal(
		ids,
		[]string{"obsolete-id"},
	) {
		t.Fatalf("unsafe cleanup candidates: %+v %v", obsolete, ids)
	}
	for _, reference := range []string{
		"localhost:5001/webshot/captured@sha256:pod",
		"localhost:5001/webshot/prepare-node@sha256:init",
		"localhost:5001/webshot/replayprobe@sha256:debug",
	} {
		if !protected[reference] {
			t.Fatalf("Pod reference lost: %s", reference)
		}
	}
}

func TestIncompletePublicationPreservesValues(t *testing.T) {
	root := t.TempDir()
	tag := strings.Repeat("a", 32)
	digest := "sha256:" + strings.Repeat("a", 64)
	sources := map[string]imageSource{
		"captured": {Archive: "/nix/store/captured.tar.gz", Tag: tag},
		"webshotd": {Archive: "/nix/store/webshotd.tar.gz", Tag: tag},
	}
	if err := writeJSON(filepath.Join(root, "build/images/bundle/sources.json"), sources); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "build/dev/images.yaml")
	original := []byte("existing values\n")
	if err := atomicWrite(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"captured", "webshotd"} {
		for _, suffix := range []string{".digest", "-" + tag + ".digest"} {
			if err := atomicWrite(
				filepath.Join(root, "build/dev/published", name+suffix),
				[]byte(digest+"\n"),
				0600,
			); err != nil {
				t.Fatal(err)
			}
		}
	}
	other := "sha256:" + strings.Repeat("b", 64)
	if err := atomicWrite(
		filepath.Join(root, "build/dev/published/webshotd.digest"),
		[]byte(other+"\n"),
		0600,
	); err != nil {
		t.Fatal(err)
	}
	if err := writeImageValues(t.Context(), root); err == nil {
		t.Fatal("accepted a digest from a different build")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, original) {
		t.Fatal("incomplete publication replaced the Helm values")
	}
}

func TestIndexRejectsWrongNativeManifests(t *testing.T) {
	digests := []string{"sha256:" + strings.Repeat("a", 64), "sha256:" + strings.Repeat("b", 64)}
	valid := `{"manifests":[{"digest":"` + digests[0] + `","platform":{"os":"linux","architecture":"amd64"}},{"digest":"` + digests[1] + `","platform":{"os":"linux","architecture":"arm64"}}]}`
	if err := validateIndex([]byte(valid), digests); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{
		"wrong digest": strings.ReplaceAll(valid, digests[1], digests[0]),
		"wrong OS":     strings.ReplaceAll(valid, `"linux"`, `"windows"`),
		"same arch":    strings.ReplaceAll(valid, `"arm64"`, `"amd64"`),
		"empty":        `{"manifests":[]}`,
	} {
		t.Run(name, func(t *testing.T) {
			if err := validateIndex([]byte(data), digests); err == nil {
				t.Fatal("accepted mismatched native manifests")
			}
		})
	}
}

func TestRuntimeCleanupRejectsUnrelatedPaths(t *testing.T) {
	root := t.TempDir()
	vm := &devVM{state: root}
	unrelated := filepath.Join(root, "valuable")
	if err := os.Mkdir(unrelated, 0700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{unrelated, "/", "nix-vm.relative"} {
		if err := atomicWrite(filepath.Join(root, "runtime"), []byte(path+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := vm.cleanRuntime(); err == nil {
			t.Fatalf("accepted unrelated runtime path %s", path)
		}
	}
	link := filepath.Join(root, "nix-vm.symlink")
	if err := os.Symlink(unrelated, link); err != nil {
		t.Fatal(err)
	}
	if err := atomicWrite(filepath.Join(root, "runtime"), []byte(link+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := vm.cleanRuntime(); err == nil {
		t.Fatal("accepted a symlink as the runtime directory")
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Fatal("unrelated data was removed", err)
	}
}

func TestInvalidForwardArguments(t *testing.T) {
	for _, args := range [][]string{nil, {"run"}, {"start", "extra"}, {"unknown"}} {
		if err := forwardCommand(t.Context(), t.TempDir(), args); err == nil {
			t.Fatalf("accepted invalid forward arguments: %v", args)
		}
	}
}
