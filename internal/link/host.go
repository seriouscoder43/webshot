package link

import (
	"net/url"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/idna"
)

// DNS wire names use one length byte per label and a final root byte.
// In dotted ASCII form that leaves 253 bytes without a trailing dot.
const (
	maxLabelBytes = 63
	maxHostBytes  = 253
)

func validHostname(host string) bool {
	if len(host) > maxHostBytes {
		return false
	}
	for label := range strings.SplitSeq(host, ".") {
		if len(label) == 0 || len(label) > maxLabelBytes {
			return false
		}
	}
	return true
}

// Use the same non-transitional mapping as the WHATWG domain parser.
var hostMapping = idna.New(
	idna.MapForLookup(),
	idna.StrictDomainName(false),
	idna.CheckHyphens(false),
	idna.BidiRule(),
)

var stripWhitespace = strings.NewReplacer("\t", "", "\n", "", "\r", "")

// boundedHost runs before WHATWG parsing. Punycode encoding scans a label
// once per distinct non-ASCII code point, even when it is too long for DNS.
// Mapping to Unicode first lets us bound that work without limiting the raw
// spelling of a name. Each mapped code point needs at least one output byte.
func boundedHost(afterScheme string) bool {
	// Follow HTTP authority boundaries, including WHATWG's treatment of
	// backslashes, embedded tabs/newlines and the last credentials separator.
	authority := strings.TrimLeft(afterScheme, "/\\\t\n\r")
	if end := strings.IndexAny(authority, "/\\?#"); end >= 0 {
		authority = authority[:end]
	}
	authority = authority[strings.LastIndexByte(authority, '@')+1:]
	if strings.ContainsAny(authority, "[]") {
		return false
	}
	host, _, _ := strings.Cut(authority, ":")
	host, err := url.PathUnescape(stripWhitespace.Replace(host))
	if err != nil {
		return false
	}
	host = strings.TrimPrefix(host, "\ufeff")
	if utf8.RuneCountInString(host) == len(host) {
		return validHostname(host)
	}

	mapped, err := hostMapping.ToUnicode(host)
	if err != nil {
		return false
	}
	for label := range strings.SplitSeq(mapped, ".") {
		if len(label) == 0 || utf8.RuneCountInString(label) > maxLabelBytes {
			return false
		}
	}
	return true
}
