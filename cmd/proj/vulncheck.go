package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

const osvAddress = "https://api.osv.dev"

// vulncheck runs every scan and reports all of their failures together.
func vulncheck(ctx context.Context, root string) error {
	var errs []error

	fmt.Println("== Go modules")
	if err := execute(
		ctx,
		root,
		"govulncheck",
		"-tags",
		"integration,browserintegration",
		"./...",
	); err != nil {
		errs = append(errs, fmt.Errorf("Go modules: %w", err))
	}
	if err := execute(
		ctx,
		filepath.Join(root, "cmd/capture-abi-probe"),
		"govulncheck",
		"./...",
	); err != nil {
		errs = append(errs, fmt.Errorf("capture-abi-probe module: %w", err))
	}

	fmt.Println("== Vendored npm assets")
	if err := vulncheckNpm(ctx, root, osvAddress); err != nil {
		errs = append(errs, fmt.Errorf("npm assets: %w", err))
	}

	fmt.Println("== Image contents")
	if err := vulncheckImages(ctx, root); err != nil {
		errs = append(errs, fmt.Errorf("image contents: %w", err))
	}

	return errors.Join(errs...)
}

type npmPackage struct {
	Name    string
	Version string
}

var npmTarball = regexp.MustCompile(`^https://registry\.npmjs\.org/([a-z0-9][a-z0-9._-]*)/-/([a-z0-9][a-z0-9._-]*)-([0-9][0-9A-Za-z.+-]*)\.tgz$`)

// npmInputs returns the packages of devenv inputs fetched from the npm registry.
func npmInputs(path string) ([]npmPackage, error) {
	var devenv struct {
		Inputs map[string]struct {
			URL string `yaml:"url"`
		} `yaml:"inputs"`
	}
	if err := readYAML(path, &devenv); err != nil {
		return nil, err
	}

	var packages []npmPackage
	for name, input := range devenv.Inputs {
		if !strings.HasPrefix(input.URL, "https://registry.npmjs.org/") {
			continue
		}
		match := npmTarball.FindStringSubmatch(input.URL)
		if match == nil || match[1] != match[2] {
			return nil, fmt.Errorf("input %s: unrecognized npm tarball URL %q", name, input.URL)
		}
		packages = append(packages, npmPackage{
			Name:    match[1],
			Version: match[3],
		})
	}
	slices.SortFunc(packages, func(a, b npmPackage) int {
		return strings.Compare(a.Name, b.Name)
	})
	return packages, nil
}

type osvQuery struct {
	Package osvPackage `json:"package"`
	Version string     `json:"version"`
}

type osvPackage struct {
	Ecosystem string `json:"ecosystem"`
	Name      string `json:"name"`
}

type osvBatchResponse struct {
	Results []struct {
		Vulns []struct {
			ID string `json:"id"`
		} `json:"vulns"`
		NextPageToken string `json:"next_page_token"`
	} `json:"results"`
}

func vulncheckNpm(ctx context.Context, root, address string) error {
	packages, err := npmInputs(filepath.Join(root, "devenv.yaml"))
	if err != nil {
		return err
	}
	if len(packages) == 0 {
		return fmt.Errorf("devenv.yaml has no npm inputs")
	}
	findings, err := osvFindings(ctx, address, packages)
	if err != nil {
		return err
	}
	for _, finding := range findings {
		fmt.Println(finding)
	}
	if len(findings) != 0 {
		return fmt.Errorf("%d known vulnerabilities", len(findings))
	}
	fmt.Printf("No vulnerabilities found in %d packages.\n", len(packages))
	return nil
}

// osvFindings returns one line per vulnerability affecting the packages.
func osvFindings(ctx context.Context, address string, packages []npmPackage) ([]string, error) {
	queries := make([]osvQuery, len(packages))
	for i, pkg := range packages {
		queries[i] = osvQuery{
			Package: osvPackage{
				Ecosystem: "npm",
				Name:      pkg.Name,
			},
			Version: pkg.Version,
		}
	}
	body, err := json.Marshal(map[string][]osvQuery{"queries": queries})
	if err != nil {
		return nil, err
	}

	data, status, err := httpPost(
		ctx,
		address+"/v1/querybatch",
		"application/json",
		body,
	)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("OSV query returned HTTP %d: %s", status, data)
	}
	var response osvBatchResponse
	if err := json.Unmarshal(data, &response); err != nil {
		return nil, fmt.Errorf("OSV response: %w", err)
	}
	if len(response.Results) != len(packages) {
		return nil, fmt.Errorf("OSV returned %d results for %d packages", len(response.Results), len(packages))
	}

	var findings []string
	for i, result := range response.Results {
		pkg := packages[i]
		if result.NextPageToken != "" {
			return nil, fmt.Errorf("OSV results for %s@%s are paginated", pkg.Name, pkg.Version)
		}
		for _, vuln := range result.Vulns {
			findings = append(findings, fmt.Sprintf(
				"%s@%s: %s https://osv.dev/vulnerability/%s",
				pkg.Name,
				pkg.Version,
				vuln.ID,
				vuln.ID,
			))
		}
	}
	return findings, nil
}

// Image archives do not reference their store paths, so vulnix scans the
// runtime closure of the imageContents output instead.
func vulncheckImages(ctx context.Context, root string) error {
	link := "build/vulncheck/contents"
	if err := os.MkdirAll(filepath.Join(root, "build/vulncheck"), 0700); err != nil {
		return err
	}
	if err := nixBuild(ctx, root, "imageContents", link); err != nil {
		return err
	}
	return withNVDMirror(ctx, root, func(mirror string) error {
		return execute(
			ctx,
			root,
			"vulnix",
			"--mirror",
			mirror,
			"--cache-dir",
			filepath.Join(root, "build/cache/vulnix"),
			"--whitelist",
			filepath.Join(root, "deploy/security/vulnix.toml"),
			"--closure",
			link,
		)
	})
}
