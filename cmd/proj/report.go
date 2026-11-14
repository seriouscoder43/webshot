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

// imageReport returns one line per affected package, its CVEs ordered by
// descending CVSS base score. Derivations with the same name and findings
// share a line.
func imageReport(findings []packageFinding, scores map[string]float64) []string {
	var lines []string
	for _, finding := range findings {
		cves := slices.Clone(finding.CVEs)
		slices.SortStableFunc(cves, func(a, b string) int {
			return cmp.Or(cmp.Compare(scores[b], scores[a]), strings.Compare(a, b))
		})
		scored := make([]string, len(cves))
		for i, cve := range cves {
			score := "-"
			if value, ok := scores[cve]; ok {
				score = fmt.Sprintf("%.1f", value)
			}
			scored[i] = cve + " " + score
		}
		products := make([]string, len(finding.Products))
		for i, product := range finding.Products {
			products[i] = product.String()
		}
		lines = append(lines, fmt.Sprintf(
			"%s (%s): %s",
			finding.Package.Name,
			strings.Join(products, ", "),
			strings.Join(scored, ", "),
		))
	}
	slices.Sort(lines)
	return slices.Compact(lines)
}
