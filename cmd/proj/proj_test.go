package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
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
		t.Fatal("incomplete image push replaced the Helm values")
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

func TestVulncheckReportOnly(t *testing.T) {
	finding := vulnerabilityFindings("unreviewed CVEs: 4 with matching versions")
	if err := vulncheckResult("image contents", finding, true); err != nil {
		t.Fatalf("finding failed the CI scan: %v", err)
	}
	if err := vulncheckResult("image contents", finding, false); !errors.Is(err, finding) {
		t.Fatalf("strict scan returned %v, want the finding", err)
	}

	scanErr := errors.New("NVD download failed")
	if err := vulncheckResult("image contents", errors.Join(finding, scanErr), true); !errors.Is(err, scanErr) {
		t.Fatalf("CI scan returned %v, want the scan error", err)
	}
}

func TestGovulnReport(t *testing.T) {
	stream := `{"config":{"scanner_name":"govulncheck"}}
{"osv":{"id":"GO-2026-6610","summary":"HTTP/2 transport crash"}}
{"osv":{"id":"GO-2026-6443","summary":"gRPC issue"}}
{"finding":{"osv":"GO-2026-6443","fixed_version":"v1.83.2","trace":[{"module":"google.golang.org/grpc","version":"v1.83.1"}]}}
{"finding":{"osv":"GO-2026-6610","fixed_version":"v0.60.0","trace":[
  {"module":"golang.org/x/net","version":"v0.58.0","package":"golang.org/x/net/http2","function":"RoundTrip","receiver":"*Transport"},
  {"module":"stdlib","package":"net/http","function":"RoundTrip","receiver":"*Transport"},
  {"module":"m","package":"m/internal/egress","function":"forward","receiver":"*Gateway","position":{"filename":"internal/egress/gateway.go","line":369}},
  {"module":"m","package":"m/internal/egress","function":"ServeHTTP","receiver":"*Gateway","position":{"filename":"internal/egress/gateway.go","line":303}}]}}
{"finding":{"osv":"GO-2026-6610","fixed_version":"v0.60.0","trace":[
  {"module":"golang.org/x/net","version":"v0.58.0","package":"golang.org/x/net/http2","function":"ReadFrame","receiver":"*Framer"},
  {"module":"m","package":"m/internal/kube","function":"Finalize","receiver":"*Client","position":{"filename":"internal/kube/client.go","line":487}}]}}
`
	blocks, err := govulnReport(strings.NewReader(stream))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"GO-2026-6610 golang.org/x/net@v0.58.0, fixed in v0.60.0\n" +
		"  HTTP/2 transport crash\n" +
		"  internal/kube/client.go:487: kube.Client.Finalize calls http2.Framer.ReadFrame\n" +
		"  https://pkg.go.dev/vuln/GO-2026-6610"}
	if !slices.Equal(blocks, want) {
		t.Fatalf("blocks = %q, want %q", blocks, want)
	}

	if _, err := govulnReport(strings.NewReader(`{"finding":`)); err == nil {
		t.Fatal("accepted truncated govulncheck output")
	}
}

func TestNVDFeed(t *testing.T) {
	feed := `{"timestamp":"2026-10-22T00:00:15+00:00","cve_items":[
 {"id":"CVE-2025-0001","vulnStatus":"Analyzed","configurations":[{"nodes":[{"negate":false,"cpeMatch":[
  {"vulnerable":true,"criteria":"cpe:2.3:a:gnu:glibc:*:*:*:*:*:*:*:*","versionEndExcluding":"2.45"}]}]}],
  "metrics":{"cvssMetricV31":[{"type":"Primary","cvssData":{"baseScore":7.5}},{"type":"Secondary","cvssData":{"baseScore":9.1}}],"cvssMetricV2":[{"cvssData":{"baseScore":10}}]}},
 {"id":"CVE-2025-0002"}],"cve_count":2}`
	sum := sha256.Sum256([]byte(feed))
	meta, err := parseNVDFeedMeta(fmt.Appendf(
		nil,
		"lastModifiedDate:2026-10-21T21:17:31+00:00\nsize:%d\nxzSize:1\nsha256:%X\n",
		len(feed),
		sum,
	))
	if err != nil {
		t.Fatal(err)
	}
	if err := verifyNVDFeed(strings.NewReader(feed), meta); err != nil {
		t.Fatal(err)
	}
	if err := verifyNVDFeed(strings.NewReader(strings.Replace(feed, "0002", "0003", 1)), meta); err == nil {
		t.Fatal("accepted a feed with a different digest")
	}
	if _, err := parseNVDFeedMeta([]byte("size:10\n")); err == nil {
		t.Fatal("accepted metadata without a digest")
	}

	var records []nvdCVE
	if err := decodeNVDFeed(strings.NewReader(feed), func(record nvdCVE) error {
		records = append(records, record)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(records) != 2 || records[0].ID != "CVE-2025-0001" || records[1].ID != "CVE-2025-0002" {
		t.Fatalf("records = %+v", records)
	}
	if match := records[0].Configurations[0].Nodes[0].CPEMatch[0]; !match.Vulnerable || match.VersionEndExcluding != "2.45" {
		t.Fatalf("criterion = %+v", match)
	}
	if score, ok := records[0].Metrics.score(); !ok || score != 9.1 {
		t.Fatalf("score = %v, %v, want 9.1", score, ok)
	}
	if _, ok := records[1].Metrics.score(); ok {
		t.Fatal("scored a record without metrics")
	}

	for _, invalid := range []string{`[]`, `{"cve_items":{}}`, `{"timestamp":"x"}`, `{"cve_items":[1]}`, `{"cve_items":[{}]}`, `{"cve_items":[{"id":"x"}`} {
		if err := decodeNVDFeed(strings.NewReader(invalid), func(nvdCVE) error { return nil }); err == nil {
			t.Fatalf("decoded invalid feed %s", invalid)
		}
	}
}

func TestCompareVersions(t *testing.T) {
	for _, test := range []struct {
		a, b string
		want int
	}{
		{"2.4.19", "2.4.20", -1},
		{"2.4.19", "2.4.2", 1},
		{"1.10", "1.9", 1},
		{"2.4", "2.4.0", 0},
		{"2.4", "2.4.1", -1},
		{"1.0rc1", "1.0", -1},
		{"1.0-beta", "1.0", -1},
		{"1.0", "1.0.1", -1},
		{"1.1.1w", "1.1.1", 1},
		{"1.1.1w", "1.1.1v", 1},
		{"156.0.8078.47", "156.0.8087.47", -1},
		{"5.42.3", "5.42.3-RC1", 1},
		{"007", "7", 0},
		{"1.2a", "1.2.1", -1},
		{"0-unstable-2025-09-10", "0", 1},
	} {
		if got := compareVersions(test.a, test.b); got != test.want {
			t.Errorf("compareVersions(%q, %q) = %d, want %d", test.a, test.b, got, test.want)
		}
		if got := compareVersions(test.b, test.a); got != -test.want {
			t.Errorf("compareVersions(%q, %q) = %d, want %d", test.b, test.a, got, -test.want)
		}
	}
}

func TestCPEMatch(t *testing.T) {
	name, err := parseCPE(`cpe:2.3:a:openprinting:CUPS:2.4.19:-:*:*:*:*:*:*`)
	if err != nil {
		t.Fatal(err)
	}
	if name != (cpeName{Vendor: "openprinting", Product: "cups", Version: "2.4.19", Update: "-"}) {
		t.Fatalf("name = %+v", name)
	}
	if escaped, err := parseCPE(`cpe:2.3:a:nodejs:node\:js:*:*:*:*:*:*:*:*`); err != nil || escaped.Product != "node:js" {
		t.Fatalf("escaped = %+v, %v", escaped, err)
	}
	for _, invalid := range []string{"cpe:2.3:a:x:y", "cpe:2.2:a:x:y:*:*:*:*:*:*:*:*", `cpe:2.3:a:x:y:*:*:*:*:*:*:*:*\`} {
		if _, err := parseCPE(invalid); err == nil {
			t.Fatalf("parsed %q", invalid)
		}
	}

	any := cpeName{Version: "*", Update: "*"}
	for _, test := range []struct {
		match   nvdCPEMatch
		name    cpeName
		version string
		update  string
		want    matchKind
		bound   string
	}{
		{nvdCPEMatch{VersionEndExcluding: "2.4.20"}, any, "2.4.19", "*", versionedMatch, ""},
		{nvdCPEMatch{VersionEndExcluding: "2.4.20"}, any, "2.4.20", "*", noMatch, ""},
		{nvdCPEMatch{VersionEndIncluding: "2.4.20"}, any, "2.4.20", "*", versionedMatch, ""},
		{nvdCPEMatch{VersionStartIncluding: "2.0", VersionEndExcluding: "2.4.2"}, any, "2.4.19", "*", noMatch, ""},
		{nvdCPEMatch{VersionStartExcluding: "2.4.19"}, any, "2.4.19", "*", noMatch, ""},
		{nvdCPEMatch{}, any, "1.0", "*", unversionedMatch, ""},
		{nvdCPEMatch{}, cpeName{Version: "-", Update: "*"}, "1.0", "*", unversionedMatch, ""},
		{nvdCPEMatch{}, cpeName{Version: "1.8.1", Update: "*"}, "1.8.2", "*", noMatch, ""},
		{nvdCPEMatch{}, cpeName{Version: "2.44", Update: "-"}, "2.44.0", "*", versionedMatch, ""},
		{nvdCPEMatch{}, cpeName{Version: "9.9", Update: "p1"}, "9.9", "p1", versionedMatch, ""},
		{nvdCPEMatch{}, cpeName{Version: "9.9", Update: "p1"}, "9.9", "p2", noMatch, ""},
		{nvdCPEMatch{}, cpeName{Version: "1.0", Update: "rc1"}, "1.0", "*", noMatch, ""},
		{nvdCPEMatch{VersionEndExcluding: "2025-01-13"}, any, "9.0.2", "*", incomparableMatch, "< 2025-01-13"},
		{nvdCPEMatch{VersionEndExcluding: "2023-09-12"}, any, "2023-10-01", "*", noMatch, ""},
		{nvdCPEMatch{VersionStartIncluding: "17", VersionEndExcluding: "2023-09-12"}, any, "16.2.0", "*", noMatch, ""},
		{nvdCPEMatch{VersionEndIncluding: "0.8-4"}, any, "0.8", "*", incomparableMatch, "<= 0.8-4"},
		{nvdCPEMatch{VersionEndIncluding: "0.8-4"}, any, "0.9", "*", noMatch, ""},
		{nvdCPEMatch{VersionEndIncluding: "0.8-4"}, any, "0.8-4", "*", versionedMatch, ""},
		{nvdCPEMatch{}, cpeName{Version: "20230912", Update: "*"}, "16.2.0", "*", incomparableMatch, "= 20230912"},
	} {
		kind, bound := test.match.affects(test.name, test.version, test.update)
		if kind != test.want || bound != test.bound {
			t.Errorf("%+v %+v affects %s %s = %v %q, want %v %q", test.match, test.name, test.version, test.update, kind, bound, test.want, test.bound)
		}
	}
}

func TestRuntimePackages(t *testing.T) {
	show := `{"version":4,"derivations":{
 "a-libssh2-1.11.1.drv":{"name":"libssh2-1.11.1","outputs":{"out":{"path":"b-libssh2-1.11.1"},"dev":{"path":"c-libssh2-1.11.1-dev"}},"env":{},
  "structuredAttrs":{"pname":"libssh2","version":"1.11.1","patches":["/nix/store/d-CVE-2026-55199.patch","/nix/store/e-libssh-unconst-backport.patch"]}},
 "f-avahi-0.8.drv":{"name":"avahi-0.8","outputs":{"out":{"path":"g-avahi-0.8"}},
  "env":{"pname":"avahi","version":"0.8","patches":"/nix/store/h-cve-2021-3502.patch /nix/store/i-fix-pc-file.patch"}},
 "j-zlib-1.3.2.drv":{"name":"zlib-1.3.2","outputs":{"out":{"path":"k-zlib-1.3.2"}},
  "env":{"pname":"zlib","version":"1.3.2","patches":"/nix/store/l-CVE-2023-45853.patch"}},
 "m-glibc-2.44-57.drv":{"name":"glibc-2.44-57","outputs":{"out":{"path":"n-glibc-2.44-57"}},
  "env":{"pname":"glibc","version":"2.44-57"}},
 "o-fonts.conf.drv":{"name":"fonts.conf","outputs":{"out":{"path":"p-fonts.conf"}},"env":{}}
}}`
	identifiers := `[
 {"drvPath":"/nix/store/m-glibc-2.44-57.drv","vendor":"gnu","product":"glibc","version":"2.44","update":"*"},
 {"drvPath":"/nix/store/f-avahi-0.8.drv","product":"avahi"},
 {"drvPath":"/nix/store/j-zlib-1.3.2.drv","vendor":"zlib","product":"zlib","version":"1.3.2","update":"*"}
]`
	packages, unnamed, err := runtimePackages(
		[]byte(show),
		[]byte(identifiers),
		[]string{"/nix/store/b-libssh2-1.11.1", "/nix/store/g-avahi-0.8", "/nix/store/n-glibc-2.44-57", "/nix/store/p-fonts.conf"},
	)
	if err != nil {
		t.Fatal(err)
	}
	want := []runtimePackage{
		{
			Name:       "avahi-0.8",
			Pname:      "avahi",
			Version:    "0.8",
			Product:    "avahi",
			CPEVersion: "0.8",
			CPEUpdate:  "*",
			Patched:    map[string]bool{"CVE-2021-3502": true},
		},
		{
			Name:       "glibc-2.44-57",
			Pname:      "glibc",
			Version:    "2.44-57",
			Vendor:     "gnu",
			Product:    "glibc",
			CPEVersion: "2.44",
			CPEUpdate:  "*",
			Patched:    map[string]bool{},
		},
		{
			Name:       "libssh2-1.11.1",
			Pname:      "libssh2",
			Version:    "1.11.1",
			Product:    "libssh2",
			CPEVersion: "1.11.1",
			CPEUpdate:  "*",
			Patched:    map[string]bool{"CVE-2026-55199": true},
		},
	}
	if !slices.EqualFunc(packages, want, func(a, b runtimePackage) bool {
		return a.Name == b.Name &&
			a.Pname == b.Pname &&
			a.Version == b.Version &&
			a.Vendor == b.Vendor &&
			a.Product == b.Product &&
			a.CPEVersion == b.CPEVersion &&
			a.CPEUpdate == b.CPEUpdate &&
			maps.Equal(a.Patched, b.Patched)
	}) {
		t.Fatalf("packages = %+v, want %+v", packages, want)
	}
	if !slices.Equal(unnamed, []string{"fonts.conf"}) {
		t.Fatalf("unnamed = %v", unnamed)
	}
}

func TestResolveAndMatchProducts(t *testing.T) {
	packages := []runtimePackage{
		{Name: "glibc-2.44-57", Pname: "glibc", Vendor: "gnu", Product: "glibc", CPEVersion: "2.44", CPEUpdate: "*"},
		{Name: "jq-1.8.2", Pname: "jq", Version: "1.8.2", Product: "jq", CPEVersion: "1.8.2", CPEUpdate: "*", Patched: map[string]bool{"CVE-2026-0003": true}},
		{Name: "cups-2.4.19", Pname: "cups", Product: "cups", CPEVersion: "2.4.19", CPEUpdate: "*"},
		{Name: "pixman-0.46.4", Pname: "pixman", Product: "pixman", CPEVersion: "0.46.4", CPEUpdate: "*"},
	}
	mappings := map[string]productMapping{
		"cups": {Package: "cups", Products: []string{"openprinting:cups"}, Reason: "Apple's CUPS versions differ."},
	}
	index := newNVDIndex(candidateProducts(packages, mappings))
	for _, record := range []nvdCVE{
		nvdRecord("CVE-2026-0001", 7.5, "cpe:2.3:a:gnu:glibc:*:*:*:*:*:*:*:*", "2.45"),
		nvdRecord("CVE-2026-0002", 5.0, "cpe:2.3:a:jqlang:jq:*:*:*:*:*:*:*:*", "1.8.3"),
		nvdRecord("CVE-2026-0003", 9.0, "cpe:2.3:a:jqlang:jq:*:*:*:*:*:*:*:*", "1.9"),
		nvdRecord("CVE-2022-0004", 6.7, "cpe:2.3:a:apple:cups:*:*:*:*:*:*:*:*", "499.4"),
		nvdRecord("CVE-2026-0005", 3.3, "cpe:2.3:a:openprinting:cups:*:*:*:*:*:*:*:*", "2.4.20"),
		nvdRecord("CVE-2026-0006", 8.0, "cpe:2.3:a:other:glibc:*:*:*:*:*:*:*:*", "9"),
	} {
		if err := index.add(record); err != nil {
			t.Fatal(err)
		}
	}
	unversioned := nvdRecord("CVE-2019-0008", 9.8, "cpe:2.3:a:gnu:glibc:-:*:*:*:*:*:*:*", "")
	unversioned.CVETags = []nvdCVETags{{Tags: []string{"disputed"}}}
	dated := nvdRecord("CVE-2025-0009", 0, "cpe:2.3:a:jqlang:jq:*:*:*:*:*:*:*:*", "2025-01-13")
	dated.Metrics = nvdMetrics{}
	for _, record := range []nvdCVE{unversioned, dated} {
		if err := index.add(record); err != nil {
			t.Fatal(err)
		}
	}
	rejected := nvdRecord("CVE-2026-0007", 9.9, "cpe:2.3:a:jqlang:jq:*:*:*:*:*:*:*:*", "9")
	rejected.VulnStatus = "Rejected"
	if err := index.add(rejected); err != nil {
		t.Fatal(err)
	}

	targets, coverage, err := resolveProducts(packages, mappings, index.vendors)
	if err != nil {
		t.Fatal(err)
	}
	if coverage != (scanCoverage{Packages: 4, NixPkgs: 1, ByName: 1, Mapped: 1, Untracked: 1}) {
		t.Fatalf("coverage = %+v", coverage)
	}
	findings, patched := matchPackages(targets, index)
	if patched != 1 {
		t.Fatalf("patched = %d, want 1", patched)
	}
	sections := imageReport(findings, index.cves)
	want := []reportSection{
		{
			Title:   "Package version matches the NVD criterion",
			Summary: "with matching versions",
			Lines: []string{
				"cups-2.4.19 (openprinting:cups): CVE-2026-0005 3.3",
				"glibc-2.44-57 (gnu:glibc): CVE-2026-0001 7.5",
				"jq-1.8.2 (jqlang:jq): CVE-2026-0002 5.0",
			},
			CVEs: 3,
		},
		{
			Title:   "NVD specifies no version or range",
			Summary: "without a specified version or range",
			Lines:   []string{"glibc-2.44-57 (gnu:glibc): CVE-2019-0008 9.8 disputed"},
			CVEs:    1,
		},
		{
			Title:   "Cannot compare NVD and package versions",
			Summary: "with versions the scanner cannot compare",
			Lines:   []string{"jq-1.8.2 (jqlang:jq): CVE-2025-0009 - (< 2025-01-13)"},
			CVEs:    1,
		},
	}
	if !slices.EqualFunc(sections, want, func(a, b reportSection) bool {
		return a.Title == b.Title && a.Summary == b.Summary && a.CVEs == b.CVEs && slices.Equal(a.Lines, b.Lines)
	}) {
		t.Fatalf("sections = %+v, want %+v", sections, want)
	}

	if _, _, err := resolveProducts(packages, nil, index.vendors); err == nil || !strings.Contains(err.Error(), "apple, openprinting") {
		t.Fatalf("ambiguous product error = %v", err)
	}
	for name, mapping := range map[string]productMapping{
		"glibc":  {Products: []string{"gnu:glibc"}},
		"absent": {Products: []string{}},
		"pixman": {Products: []string{"freedesktop:pixman"}},
	} {
		invalid := maps.Clone(mappings)
		invalid[name] = mapping
		if _, _, err := resolveProducts(packages, invalid, index.vendors); err == nil {
			t.Fatalf("accepted mapping for %s", name)
		}
	}
}

func nvdRecord(id string, score float64, criteria, endExcluding string) nvdCVE {
	record := nvdCVE{
		ID: id,
		Configurations: []nvdConfiguration{{
			Nodes: []nvdNode{{
				CPEMatch: []nvdCPEMatch{{
					Vulnerable:          true,
					Criteria:            criteria,
					VersionEndExcluding: endExcluding,
				}},
			}},
		}},
	}
	record.Metrics.V31 = []nvdMetric{{}}
	record.Metrics.V31[0].CVSSData.BaseScore = score
	return record
}

func TestExceptions(t *testing.T) {
	file := filepath.Join(t.TempDir(), "exceptions.yaml")
	entry := `exceptions:
  - package: jq
    version: 1.8.2
    cves: [CVE-2026-0002]
    reason: Fixed in the 1.8.2 tag.
    evidence: [https://github.com/jqlang/jq/commit/2f09060]
    expires: 2026-12-31
`
	if err := os.WriteFile(file, []byte(entry), 0600); err != nil {
		t.Fatal(err)
	}
	exceptions, err := readExceptions(file)
	if err != nil {
		t.Fatal(err)
	}
	jq := runtimePackage{Name: "jq-1.8.2", Pname: "jq", Version: "1.8.2"}
	findings := []packageFinding{{Package: jq, CVEs: []string{"CVE-2026-0002", "CVE-2026-0009"}}}

	remaining, count, err := applyExceptions(findings, exceptions, time.Date(2026, 12, 31, 23, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if count != 1 || len(remaining) != 1 || !slices.Equal(remaining[0].CVEs, []string{"CVE-2026-0009"}) {
		t.Fatalf("remaining = %+v, count %d", remaining, count)
	}
	if _, _, err := applyExceptions(findings, exceptions, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)); err == nil {
		t.Fatal("accepted an expired exception")
	}
	stale := []packageFinding{{Package: jq, CVEs: []string{"CVE-2026-0009"}}}
	if _, _, err := applyExceptions(stale, exceptions, time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)); err == nil {
		t.Fatal("accepted an exception for a CVE that no longer matches")
	}

	for _, invalid := range []string{
		strings.Replace(entry, "    evidence: [https://github.com/jqlang/jq/commit/2f09060]\n", "", 1),
		strings.Replace(entry, "https://github.com", "http://github.com", 1),
		strings.Replace(entry, "2026-12-31", "31.12.2026", 1),
		strings.Replace(entry, "CVE-2026-0002]", "CVE-2026-0002, CVE-2026-0002]", 1),
		strings.Replace(entry, "reason:", "comment:", 1),
	} {
		if err := os.WriteFile(file, []byte(invalid), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := readExceptions(file); err == nil {
			t.Fatalf("accepted exceptions:\n%s", invalid)
		}
	}
}
