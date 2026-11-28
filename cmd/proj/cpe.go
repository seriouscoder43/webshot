package main

import (
	"cmp"
	"fmt"
	"regexp"
	"strings"
)

// cpeName holds the fields of a CPE 2.3 formatted string that the scan uses.
type cpeName struct {
	Vendor  string
	Product string
	Version string
	Update  string
}

// parseCPE splits a CPE 2.3 formatted string at unescaped colons and removes
// the escapes from its fields.
func parseCPE(s string) (cpeName, error) {
	var fields []string
	var field strings.Builder
	escaped := false
	for _, r := range s {
		switch {
		case escaped:
			field.WriteRune(r)
			escaped = false
		case r == '\\':
			escaped = true
		case r == ':':
			fields = append(fields, field.String())
			field.Reset()
		default:
			field.WriteRune(r)
		}
	}
	fields = append(fields, field.String())

	if escaped || len(fields) != 13 || fields[0] != "cpe" || fields[1] != "2.3" {
		return cpeName{}, fmt.Errorf("invalid CPE %q", s)
	}
	return cpeName{
		Vendor:  strings.ToLower(fields[3]),
		Product: strings.ToLower(fields[4]),
		Version: strings.ToLower(fields[5]),
		Update:  strings.ToLower(fields[6]),
	}, nil
}

// matchKind says how a criterion matches a package version. Higher kinds
// carry more version information.
type matchKind int

const (
	noMatch matchKind = iota
	// The criterion has no version or range: "*" or "-".
	unversionedMatch
	// A bound or version of the criterion cannot be compared with the
	// package version, and no other bound excludes it.
	incomparableMatch
	// The package version is within the criterion's range or equals its version.
	versionedMatch
)

// affects reports how the criterion matches a package version and CPE update,
// and for an incomparable match the version it cannot compare. Version ranges
// ignore the update; a criterion for a specific update matches only that
// update.
func (m nvdCPEMatch) affects(name cpeName, version, update string) (matchKind, string) {
	if name.Update != "*" && name.Update != "-" && name.Update != strings.ToLower(update) {
		return noMatch, ""
	}

	ranged := false
	incomparable := ""
	for _, bound := range []struct {
		limit string
		label string
		ok    func(int) bool
	}{
		{m.VersionStartIncluding, ">= ", func(c int) bool { return c >= 0 }},
		{m.VersionStartExcluding, "> ", func(c int) bool { return c > 0 }},
		{m.VersionEndIncluding, "<= ", func(c int) bool { return c <= 0 }},
		{m.VersionEndExcluding, "< ", func(c int) bool { return c < 0 }},
	} {
		if bound.limit == "" {
			continue
		}
		ranged = true
		if !comparableVersions(version, bound.limit) {
			incomparable = cmp.Or(incomparable, bound.label+bound.limit)
			continue
		}
		if !bound.ok(compareVersions(version, bound.limit)) {
			return noMatch, ""
		}
	}
	switch {
	case incomparable != "":
		return incomparableMatch, incomparable
	case ranged:
		return versionedMatch, ""
	case name.Version == "*" || name.Version == "-":
		return unversionedMatch, ""
	case !comparableVersions(version, name.Version):
		return incomparableMatch, "= " + name.Version
	case compareVersions(version, name.Version) == 0:
		return versionedMatch, ""
	}
	return noMatch, ""
}

var (
	dateVersion     = regexp.MustCompile(`^(19|20)\d\d-?[01]\d-?[0-3]\d$`)
	revisionVersion = regexp.MustCompile(`^(.+)-[0-9][0-9a-z.+~]*$`)
)

// comparableVersions reports whether an NVD version can be compared with a
// package version. A date cannot be compared with a release number, and a
// distribution revision of the package's own release, as in 0.8-4 for 0.8,
// depends on that distribution's patches.
func comparableVersions(version, nvd string) bool {
	if dateVersion.MatchString(nvd) != dateVersion.MatchString(version) {
		return false
	}
	if match := revisionVersion.FindStringSubmatch(strings.ToLower(nvd)); match != nil &&
		compareVersions(version, match[1]) == 0 &&
		compareVersions(version, nvd) != 0 {
		return false
	}
	return true
}

// Suffixes that mark a version before the release it extends, as in 1.0rc1.
var preReleases = map[string]bool{
	"alpha": true,
	"beta":  true,
	"dev":   true,
	"pre":   true,
	"rc":    true,
}

// compareVersions compares runs of digits numerically and runs of letters
// case-insensitively, ignoring separators. A number sorts after letters at
// the same position. When one version ends, trailing zeros of the other are
// equal to it, and the other is earlier only if it continues with a
// pre-release suffix.
func compareVersions(a, b string) int {
	x := versionTokens(a)
	y := versionTokens(b)
	for i := 0; i < len(x) || i < len(y); i++ {
		switch {
		case i == len(x):
			return extendedOrder(y[i:])
		case i == len(y):
			return -extendedOrder(x[i:])
		}
		if c := compareTokens(x[i], y[i]); c != 0 {
			return c
		}
	}
	return 0
}

// extendedOrder returns how a version continued by rest compares to the
// version it continues.
func extendedOrder(rest []string) int {
	for _, token := range rest {
		switch {
		case strings.TrimLeft(token, "0") == "":
			continue
		case preReleases[token]:
			return 1
		}
		return -1
	}
	return 0
}

func compareTokens(a, b string) int {
	aNumber := isDigit(a[0])
	bNumber := isDigit(b[0])
	switch {
	case aNumber && bNumber:
		a = strings.TrimLeft(a, "0")
		b = strings.TrimLeft(b, "0")
		return cmp.Or(cmp.Compare(len(a), len(b)), strings.Compare(a, b))
	case aNumber:
		return 1
	case bNumber:
		return -1
	}
	return strings.Compare(a, b)
}

func versionTokens(version string) []string {
	var tokens []string
	start := -1
	for i := 0; i <= len(version); i++ {
		if start >= 0 && (i == len(version) || tokenClass(version[i]) != tokenClass(version[start])) {
			tokens = append(tokens, strings.ToLower(version[start:i]))
			start = -1
		}
		if start < 0 && i < len(version) && tokenClass(version[i]) != 0 {
			start = i
		}
	}
	return tokens
}

// tokenClass is 1 for digits, 2 for letters and 0 for separators.
func tokenClass(c byte) int {
	switch {
	case isDigit(c):
		return 1
	case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z':
		return 2
	}
	return 0
}

func isDigit(c byte) bool {
	return '0' <= c && c <= '9'
}
