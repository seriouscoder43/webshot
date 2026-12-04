package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

const osvAddress = "https://api.osv.dev"

type vulnerabilityFindings string

func (findings vulnerabilityFindings) Error() string {
	return string(findings)
}

// vulncheck runs every scan and reports all of their failures together.
func vulncheck(ctx context.Context, root string, reportOnly bool) error {
	fmt.Println("== Go modules")
	modulesErr := vulncheckGo(ctx, root, "-tags", "integration,browserintegration")
	probeErr := vulncheckGo(ctx, filepath.Join(root, "cmd/capture-abi-probe"))

	fmt.Println("== Vendored npm assets")
	npmErr := vulncheckNpm(ctx, root, osvAddress)

	fmt.Println("== Image contents")
	imageErr := vulncheckImages(ctx, root)

	return errors.Join(
		vulncheckResult("Go modules", modulesErr, reportOnly),
		vulncheckResult("capture-abi-probe module", probeErr, reportOnly),
		vulncheckResult("npm assets", npmErr, reportOnly),
		vulncheckResult("image contents", imageErr, reportOnly),
	)
}

func vulncheckResult(scan string, err error, reportOnly bool) error {
	if err == nil {
		return nil
	}
	if _, found := err.(vulnerabilityFindings); reportOnly && found {
		fmt.Printf("Warning: %s: %v\n", scan, err)
		return nil
	}
	return fmt.Errorf("%s: %w", scan, err)
}

// vulncheckGo fails on vulnerabilities reachable from the module in dir.
func vulncheckGo(ctx context.Context, dir string, flags ...string) error {
	args := append([]string{"govulncheck", "-format", "json"}, flags...)
	data, err := output(ctx, dir, append(args, "./...")...)
	if err != nil {
		return err
	}
	blocks, err := govulnReport(bytes.NewReader(data))
	if err != nil {
		return err
	}
	return reportFindings(blocks, "No reachable vulnerabilities in "+filepath.Base(dir)+".")
}

// reportFindings prints the findings and fails when there are any.
func reportFindings(findings []string, clean string) error {
	if len(findings) == 0 {
		fmt.Println(clean)
		return nil
	}
	for _, finding := range findings {
		fmt.Println(finding)
	}
	return vulnerabilityFindings(fmt.Sprintf("%d known vulnerabilities", len(findings)))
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
	return reportFindings(findings, fmt.Sprintf("No vulnerabilities found in %d packages.", len(packages)))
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
