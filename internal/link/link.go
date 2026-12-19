// Package link preserves Webshot's normalized URL and PostgreSQL prefix keys.
package link

import (
	"encoding/hex"
	"errors"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	whatwg "github.com/nlnwa/whatwg-url/url"
	"golang.org/x/text/unicode/norm"
)

var ErrInvalid = errors.New("invalid link")

var scheme = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*://`)
var urlBytesMax atomic.Int64

// Link holds the capture key and the hostname and path used to derive policy
// prefixes. Key retains the query and is shared by HTTP and HTTPS captures.
type Link struct {
	Key, Host, Path string
}

// Init sets the process-wide URL byte limit. Call it once before using Parse.
func Init(maxBytes int) error {
	if maxBytes <= 0 {
		return errors.New("url_bytes_max must be positive")
	}

	if !urlBytesMax.CompareAndSwap(0, int64(maxBytes)) {
		return errors.New("link byte limit is already initialized")
	}

	return nil
}

// Parse accepts a bare hostname or an HTTP(S) URL and derives a scheme-less
// capture key. It checks the byte budget before parsing and after serialization.
func Parse(input string) (Link, error) {
	maxBytes := int(urlBytesMax.Load())

	if !utf8.ValidString(input) {
		return Link{}, ErrInvalid
	}

	input = strings.Trim(norm.NFC.String(input), " \t\r\n\v\f")
	if strings.HasPrefix(input, "//") {
		return Link{}, ErrInvalid
	}

	if !scheme.MatchString(input) {
		input = "http://" + input
	} else if !strings.HasPrefix(input, "http://") &&
		!strings.HasPrefix(input, "https://") {
		return Link{}, ErrInvalid
	}

	if len(input) > maxBytes {
		return Link{}, ErrInvalid
	}

	u, err := whatwg.Parse(input)
	if err != nil || u.Hostname() == "" ||
		(u.Scheme() != "http" && u.Scheme() != "https") {
		return Link{}, ErrInvalid
	}

	if _, err := netip.ParseAddr(strings.Trim(u.Hostname(), "[]")); err == nil {
		return Link{}, ErrInvalid
	}

	u.SetUsername("")
	u.SetPassword("")
	u.SetHash("")
	u.SetPort("")
	u.SetHostname(strings.TrimSuffix(u.Hostname(), "."))

	if len(strings.TrimSuffix(u.Href(false), "/")) > maxBytes {
		return Link{}, ErrInvalid
	}

	u.SetProtocol("http")

	return Link{
		Key: strings.TrimSuffix(
			strings.TrimPrefix(u.Href(false), "http://"),
			"/",
		),
		Host: u.Hostname(),
		Path: u.Pathname(),
	}, nil
}

func (l Link) URL(https bool) string {
	if https {
		return "https://" + l.Key
	}

	return "http://" + l.Key
}

// Prefix reverses hostname labels so a parent domain and its subdomains
// share leading labels. It appends the path for policy matching.
func (l Link) Prefix() string {
	labels := strings.Split(l.Host, ".")
	slices.Reverse(labels)

	return strings.Join(labels, ".") + strings.TrimSuffix(l.Path, "/")
}

// Tree encodes a policy prefix as PostgreSQL ltree labels for ancestor checks.
// The p marker separates hostname labels from path segments. A c label
// continues the same component, and x ends it, including an empty component.
func Tree(prefix string) string {
	const chunkBytes = 127

	host, path, hasPath := strings.Cut(prefix, "/")
	var b strings.Builder
	b.WriteString("h")
	appendPart := func(s string) {
		for len(s) > chunkBytes {
			b.WriteString(".c")
			b.WriteString(hex.EncodeToString([]byte(s[:chunkBytes])))
			s = s[chunkBytes:]
		}

		b.WriteString(".x")
		b.WriteString(hex.EncodeToString([]byte(s)))
	}

	for label := range strings.SplitSeq(host, ".") {
		appendPart(label)
	}

	if hasPath {
		b.WriteString(".p")

		for part := range strings.SplitSeq(path, "/") {
			appendPart(part)
		}
	}

	return b.String()
}

// PrefixUpper returns the exclusive end of a prefix range in PostgreSQL's C
// collation. A nil result leaves the range without an upper bound.
func PrefixUpper(prefix string) *string {
	b := []byte(prefix)

	for i := len(b) - 1; i >= 0; i-- {
		if b[i] < 255 {
			b[i]++
			s := string(b[:i+1])

			return &s
		}
	}

	return nil
}
