package main

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

const (
	productsFile   = "deploy/security/nvd-products.yaml"
	exceptionsFile = "deploy/security/vulncheck-exceptions.yaml"
)

// Image archives do not reference their store paths, so the scan reads the
// runtime closure of the imageContents output instead.
func vulncheckImages(ctx context.Context, root string) error {
	link := "build/vulncheck/contents"
	if err := os.MkdirAll(filepath.Join(root, "build/vulncheck"), 0700); err != nil {
		return err
	}
	if err := nixBuild(ctx, root, "imageContents", link); err != nil {
		return err
	}
	packages, unnamed, err := imageInventory(ctx, root, link)
	if err != nil {
		return err
	}
	mappings, err := readProductMappings(filepath.Join(root, productsFile))
	if err != nil {
		return err
	}
	exceptions, err := readExceptions(filepath.Join(root, exceptionsFile))
	if err != nil {
		return err
	}

	feed, err := nvdFeed(ctx, root)
	if err != nil {
		return err
	}
	index := newNVDIndex(candidateProducts(packages, mappings))
	if err := withDecompressedFeed(ctx, feed, func(records io.Reader) error {
		return decodeNVDFeed(records, index.add)
	}); err != nil {
		return fmt.Errorf("NVD feed: %w", err)
	}

	targets, coverage, err := resolveProducts(packages, mappings, index.vendors)
	if err != nil {
		return err
	}
	fmt.Println(coverage.String(unnamed))

	findings, patched := matchPackages(targets, index)
	if patched != 0 {
		fmt.Printf("Skipped %d CVEs named by nixpkgs patches.\n", patched)
	}
	findings, excepted, err := applyExceptions(findings, exceptions, time.Now())
	if err != nil {
		return err
	}
	if excepted != 0 {
		fmt.Printf("Skipped %d reviewed CVEs listed in %s.\n", excepted, exceptionsFile)
	}

	sections := imageReport(findings, index.cves)
	if len(sections) == 0 {
		fmt.Println("No unreviewed vulnerabilities in image contents.")
		return nil
	}
	var counts []string
	for _, section := range sections {
		fmt.Println(section.Title + ":")
		for _, line := range section.Lines {
			fmt.Println("  " + line)
		}
		counts = append(counts, fmt.Sprintf("%d %s", section.CVEs, section.Summary))
	}
	fmt.Println("Details: https://nvd.nist.gov/vuln/detail/<CVE>")
	return vulnerabilityFindings("unreviewed CVEs: " + strings.Join(counts, ", "))
}

// runtimePackage is a derivation with a pname and version whose outputs are
// in the runtime closure.
type runtimePackage struct {
	// Derivation name, as in pname-version.
	Name    string
	Pname   string
	Version string
	// From nixpkgs' CPE identifiers. Vendor is empty when nixpkgs names none.
	Vendor     string
	Product    string
	CPEVersion string
	CPEUpdate  string
	// CVE IDs named by the derivation's patches.
	Patched map[string]bool
}

// imageInventory returns the runtime packages of the contents at link and the
// names of runtime derivations without a pname and version. The derivations
// come from a fresh evaluation, because the recorded deriver of a substituted
// path need not exist locally.
func imageInventory(ctx context.Context, root, link string) ([]runtimePackage, []string, error) {
	drv, err := output(ctx, root, "nix-instantiate", "deploy/build.nix", "-A", "imageContents")
	if err != nil {
		return nil, nil, err
	}
	show, err := output(ctx, root, "nix", "derivation", "show", "--recursive", strings.TrimSpace(string(drv)))
	if err != nil {
		return nil, nil, err
	}
	identifiers, err := output(
		ctx,
		root,
		"nix-instantiate",
		"--eval",
		"--strict",
		"--json",
		"deploy/build.nix",
		"-A",
		"imageIdentifiers",
	)
	if err != nil {
		return nil, nil, err
	}
	closure, err := output(ctx, root, "nix-store", "--query", "--requisites", link)
	if err != nil {
		return nil, nil, err
	}
	return runtimePackages(show, identifiers, strings.Fields(string(closure)))
}

var cveID = regexp.MustCompile(`(?i)CVE-\d{4}-\d+`)

type nixDerivation struct {
	Name    string               `json:"name"`
	Outputs map[string]nixOutput `json:"outputs"`
	Env     map[string]string    `json:"env"`
	// Present for derivations with structured attributes.
	StructuredAttrs map[string]any `json:"structuredAttrs"`
}

type nixOutput struct {
	Path string `json:"path"`
}

// attribute returns a string attribute from the environment or the
// structured attributes.
func (drv nixDerivation) attribute(name string) string {
	if value, ok := drv.Env[name]; ok {
		return value
	}
	value, _ := drv.StructuredAttrs[name].(string)
	return value
}

func (drv nixDerivation) patches() []string {
	patches := strings.Fields(drv.Env["patches"])
	if list, ok := drv.StructuredAttrs["patches"].([]any); ok {
		for _, patch := range list {
			if patch, ok := patch.(string); ok {
				patches = append(patches, patch)
			}
		}
	}
	return patches
}

// inClosure reports whether any output of the derivation is in the closure.
func (drv nixDerivation) inClosure(closure map[string]bool) bool {
	for _, output := range drv.Outputs {
		if closure[strings.TrimPrefix(output.Path, "/nix/store/")] {
			return true
		}
	}
	return false
}

type nixIdentifier struct {
	DrvPath string `json:"drvPath"`
	Vendor  string `json:"vendor"`
	Product string `json:"product"`
	Version string `json:"version"`
	Update  string `json:"update"`
}

func runtimePackages(show, identifiers []byte, closure []string) ([]runtimePackage, []string, error) {
	var graph struct {
		Derivations map[string]nixDerivation `json:"derivations"`
	}
	if err := json.Unmarshal(show, &graph); err != nil {
		return nil, nil, fmt.Errorf("nix derivation show: %w", err)
	}
	var ids []nixIdentifier
	if err := json.Unmarshal(identifiers, &ids); err != nil {
		return nil, nil, fmt.Errorf("imageIdentifiers: %w", err)
	}
	byPath := map[string]nixIdentifier{}
	for _, id := range ids {
		byPath[strings.TrimPrefix(id.DrvPath, "/nix/store/")] = id
	}
	runtime := map[string]bool{}
	for _, entry := range closure {
		runtime[strings.TrimPrefix(entry, "/nix/store/")] = true
	}

	var packages []runtimePackage
	var unnamed []string
	for drvPath, drv := range graph.Derivations {
		if !drv.inClosure(runtime) {
			continue
		}
		pkg := runtimePackage{
			Name:    drv.Name,
			Pname:   drv.attribute("pname"),
			Version: drv.attribute("version"),
			Patched: map[string]bool{},
		}
		if pkg.Pname == "" || pkg.Version == "" {
			unnamed = append(unnamed, drv.Name)
			continue
		}
		pkg.Product = strings.ToLower(pkg.Pname)
		pkg.CPEVersion = pkg.Version
		pkg.CPEUpdate = "*"
		if id, ok := byPath[strings.TrimPrefix(drvPath, "/nix/store/")]; ok {
			pkg.Vendor = id.Vendor
			pkg.Product = cmp.Or(id.Product, pkg.Product)
			pkg.CPEVersion = cmp.Or(id.Version, pkg.CPEVersion)
			pkg.CPEUpdate = cmp.Or(id.Update, pkg.CPEUpdate)
		}
		for _, patch := range drv.patches() {
			for _, id := range cveID.FindAllString(path.Base(patch), -1) {
				pkg.Patched[strings.ToUpper(id)] = true
			}
		}
		packages = append(packages, pkg)
	}

	slices.SortFunc(packages, func(a, b runtimePackage) int {
		return cmp.Or(strings.Compare(a.Name, b.Name), strings.Compare(a.Vendor, b.Vendor))
	})
	slices.Sort(unnamed)
	return packages, slices.Compact(unnamed), nil
}

// productMapping names the NVD products of a package that nixpkgs gives no
// CPE vendor for. No products means NVD tracks no product of that name.
type productMapping struct {
	Package  string   `yaml:"package"`
	Products []string `yaml:"products"`
	Reason   string   `yaml:"reason"`
}

func readProductMappings(file string) (map[string]productMapping, error) {
	var doc struct {
		Mappings []productMapping `yaml:"mappings"`
	}
	if err := readStrictYAML(file, &doc); err != nil {
		return nil, err
	}
	mappings := map[string]productMapping{}
	for _, mapping := range doc.Mappings {
		if mapping.Package == "" || mapping.Reason == "" || mapping.Products == nil {
			return nil, fmt.Errorf("%s: mapping %q needs package, products and reason", file, mapping.Package)
		}
		if _, ok := mappings[mapping.Package]; ok {
			return nil, fmt.Errorf("%s: package %s is mapped twice", file, mapping.Package)
		}
		for _, product := range mapping.Products {
			if _, err := parseProduct(product); err != nil {
				return nil, fmt.Errorf("%s: package %s: %w", file, mapping.Package, err)
			}
		}
		mappings[mapping.Package] = mapping
	}
	return mappings, nil
}

// readStrictYAML rejects unknown fields, so a misspelt field cannot weaken a
// review entry.
func readStrictYAML(file string, value any) error {
	data, err := os.Open(file)
	if err != nil {
		return err
	}
	defer data.Close()
	dec := yaml.NewDecoder(data)
	dec.KnownFields(true)
	if err := dec.Decode(value); err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}
	return nil
}

type cpeProduct struct {
	Vendor  string
	Product string
}

func (p cpeProduct) String() string {
	return p.Vendor + ":" + p.Product
}

func parseProduct(s string) (cpeProduct, error) {
	vendor, product, ok := strings.Cut(s, ":")
	if !ok || vendor == "" || product == "" || strings.Contains(product, ":") || strings.ToLower(s) != s {
		return cpeProduct{}, fmt.Errorf("product %q is not lowercase vendor:product", s)
	}
	return cpeProduct{
		Vendor:  vendor,
		Product: product,
	}, nil
}

// candidateProducts returns the NVD product names the packages may match.
func candidateProducts(packages []runtimePackage, mappings map[string]productMapping) map[string]bool {
	products := map[string]bool{}
	for _, pkg := range packages {
		products[pkg.Product] = true
	}
	for _, mapping := range mappings {
		for _, product := range mapping.Products {
			p, _ := parseProduct(product)
			products[p.Product] = true
		}
	}
	return products
}

type nvdCandidate struct {
	CVE   string
	Name  cpeName
	Match nvdCPEMatch
}

// nvdIndex keeps the parts of the NVD records that concern candidate
// products.
type nvdIndex struct {
	products map[string]bool
	// Vendors by product name, from every criterion naming a candidate product.
	vendors map[string]map[string]bool
	// Vulnerable criteria by product.
	criteria map[cpeProduct][]nvdCandidate
	// The CVEs with candidate criteria.
	cves map[string]cveInfo
}

type cveInfo struct {
	Score    float64
	HasScore bool
	// NVD's CVE tags, such as disputed.
	Tags []string
}

func newNVDIndex(products map[string]bool) *nvdIndex {
	return &nvdIndex{
		products: products,
		vendors:  map[string]map[string]bool{},
		criteria: map[cpeProduct][]nvdCandidate{},
		cves:     map[string]cveInfo{},
	}
}

// add indexes a record. Rejected records and criteria in negated nodes are
// left out.
func (index *nvdIndex) add(record nvdCVE) error {
	if record.VulnStatus == "Rejected" {
		return nil
	}
	relevant := false
	for _, configuration := range record.Configurations {
		for _, node := range configuration.Nodes {
			for _, match := range node.CPEMatch {
				name, err := parseCPE(match.Criteria)
				if err != nil {
					return fmt.Errorf("%s: %w", record.ID, err)
				}
				if !index.products[name.Product] {
					continue
				}
				if index.vendors[name.Product] == nil {
					index.vendors[name.Product] = map[string]bool{}
				}
				index.vendors[name.Product][name.Vendor] = true
				if !match.Vulnerable || node.Negate {
					continue
				}
				relevant = true
				product := cpeProduct{
					Vendor:  name.Vendor,
					Product: name.Product,
				}
				index.criteria[product] = append(index.criteria[product], nvdCandidate{
					CVE:   record.ID,
					Name:  name,
					Match: match,
				})
			}
		}
	}
	if !relevant {
		return nil
	}
	info := cveInfo{}
	info.Score, info.HasScore = record.Metrics.score()
	for _, tags := range record.CVETags {
		info.Tags = append(info.Tags, tags.Tags...)
	}
	slices.Sort(info.Tags)
	info.Tags = slices.Compact(info.Tags)
	index.cves[record.ID] = info
	return nil
}

// scanTarget is a package with the NVD products it is matched against.
type scanTarget struct {
	Package  runtimePackage
	Products []cpeProduct
}

type scanCoverage struct {
	Packages  int
	NixPkgs   int
	ByName    int
	Mapped    int
	Untracked int
}

func (c scanCoverage) String(unnamed []string) string {
	text := fmt.Sprintf(
		"Scanned %d runtime packages: %d by nixpkgs CPE, %d by unique NVD product name, %d by %s, %d not in NVD.",
		c.Packages,
		c.NixPkgs,
		c.ByName,
		c.Mapped,
		productsFile,
		c.Untracked,
	)
	if len(unnamed) != 0 {
		text += fmt.Sprintf("\nNot scanned, without pname and version: %s.", strings.Join(unnamed, ", "))
	}
	return text
}

// resolveProducts picks the NVD products of each package: nixpkgs' CPE
// vendor, else the mapping file, else the only NVD vendor of a product with
// the package's name. It fails on ambiguous names without a mapping and on
// mappings that are not used or not needed.
func resolveProducts(
	packages []runtimePackage,
	mappings map[string]productMapping,
	vendors map[string]map[string]bool,
) ([]scanTarget, scanCoverage, error) {
	var errs []error
	coverage := scanCoverage{Packages: len(packages)}
	var targets []scanTarget
	for _, pkg := range packages {
		target := scanTarget{Package: pkg}
		mapping, mapped := mappings[pkg.Pname]
		switch {
		case pkg.Vendor != "" && mapped:
			errs = append(errs, fmt.Errorf("%s: nixpkgs names vendor %s; remove the mapping", pkg.Name, pkg.Vendor))
			continue
		case pkg.Vendor != "":
			coverage.NixPkgs++
			target.Products = []cpeProduct{{Vendor: pkg.Vendor, Product: pkg.Product}}
		case mapped:
			coverage.Mapped++
			for _, product := range mapping.Products {
				p, _ := parseProduct(product)
				if !vendors[p.Product][p.Vendor] {
					errs = append(errs, fmt.Errorf("%s: NVD has no product %s", pkg.Name, p))
				}
				target.Products = append(target.Products, p)
			}
		default:
			names := slices.Sorted(maps.Keys(vendors[pkg.Product]))
			switch len(names) {
			case 0:
				coverage.Untracked++
			case 1:
				coverage.ByName++
				target.Products = []cpeProduct{{Vendor: names[0], Product: pkg.Product}}
			default:
				errs = append(errs, fmt.Errorf(
					"%s: NVD product %s has vendors %s; map the package in %s",
					pkg.Name,
					pkg.Product,
					strings.Join(names, ", "),
					productsFile,
				))
				continue
			}
		}
		targets = append(targets, target)
	}
	for _, name := range slices.Sorted(maps.Keys(mappings)) {
		if !slices.ContainsFunc(packages, func(pkg runtimePackage) bool {
			return pkg.Pname == name
		}) {
			errs = append(errs, fmt.Errorf("%s: package %s is not in the image contents", productsFile, name))
		}
	}
	return targets, coverage, errors.Join(errs...)
}

// packageFinding lists CVEs whose NVD criteria match a package.
type packageFinding struct {
	Package  runtimePackage
	Products []cpeProduct
	CVEs     []string
	// How each CVE matches, from its most informative criterion.
	Matches map[string]cveMatch
}

type cveMatch struct {
	Kind matchKind
	// The NVD version that cannot be compared, for incomparable matches.
	Bound string
}

// matchPackages returns packages matching NVD criteria, leaving out CVEs
// named by the package's patches, and the number of CVEs left out.
func matchPackages(targets []scanTarget, index *nvdIndex) ([]packageFinding, int) {
	var findings []packageFinding
	patched := 0
	for _, target := range targets {
		pkg := target.Package
		affected := map[string]cveMatch{}
		for _, product := range target.Products {
			for _, candidate := range index.criteria[product] {
				kind, bound := candidate.Match.affects(candidate.Name, pkg.CPEVersion, pkg.CPEUpdate)
				if kind > affected[candidate.CVE].Kind {
					affected[candidate.CVE] = cveMatch{
						Kind:  kind,
						Bound: bound,
					}
				}
			}
		}
		for cve := range affected {
			if pkg.Patched[cve] {
				delete(affected, cve)
				patched++
			}
		}
		if len(affected) == 0 {
			continue
		}
		findings = append(findings, packageFinding{
			Package:  pkg,
			Products: target.Products,
			CVEs:     slices.Sorted(maps.Keys(affected)),
			Matches:  affected,
		})
	}
	return findings, patched
}

// vulnerabilityException records reviewed CVEs that do not apply to one
// package version.
type vulnerabilityException struct {
	Package  string   `yaml:"package"`
	Version  string   `yaml:"version"`
	CVEs     []string `yaml:"cves"`
	Reason   string   `yaml:"reason"`
	Evidence []string `yaml:"evidence"`
	Expires  string   `yaml:"expires"`
}

func readExceptions(file string) ([]vulnerabilityException, error) {
	var doc struct {
		Exceptions []vulnerabilityException `yaml:"exceptions"`
	}
	if err := readStrictYAML(file, &doc); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, exception := range doc.Exceptions {
		name := exception.Package + "-" + exception.Version
		if exception.Package == "" ||
			exception.Version == "" ||
			len(exception.CVEs) == 0 ||
			exception.Reason == "" ||
			len(exception.Evidence) == 0 ||
			exception.Expires == "" {
			return nil, fmt.Errorf("%s: exception %s needs package, version, cves, reason, evidence and expires", file, name)
		}
		if _, err := time.Parse(time.DateOnly, exception.Expires); err != nil {
			return nil, fmt.Errorf("%s: exception %s: %w", file, name, err)
		}
		for _, evidence := range exception.Evidence {
			if !strings.HasPrefix(evidence, "https://") {
				return nil, fmt.Errorf("%s: exception %s: evidence %q is not an https URL", file, name, evidence)
			}
		}
		for _, cve := range exception.CVEs {
			if !cveID.MatchString(cve) || strings.ToUpper(cve) != cve {
				return nil, fmt.Errorf("%s: exception %s: invalid CVE ID %q", file, name, cve)
			}
			key := name + " " + cve
			if seen[key] {
				return nil, fmt.Errorf("%s: %s is listed twice for %s", file, cve, name)
			}
			seen[key] = true
		}
	}
	return doc.Exceptions, nil
}

// applyExceptions removes the reviewed CVEs from the findings and returns the
// number removed. Expired exceptions and listed CVEs that no longer affect the
// package version fail.
func applyExceptions(
	findings []packageFinding,
	exceptions []vulnerabilityException,
	now time.Time,
) ([]packageFinding, int, error) {
	var errs []error
	excepted := map[[3]string]bool{}
	for _, exception := range exceptions {
		name := exception.Package + "-" + exception.Version
		expires, _ := time.Parse(time.DateOnly, exception.Expires)
		if !now.Before(expires.AddDate(0, 0, 1)) {
			errs = append(errs, fmt.Errorf("%s: exception for %s expired on %s", exceptionsFile, name, exception.Expires))
		}
		for _, cve := range exception.CVEs {
			found := slices.ContainsFunc(findings, func(finding packageFinding) bool {
				return finding.Package.Pname == exception.Package &&
					finding.Package.Version == exception.Version &&
					slices.Contains(finding.CVEs, cve)
			})
			if !found {
				errs = append(errs, fmt.Errorf("%s: %s no longer affects %s; remove it", exceptionsFile, cve, name))
			}
			excepted[[3]string{exception.Package, exception.Version, cve}] = true
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, 0, err
	}

	var remaining []packageFinding
	count := 0
	for _, finding := range findings {
		finding.CVEs = slices.DeleteFunc(slices.Clone(finding.CVEs), func(cve string) bool {
			if excepted[[3]string{finding.Package.Pname, finding.Package.Version, cve}] {
				count++
				return true
			}
			return false
		})
		if len(finding.CVEs) != 0 {
			remaining = append(remaining, finding)
		}
	}
	return remaining, count, nil
}
