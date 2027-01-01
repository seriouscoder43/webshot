// Package webdeps resolves the web assets declared in devenv.yaml.
package webdeps

import (
	"encoding/json/v2"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

const registry = "https://registry.npmjs.org/"

var (
	npmName    = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)
	githubRepo = regexp.MustCompile(`^github:[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	version    = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?(\+[0-9A-Za-z.-]+)?$`)
	revision   = regexp.MustCompile(`^[0-9a-f]{40}$`)
	nixHash    = regexp.MustCompile(`^sha256-[A-Za-z0-9+/]{43}=$`)
)

type Config struct {
	NPM      map[string]string `yaml:"npm"`
	WabacSrc string            `yaml:"wabacSrc"`
}

type Package struct {
	Name    string
	Version string
}

// Source contains the immutable fetchTree attributes from nix flake prefetch.
type Source struct {
	Type    string `json:"type"`
	URL     string `json:"url,omitempty"`
	Owner   string `json:"owner,omitempty"`
	Repo    string `json:"repo,omitempty"`
	Rev     string `json:"rev,omitempty"`
	NarHash string `json:"narHash"`
}

type Lock struct {
	Sources map[string]Source `json:"sources"`
	Yarn    Yarn              `json:"yarn"`
}

type Yarn struct {
	CacheHash     string            `json:"cacheHash"`
	MissingHashes map[string]string `json:"missingHashes"`
}

func (c Config) validate() error {
	if c.NPM["replaywebpageSrc"] != "replaywebpage" {
		return fmt.Errorf("expected nondevenv.npm.replaywebpageSrc to name replaywebpage")
	}
	if !githubRepo.MatchString(c.WabacSrc) {
		return fmt.Errorf("invalid nondevenv.wabacSrc %q", c.WabacSrc)
	}
	for key, name := range c.NPM {
		if key == "" || key == "wabacSrc" || !npmName.MatchString(name) {
			return fmt.Errorf("invalid nondevenv.npm entry %q = %q", key, name)
		}
	}
	return nil
}

func tarballPrefix(name string) string {
	return registry + name + "/-/" + name + "-"
}

func (s Source) matchesWorker(repo string) bool {
	return s.Type == "github" && "github:"+s.Owner+"/"+s.Repo == repo &&
		revision.MatchString(s.Rev) && nixHash.MatchString(s.NarHash)
}

// Packages checks the lock against the declarations and returns the npm
// versions actually used by the build for the OSV scan.
func (c Config) Packages(lock Lock) ([]Package, error) {
	if err := c.validate(); err != nil {
		return nil, err
	}
	if len(lock.Sources) != len(c.NPM)+1 {
		return nil, fmt.Errorf("source list differs from devenv.yaml")
	}
	if !lock.Sources["wabacSrc"].matchesWorker(c.WabacSrc) {
		return nil, fmt.Errorf("invalid wabacSrc pin")
	}
	if !nixHash.MatchString(lock.Yarn.CacheHash) || lock.Yarn.MissingHashes == nil {
		return nil, fmt.Errorf("invalid wabac.js Yarn hashes")
	}
	var packages []Package
	for _, key := range slices.Sorted(maps.Keys(c.NPM)) {
		name, source := c.NPM[key], lock.Sources[key]
		file, ok := strings.CutPrefix(source.URL, tarballPrefix(name))
		v, tgz := strings.CutSuffix(file, ".tgz")
		if !ok || !tgz || !version.MatchString(v) || source.Type != "tarball" || !nixHash.MatchString(source.NarHash) {
			return nil, fmt.Errorf("invalid %s pin for %s", key, name)
		}
		packages = append(packages, Package{Name: name, Version: v})
	}
	return packages, nil
}

// Resolve selects npm releases, then pins the worker selected by the UI.
// The worker's own yarn.lock supplies the remaining hashes in Lock.Yarn.
func (c Config) Resolve(get func(string) ([]byte, error), prefetch func(string) (Source, error)) (map[string]Source, error) {
	if err := c.validate(); err != nil {
		return nil, err
	}
	sources := make(map[string]Source)
	var replay string
	for _, key := range slices.Sorted(maps.Keys(c.NPM)) {
		name := c.NPM[key]
		body, err := get(registry + name + "/latest")
		if err != nil {
			return nil, err
		}
		var release struct {
			Name    string `json:"name"`
			Version string `json:"version"`
			Dist    struct {
				Tarball string `json:"tarball"`
			} `json:"dist"`
		}
		if err := json.Unmarshal(body, &release); err != nil {
			return nil, fmt.Errorf("%s metadata: %w", name, err)
		}
		url := tarballPrefix(name) + release.Version + ".tgz"
		if release.Name != name || !version.MatchString(release.Version) || release.Dist.Tarball != url {
			return nil, fmt.Errorf("invalid npm release for %s: %q", name, release.Dist.Tarball)
		}
		source, err := prefetch(url)
		if err != nil {
			return nil, err
		}
		if source.Type != "tarball" || source.URL != url || !nixHash.MatchString(source.NarHash) {
			return nil, fmt.Errorf("unexpected Nix source for %s", url)
		}
		sources[key] = source
		if key == "replaywebpageSrc" {
			replay = release.Version
		}
	}
	lock, err := get("https://raw.githubusercontent.com/webrecorder/replayweb.page/v" + replay + "/yarn.lock")
	if err != nil {
		return nil, err
	}
	worker, err := workerVersion(lock)
	if err != nil {
		return nil, fmt.Errorf("ReplayWeb.page %s yarn.lock: %w", replay, err)
	}
	sources["wabacSrc"], err = prefetch(c.WabacSrc + "/v" + worker)
	if err != nil {
		return nil, err
	}
	if !sources["wabacSrc"].matchesWorker(c.WabacSrc) {
		return nil, fmt.Errorf("unexpected Nix source for %s", c.WabacSrc)
	}
	return sources, nil
}

// The replay UI and worker must use the same release. Yarn can combine
// multiple dependency selectors into one entry or lock several versions.
func workerVersion(data []byte) (string, error) {
	const worker = "@webrecorder/wabac"
	var entries map[string]struct {
		Dependencies map[string]string `yaml:"dependencies"`
		Resolution   string            `yaml:"resolution"`
	}
	if err := yaml.Unmarshal(data, &entries); err != nil {
		return "", err
	}
	selector := entries["replaywebpage@workspace:."].Dependencies[worker]
	if selector == "" {
		return "", fmt.Errorf("missing %s dependency", worker)
	}
	var result string
	for key, entry := range entries {
		if !slices.Contains(strings.Split(key, ", "), worker+"@"+selector) {
			continue
		}
		resolved, ok := strings.CutPrefix(entry.Resolution, worker+"@npm:")
		if !ok || !version.MatchString(resolved) || result != "" {
			return "", fmt.Errorf("invalid or ambiguous %s resolution for %s", worker, selector)
		}
		result = resolved
	}
	if result == "" {
		return "", fmt.Errorf("missing %s resolution for %s", worker, selector)
	}
	return result, nil
}
