package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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

func TestInvalidForwardArguments(t *testing.T) {
	for _, args := range [][]string{nil, {"run"}, {"start", "extra"}, {"unknown"}} {
		if err := forwardCommand(t.Context(), t.TempDir(), args); err == nil {
			t.Fatalf("accepted invalid forward arguments: %v", args)
		}
	}
}

func TestNpmInputs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "devenv.yaml")
	data := `inputs:
  nixpkgs:
    url: github:NixOS/nixpkgs/nixos-unstable
  htmxSrc:
    url: https://registry.npmjs.org/htmx.org/-/htmx.org-2.0.8.tgz
    flake: false
  jsonEncSrc:
    url: https://registry.npmjs.org/htmx-ext-json-enc/-/htmx-ext-json-enc-2.0.3.tgz
    flake: false
`
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	packages, err := npmInputs(path)
	if err != nil {
		t.Fatal(err)
	}
	want := []npmPackage{
		{Name: "htmx-ext-json-enc", Version: "2.0.3"},
		{Name: "htmx.org", Version: "2.0.8"},
	}
	if !slices.Equal(packages, want) {
		t.Fatalf("packages = %v, want %v", packages, want)
	}

	for _, url := range []string{
		"https://registry.npmjs.org/htmx.org/-/nunjucks-3.2.4.tgz",
		"https://registry.npmjs.org/@scope/pkg/-/pkg-1.0.0.tgz",
		"https://registry.npmjs.org/htmx.org/-/htmx.org-latest.tgz",
	} {
		data := "inputs:\n  src:\n    url: " + url + "\n"
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := npmInputs(path); err == nil {
			t.Fatalf("accepted npm URL %s", url)
		}
	}
}

func TestOSVFindings(t *testing.T) {
	packages := []npmPackage{
		{Name: "htmx.org", Version: "2.0.8"},
		{Name: "nunjucks", Version: "3.2.3"},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Queries []osvQuery `json:"queries"`
		}
		if r.Method != http.MethodPost || r.URL.Path != "/v1/querybatch" {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		if err := json.UnmarshalRead(r.Body, &request); err != nil || len(request.Queries) != 2 {
			http.Error(w, "unexpected queries", http.StatusBadRequest)
			return
		}
		query := request.Queries[1]
		if query.Package.Ecosystem != "npm" ||
			query.Package.Name != "nunjucks" ||
			query.Version != "3.2.3" {
			http.Error(w, "unexpected query", http.StatusBadRequest)
			return
		}
		w.Write([]byte(`{"results":[{},{"vulns":[{"id":"GHSA-x77j-w7wf-fjmw","modified":"2024-01-01T00:00:00Z"}]}]}`))
	}))
	defer server.Close()

	findings, err := osvFindings(t.Context(), server.URL, packages)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"nunjucks@3.2.3: GHSA-x77j-w7wf-fjmw https://osv.dev/vulnerability/GHSA-x77j-w7wf-fjmw"}
	if !slices.Equal(findings, want) {
		t.Fatalf("findings = %q, want %q", findings, want)
	}

	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer failing.Close()
	if _, err := osvFindings(t.Context(), failing.URL, packages); err == nil {
		t.Fatal("accepted a failed OSV response")
	}
}

func TestNVDFeedConversion(t *testing.T) {
	feed := `{"timestamp":"2026-10-22T00:00:15+00:00","cve_items":[{"id":"CVE-2025-0001","configurations":[]},{"id":"CVE-2025-0002"}],"cve_count":2}`
	sum := sha256.Sum256([]byte(feed))
	meta, err := parseNVDFeedMeta([]byte(fmt.Sprintf(
		"lastModifiedDate:2026-10-21T21:17:31+00:00\nsize:%d\nxzSize:1\nsha256:%X\n",
		len(feed),
		sum,
	)))
	if err != nil {
		t.Fatal(err)
	}

	target := filepath.Join(t.TempDir(), "nvdcve-2.0-2025.json.gz")
	if err := writeNVDFeed(strings.NewReader(feed), meta, target); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(target)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	decompressed, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	var converted struct {
		Vulnerabilities []struct {
			CVE struct {
				ID string `json:"id"`
			} `json:"cve"`
		} `json:"vulnerabilities"`
	}
	if err := json.UnmarshalRead(decompressed, &converted); err != nil {
		t.Fatal(err)
	}
	if len(converted.Vulnerabilities) != 2 ||
		converted.Vulnerabilities[0].CVE.ID != "CVE-2025-0001" ||
		converted.Vulnerabilities[1].CVE.ID != "CVE-2025-0002" {
		t.Fatalf("converted feed = %+v", converted)
	}

	tampered := strings.Replace(feed, "0002", "0003", 1)
	rejected := filepath.Join(t.TempDir(), "nvdcve-2.0-2025.json.gz")
	if err := writeNVDFeed(strings.NewReader(tampered), meta, rejected); err == nil {
		t.Fatal("accepted a feed with a different digest")
	}
	if _, err := os.Stat(rejected); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rejected feed was written: %v", err)
	}

	for _, invalid := range []string{`[]`, `{"cve_items":{}}`, `{"timestamp":"x"}`, `{"cve_items":[1]}`} {
		if err := convertNVDFeed(strings.NewReader(invalid), io.Discard); err == nil {
			t.Fatalf("converted invalid feed %s", invalid)
		}
	}
	if _, err := parseNVDFeedMeta([]byte("size:10\n")); err == nil {
		t.Fatal("accepted metadata without a digest")
	}
}

func TestNVDFeedNames(t *testing.T) {
	want := []string{"2021", "2022", "2023", "2024", "2025", "2026", "modified"}
	if names := nvdFeedNames(2026); !slices.Equal(names, want) {
		t.Fatalf("names = %v, want %v", names, want)
	}
}
