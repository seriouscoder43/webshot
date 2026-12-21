// Package link normalizes links for search and derives policy prefixes.
package link

import (
	"encoding/hex"
	"errors"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	whatwg "github.com/nationallibraryofnorway/whatwg-url/url"
	"golang.org/x/text/unicode/norm"
)

var ErrInvalid = errors.New("invalid link")

var scheme = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*://`)
var urlBytesMax atomic.Int64

// Link is the normalized identity shared by captures, search, policy and
// browser requests. Key includes the query. Policy uses only Host and Path.
type Link struct {
	Key, Host, Path string
}

// Request retains the scheme and port for transport. Policy and storage
// use the embedded Link, whose key excludes both.
type Request struct {
	Link
	Scheme, Port string
}

func (r Request) Authority() string {
	if r.Port != "" {
		return r.Host + ":" + r.Port
	}
	return r.Host
}

func (r Request) Href() string {
	return r.Scheme + "://" + r.Authority() + r.RequestURI()
}

// RequestURI includes a present but empty query.
func (l Link) RequestURI() string {
	return l.Key[len(l.Host):]
}

// Init sets the process-wide URL byte limit. Call it once before parsing URLs.
func Init(maxBytes int) error {
	if maxBytes <= 0 {
		return errors.New("url_bytes_max must be positive")
	}

	if !urlBytesMax.CompareAndSwap(0, int64(maxBytes)) {
		return errors.New("link byte limit is already initialized")
	}

	return nil
}

// Parse accepts an optional scheme for submitted links and stored keys.
func Parse(input string) (Link, error) {
	input = strings.Trim(input, " \t\r\n\v\f")
	if strings.HasPrefix(input, "/") {
		return Link{}, ErrInvalid
	}
	if !scheme.MatchString(input) {
		input = "http://" + input
	}
	r, err := ParseRequest(input)
	return r.Link, err
}

// ParseRequest requires an absolute HTTP(S) URL. Every link goes through
// this parser, including redirects and subresources.
func ParseRequest(input string) (Request, error) {
	maxBytes := int(urlBytesMax.Load())
	if len(input) > maxBytes || !utf8.ValidString(input) {
		return Request{}, ErrInvalid
	}
	// Normalize decoded text before percent-encoding. This also makes long
	// runs of combining marks stream-safe.
	input = norm.NFC.String(input)
	if len(input) > maxBytes {
		return Request{}, ErrInvalid
	}
	authority, ok := strings.CutPrefix(input, "https://")
	if !ok {
		authority, ok = strings.CutPrefix(input, "http://")
	}
	if !ok || !boundedHost(authority) {
		return Request{}, ErrInvalid
	}

	u, err := whatwg.Parse(input)
	if err != nil || u.IsIPv4() || u.IsIPv6() || !validHostname(u.Hostname()) {
		return Request{}, ErrInvalid
	}

	// Resolve dot segments first. For example, /news//. ends in an
	// empty segment that still needs to be collapsed.
	u.RewritePathname(collapseSlashes)
	u.SetUsername("")
	u.SetPassword("")
	href := u.Href(true)
	if len(href) > maxBytes {
		return Request{}, ErrInvalid
	}

	target := strings.TrimPrefix(href, u.Scheme()+"://"+u.Host())
	return Request{
		Link: Link{
			Key:  u.Hostname() + target,
			Host: u.Hostname(),
			Path: u.Pathname(),
		},
		Scheme: u.Scheme(),
		Port:   u.Port(),
	}, nil
}

func collapseSlashes(_ *whatwg.Url, path string) string {
	first := strings.Index(path, "//")
	if first < 0 {
		return path
	}

	var b strings.Builder
	b.Grow(len(path))
	b.WriteString(path[:first+1])
	for i := first + 1; i < len(path); i++ {
		if path[i] != '/' || path[i-1] != '/' {
			b.WriteByte(path[i])
		}
	}
	return b.String()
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

// PrefixUpper returns the exclusive end of a search prefix range in PostgreSQL's C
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
