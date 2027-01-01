package webdeps

import (
	"maps"
	"slices"
	"strings"
	"testing"
)

const testHash = "sha256-9o6gHA0NAxos3eYvdMk7GezdlRqHRar8k/J6UfvzrS0="

const replayRelease = `{"name":"replaywebpage","version":"2.6.1","dist":{"tarball":"https://registry.npmjs.org/replaywebpage/-/replaywebpage-2.6.1.tgz"}}`

const replayLock = `"replaywebpage@workspace:.":
  dependencies:
    "@webrecorder/wabac": "npm:^2.29.1"
"@webrecorder/wabac@npm:^1.0.0":
  resolution: "@webrecorder/wabac@npm:1.2.0"
"@webrecorder/wabac@npm:^2.29.0, @webrecorder/wabac@npm:^2.29.1":
  resolution: "@webrecorder/wabac@npm:2.29.3"
`

func replayConfig() Config {
	return Config{
		NPM:      map[string]string{"replaywebpageSrc": "replaywebpage"},
		WabacSrc: "github:webrecorder/wabac.js",
	}
}

func TestResolve(t *testing.T) {
	config := replayConfig()
	config.NPM["htmxSrc"] = "htmx.org"
	get := func(url string) ([]byte, error) {
		switch url {
		case "https://registry.npmjs.org/htmx.org/latest":
			return []byte(`{"name":"htmx.org","version":"2.0.11","dist":{"tarball":"https://registry.npmjs.org/htmx.org/-/htmx.org-2.0.11.tgz"}}`), nil
		case "https://registry.npmjs.org/replaywebpage/latest":
			return []byte(replayRelease), nil
		case "https://raw.githubusercontent.com/webrecorder/replayweb.page/v2.6.1/yarn.lock":
			return []byte(replayLock), nil
		default:
			t.Fatalf("unexpected URL %s", url)
			return nil, nil
		}
	}
	prefetch := func(ref string) (Source, error) {
		switch ref {
		case "github:webrecorder/wabac.js/v2.29.3":
			return Source{Type: "github", Owner: "webrecorder", Repo: "wabac.js", Rev: strings.Repeat("a", 40), NarHash: testHash}, nil
		case "https://registry.npmjs.org/htmx.org/-/htmx.org-2.0.11.tgz",
			"https://registry.npmjs.org/replaywebpage/-/replaywebpage-2.6.1.tgz":
			return Source{Type: "tarball", URL: ref, NarHash: testHash}, nil
		default:
			t.Fatalf("unexpected Nix ref %s", ref)
			return Source{}, nil
		}
	}
	sources, err := config.Resolve(get, prefetch)
	if err != nil {
		t.Fatal(err)
	}
	lock := Lock{Sources: sources, Yarn: Yarn{CacheHash: testHash, MissingHashes: map[string]string{}}}
	packages, err := config.Packages(lock)
	want := []Package{{"htmx.org", "2.0.11"}, {"replaywebpage", "2.6.1"}}
	if err != nil || !slices.Equal(packages, want) {
		t.Fatalf("packages after update = %v, %v", packages, err)
	}

	for name, edit := range map[string]func(*Lock){
		"missing source": func(l *Lock) { delete(l.Sources, "htmxSrc") },
		"stale source":   func(l *Lock) { l.Sources["oldSrc"] = Source{} },
		"wrong package":  func(l *Lock) { l.Sources["htmxSrc"] = l.Sources["replaywebpageSrc"] },
		"missing hash": func(l *Lock) {
			source := l.Sources["htmxSrc"]
			source.NarHash = ""
			l.Sources["htmxSrc"] = source
		},
		"unlocked worker": func(l *Lock) {
			source := l.Sources["wabacSrc"]
			source.Rev = "v2.29.3"
			l.Sources["wabacSrc"] = source
		},
		"missing cache hash":  func(l *Lock) { l.Yarn.CacheHash = "" },
		"missing Yarn hashes": func(l *Lock) { l.Yarn.MissingHashes = nil },
	} {
		t.Run(name, func(t *testing.T) {
			bad := lock
			bad.Sources = maps.Clone(sources)
			edit(&bad)
			if _, err := config.Packages(bad); err == nil {
				t.Fatal("accepted inconsistent lock")
			}
		})
	}
}

func TestResolveRejectsInvalidDeclarations(t *testing.T) {
	for name, edit := range map[string]func(*Config){
		"no UI":            func(c *Config) { delete(c.NPM, "replaywebpageSrc") },
		"versioned npm":    func(c *Config) { c.NPM["htmxSrc"] = "htmx.org@2.0.8" },
		"versioned worker": func(c *Config) { c.WabacSrc += "/v2.29.3" },
		"worker conflict":  func(c *Config) { c.NPM["wabacSrc"] = "other" },
	} {
		t.Run(name, func(t *testing.T) {
			config := replayConfig()
			edit(&config)
			if _, err := config.Resolve(nil, nil); err == nil {
				t.Fatal("accepted invalid declaration")
			}
		})
	}
}

func TestResolveRejectsInconsistentReleases(t *testing.T) {
	for name, release := range map[string]string{
		"missing version":  "{}",
		"wrong host":       strings.Replace(replayRelease, "registry.npmjs.org", "example.org", 1),
		"wrong package":    strings.Replace(replayRelease, "replaywebpage", "other", 1),
		"wrong version":    strings.Replace(replayRelease, "2.6.1", "2.6.2", 1),
		"floating version": strings.ReplaceAll(replayRelease, "2.6.1", "latest"),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := replayConfig().Resolve(func(url string) ([]byte, error) {
				if !strings.HasSuffix(url, "/latest") {
					t.Fatalf("resolved worker for invalid release")
				}
				return []byte(release), nil
			}, nil)
			if err == nil {
				t.Fatal("accepted invalid release")
			}
		})
	}
}

func TestWorkerVersionRejectsInvalidLocks(t *testing.T) {
	for _, lock := range []string{
		"{}",
		strings.Replace(replayLock, "npm:^2.29.1", "npm:^3", 1),
		strings.Replace(replayLock, "npm:2.29.3", "npm:^2.29.1", 1),
		replayLock + `"@webrecorder/wabac@npm:^2.29.1":
  resolution: "@webrecorder/wabac@npm:2.30.0"
`,
	} {
		if _, err := workerVersion([]byte(lock)); err == nil {
			t.Fatalf("accepted invalid yarn.lock:\n%s", lock)
		}
	}
}
