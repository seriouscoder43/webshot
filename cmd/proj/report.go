package main

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"slices"
	"strings"
)

type govulnMessage struct {
	OSV     *govulnOSV     `json:"osv"`
	Finding *govulnFinding `json:"finding"`
}

type govulnOSV struct {
	ID      string `json:"id"`
	Summary string `json:"summary"`
}

type govulnFinding struct {
	OSV          string        `json:"osv"`
	FixedVersion string        `json:"fixed_version"`
	Trace        []govulnFrame `json:"trace"`
}

type govulnFrame struct {
	Module   string          `json:"module"`
	Version  string          `json:"version"`
	Package  string          `json:"package"`
	Function string          `json:"function"`
	Receiver string          `json:"receiver"`
	Position *govulnPosition `json:"position"`
}

type govulnPosition struct {
	Filename string `json:"filename"`
	Line     int    `json:"line"`
}

// govulnReport returns one block per vulnerability reachable from the scanned
// code, with its shortest call trace. Imported but uncalled vulnerable code is
// not reported, matching govulncheck's own failure condition.
func govulnReport(stream io.Reader) ([]string, error) {
	summaries := map[string]string{}
	shortest := map[[2]string]govulnFinding{}
	dec := jsontext.NewDecoder(stream)
	for {
		var message govulnMessage
		if err := json.UnmarshalDecode(dec, &message); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, fmt.Errorf("govulncheck output: %w", err)
		}
		if message.OSV != nil {
			summaries[message.OSV.ID] = message.OSV.Summary
		}
		finding := message.Finding
		if finding == nil || len(finding.Trace) == 0 || finding.Trace[0].Function == "" {
			continue
		}
		key := [2]string{finding.OSV, finding.Trace[0].Module}
		if current, ok := shortest[key]; !ok || len(finding.Trace) < len(current.Trace) {
			shortest[key] = *finding
		}
	}

	keys := slices.SortedFunc(maps.Keys(shortest), func(a, b [2]string) int {
		return cmp.Or(strings.Compare(a[0], b[0]), strings.Compare(a[1], b[1]))
	})
	var blocks []string
	for _, key := range keys {
		finding := shortest[key]
		vulnerable := finding.Trace[0]
		entry := finding.Trace[len(finding.Trace)-1]
		fixed := "no fixed version"
		if finding.FixedVersion != "" {
			fixed = "fixed in " + finding.FixedVersion
		}
		calls := "calls"
		if len(finding.Trace) > 2 {
			calls = "eventually calls"
		}
		position := ""
		if entry.Position != nil {
			position = fmt.Sprintf("%s:%d: ", entry.Position.Filename, entry.Position.Line)
		}
		blocks = append(blocks, fmt.Sprintf(
			"%s %s@%s, %s\n  %s\n  %s%s %s %s\n  https://pkg.go.dev/vuln/%s",
			finding.OSV,
			vulnerable.Module,
			vulnerable.Version,
			fixed,
			summaries[finding.OSV],
			position,
			frameName(entry),
			calls,
			frameName(vulnerable),
			finding.OSV,
		))
	}
	return blocks, nil
}

// frameName formats a frame as govulncheck does: package.Receiver.Function.
func frameName(frame govulnFrame) string {
	name := path.Base(frame.Package) + "."
	if frame.Receiver != "" {
		name += strings.TrimPrefix(frame.Receiver, "*") + "."
	}
	return name + frame.Function
}

type reportSection struct {
	Title   string
	Summary string
	Lines   []string
	CVEs    int
}

// imageReport separates version matches from criteria with no version or
// range and those the scanner cannot compare with the package version.
// Each section has one line per package, with CVEs ordered by
// descending CVSS base score. Derivations with the same name and findings
// share a line. Empty sections are left out.
func imageReport(findings []packageFinding, cves map[string]cveInfo) []reportSection {
	sections := []reportSection{
		{Title: "Package version matches the NVD criterion", Summary: "with matching versions"},
		{Title: "NVD specifies no version or range", Summary: "without a specified version or range"},
		{Title: "Cannot compare NVD and package versions", Summary: "with versions the scanner cannot compare"},
	}
	kinds := map[matchKind]int{
		versionedMatch:    0,
		unversionedMatch:  1,
		incomparableMatch: 2,
	}
	for i := range sections {
		section := &sections[i]
		seen := map[string]bool{}
		for _, finding := range findings {
			var selected []string
			for _, cve := range finding.CVEs {
				if kinds[finding.Matches[cve].Kind] == i {
					selected = append(selected, cve)
				}
			}
			if len(selected) == 0 {
				continue
			}
			line := reportLine(finding, selected, cves)
			if !seen[line] {
				seen[line] = true
				section.Lines = append(section.Lines, line)
				section.CVEs += len(selected)
			}
		}
		slices.Sort(section.Lines)
	}
	return slices.DeleteFunc(sections, func(section reportSection) bool {
		return len(section.Lines) == 0
	})
}

func reportLine(finding packageFinding, selected []string, cves map[string]cveInfo) string {
	slices.SortStableFunc(selected, func(a, b string) int {
		return cmp.Or(cmp.Compare(cves[b].Score, cves[a].Score), strings.Compare(a, b))
	})
	described := make([]string, len(selected))
	for i, cve := range selected {
		info := cves[cve]
		parts := []string{cve, "-"}
		if info.HasScore {
			parts[1] = fmt.Sprintf("%.1f", info.Score)
		}
		if bound := finding.Matches[cve].Bound; bound != "" {
			parts = append(parts, "("+bound+")")
		}
		parts = append(parts, info.Tags...)
		described[i] = strings.Join(parts, " ")
	}
	products := make([]string, len(finding.Products))
	for i, product := range finding.Products {
		products[i] = product.String()
	}
	return fmt.Sprintf(
		"%s (%s): %s",
		finding.Package.Name,
		strings.Join(products, ", "),
		strings.Join(described, ", "),
	)
}
