package link

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/seriouscoder43/webshot/internal/config"
)

var testURLBytesMax = config.Defaults().URLBytesMax

func TestMain(m *testing.M) {
	for _, limit := range []int{0, -1} {
		if err := Init(limit); err == nil {
			panic("Init accepted a nonpositive URL byte limit")
		}
	}

	if err := Init(testURLBytesMax); err != nil {
		panic(err)
	}

	m.Run()
}

func TestInitRejectsDuplicate(t *testing.T) {
	if err := Init(testURLBytesMax + 1); err == nil {
		t.Fatal("Init accepted a second URL byte limit")
	}
}

func TestURLByteLimit(t *testing.T) {
	const base = "https://example.com/"
	const escaped = "%C3%A9"
	ascii := strings.Repeat("x", testURLBytesMax-len(base))
	unicode := strings.Repeat("x", testURLBytesMax-len(base)-len(escaped)) + "é"

	for _, tc := range []struct {
		name, input string
		wantErr     error
	}{
		{"input at limit", base + ascii, nil},
		{"input exceeds limit", base + "#" + ascii, ErrInvalid},
		{"serialized URL at limit", base + unicode, nil},
		{"serialized URL exceeds limit", base + unicode + "x", ErrInvalid},
		{"trailing slash counts", base + unicode + "/", ErrInvalid},
		{"query slash counts", base + unicode[3:] + "?q=/", ErrInvalid},
		{"collapsed path at limit", base + unicode[1:] + "///", nil},
		{"input limit before collapse", base + strings.Repeat("/", len(ascii)+1), ErrInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse(tc.input); !errors.Is(err, tc.wantErr) {
				t.Fatalf("Parse error = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestNormalize(t *testing.T) {
	cases := []struct {
		input, want string
	}{
		{
			"https://example.com/",
			"example.com/",
		},
		{
			"example.com",
			"example.com/",
		},
		{
			"example.com//",
			"example.com/",
		},
		{
			"http://user:pass@example.com/a#frag",
			"example.com/a",
		},
		{
			"https://Example.com:8081/Path/",
			"example.com/Path/",
		},
		{
			"example.com/news//",
			"example.com/news/",
		},
		{
			"example.com//news///today//",
			"example.com/news/today/",
		},
		{
			"example.com/a/../news//.",
			"example.com/news/",
		},
		{
			"example.com/news//a/../..",
			"example.com/news/",
		},
		{
			"example.com/news//%2E",
			"example.com/news/",
		},
		{
			"example.com/news//?next=https://host//a//&k=+&k=/b/#fragment",
			"example.com/news/?next=https://host//a//&k=+&k=/b/",
		},
		{
			"example.com/news//?",
			"example.com/news/?",
		},
		{
			"example.com//%2F///a%2fb/?q=%2F//",
			"example.com/%2F/a%2fb/?q=%2F//",
		},
		{
			"https://example.com/?a=1&b=2",
			"example.com/?a=1&b=2",
		},
		{
			"https://example.com/a%2Fb",
			"example.com/a%2Fb",
		},
		{
			"https://example.com/\u20ac",
			"example.com/%E2%82%AC",
		},
		{
			"example.com/http://foo",
			"example.com/http:/foo",
		},
		{
			"https://b\u00fccher.de/",
			"xn--bcher-kva.de/",
		},
		{
			"  https://example.com/x  ",
			"example.com/x",
		},
		{
			"https://example.com/a/./b/../c",
			"example.com/a/c",
		},
		{
			"https://example.com/e\u0301",
			"example.com/%C3%A9",
		},
	}

	for _, tc := range cases {
		t.Run(
			tc.input,
			func(t *testing.T) {
				t.Parallel()
				got, err := Parse(tc.input)
				if err != nil || got.Key != tc.want {
					t.Fatalf(
						"Parse = %q, %v; want %q",
						got.Key,
						err,
						tc.want,
					)
				}
				again, err := Parse(got.Key)
				if err != nil || got != again || got.Prefix() != again.Prefix() {
					t.Fatalf("reparsed %+v as %+v, %v", got, again, err)
				}
			},
		)
	}
}

func TestInvalid(t *testing.T) {
	for _, s := range []string{
		"ftp://example.com/",
		"http:///",
		"/example.com",
		"//example.com/path",
		"example.com.",
		"https://example.com./",
		"https://example.com../path",
		"https://user:pass@example.com.:443/a",
		"https://example.com%2E?x=1",
		"https://example.com\u3002/",
		"https://example..com/",
		"https://./",
		"http://example.com:99999/",
		"http://[::1]/",
		"http://192.0.2.1/",
		"http://8.8.8.8/",
		"http://0x7f000001/",
		"http://example.com/\xff",
	} {
		t.Run(
			s,
			func(t *testing.T) {
				if _, err := Parse(s); err == nil {
					t.Fatal("accepted invalid URL")
				}
			},
		)
	}
}

func TestHostBounds(t *testing.T) {
	label := strings.Repeat("a", 63)
	host := strings.Repeat(label+".", 3) + strings.Repeat("b", 61)
	long := strings.Repeat("例", 64)
	for _, tc := range []struct {
		name, host string
		valid      bool
	}{
		{"max length", host, true},
		{"too long", host + "b", false},
		{"long label", label + "a.example", false},
		{"IDNA mapping shortens input", strings.Repeat("\u00ad", 500) + "example.com", true},
		{"encoded Unicode", url.PathEscape("bücher.de"), true},
		{"overlong ASCII after encoding", strings.Repeat("é", 60) + ".de", false},
		{"overlong mapped label", long + ".de", false},
		{"encoded overlong label", "user:p@ss@" + url.PathEscape(long) + ".de:443", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := "https://" + tc.host + "/a"
			if _, err := Parse(raw); (err == nil) != tc.valid {
				t.Fatalf("Parse error = %v, valid = %t", err, tc.valid)
			}
			if _, err := ParseRequest(raw); (err == nil) != tc.valid {
				t.Fatalf("ParseRequest error = %v, valid = %t", err, tc.valid)
			}
		})
	}
}

func TestStreamSafeInput(t *testing.T) {
	marks := strings.Repeat("\u0301", 30)
	for _, tc := range []struct{ name, raw, normalized string }{
		{"decomposed", "e\u0301", "é"},
		{"at boundary", "x" + marks, "x" + marks},
		{"past boundary", "x" + marks + "\u0301", "x" + marks + "\u034f\u0301"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := "https://example.com/" + tc.raw
			want := "com.example/" + url.PathEscape(tc.normalized)
			l, err := Parse(input)
			if err != nil || l.Prefix() != want {
				t.Fatalf("link prefix = %q, %v, want %q", l.Prefix(), err, want)
			}
			r, err := ParseRequest(input)
			if err != nil || r.Link != l {
				t.Fatalf("browser link = %+v, %v, want %+v", r.Link, err, l)
			}
		})
	}
}

func TestRequestPolicy(t *testing.T) {
	const input = "https://Example.com:8081/img//logo.svg?next=//"
	r, err := ParseRequest(input)
	if err != nil || r.Href() != "https://example.com:8081/img/logo.svg?next=//" {
		t.Fatalf("browser request = %+v, %v", r, err)
	}
	l, err := Parse("example.com/img/logo.svg?next=//")
	if err != nil || l != r.Link || l.Prefix() != "com.example/img/logo.svg" {
		t.Fatalf("link = %+v, %v", l, err)
	}
	for _, raw := range []string{
		"example.com/path",
		"https://example.com./",
		"https://example.com%2e/",
		"https://example.com。/",
		"https://example.com/\xff",
	} {
		if _, err := ParseRequest(raw); !errors.Is(err, ErrInvalid) {
			t.Errorf("ParseRequest(%q) error = %v", raw, err)
		}
	}
}

func FuzzParse(f *testing.F) {
	for _, raw := range []string{"example.com/news//", "example.com//a/%2e?next=//", "https://bücher.de/"} {
		f.Add(raw)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		l, err := Parse(raw)
		if err != nil {
			return
		}
		if strings.Contains(l.Path, "//") || strings.HasSuffix(l.Host, ".") {
			t.Fatalf("invalid normalized link %+v", l)
		}
		if again, err := Parse(l.Key); err != nil || again != l {
			t.Fatalf("reparsed %+v as %+v, %v", l, again, err)
		}
		if r, err := ParseRequest(l.URL(false)); err != nil || r.Link != l || r.Href() != l.URL(false) {
			t.Fatalf("request for %+v became %+v, %v", l, r, err)
		}
	})
}

func BenchmarkParse(b *testing.B) {
	const origin = "https://example.com"
	for n := 512; n <= testURLBytesMax; n *= 2 {
		size := n - len(origin)
		var unicode strings.Builder
		for i := range (n - len("https://.com/")) / 3 {
			unicode.WriteRune(rune(0x4e00 + i))
		}
		for _, tc := range []struct {
			name, input string
			wantErr     error
		}{
			{"slashes", origin + strings.Repeat("/", size), nil},
			{"segments", origin + strings.Repeat("/x", size/2), nil},
			{"dots", origin + strings.Repeat("/a/..", size/5), nil},
			{"credentials", "https://" + strings.Repeat("x", size-2) + "@example.com/", nil},
			{"query", origin + "/?" + strings.Repeat("/", size-2), nil},
			{"invalid_host", "https://" + unicode.String() + ".com/", ErrInvalid},
		} {
			b.Run(fmt.Sprintf("%s/%d", tc.name, n), func(b *testing.B) {
				b.ReportAllocs()
				b.SetBytes(int64(len(tc.input)))
				for b.Loop() {
					if _, err := Parse(tc.input); err != tc.wantErr {
						b.Fatalf("Parse error = %v, want %v", err, tc.wantErr)
					}
				}
			})
		}
	}
}

func TestPrefix(t *testing.T) {
	l, err := Parse("https://Example.com:8081/Path?a=1")
	if err != nil {
		t.Fatal(err)
	}

	if l.Prefix() != "com.example/Path" {
		t.Fatal(l.Prefix())
	}

	if host, path := SplitPrefix(l.Prefix()); host != l.Host || path != "/Path" {
		t.Fatalf("SplitPrefix returned %q, %q", host, path)
	}
}

func TestPolicyKeys(t *testing.T) {
	const domain = "com.example"
	cutoff := domain + "/" + strings.Repeat("a", 256-len(domain)-1)
	for _, tc := range []struct {
		prefix string
		want   []string
	}{
		{domain, []string{"com", domain}},
		{
			"com.example.www/a.b//c",
			[]string{"com", domain, "com.example.www", "com.example.www/a.b", "com.example.www/a.b/", "com.example.www/a.b//c"},
		},
		{cutoff, []string{"com", domain, cutoff}},
		{cutoff + "/child", []string{"com", domain, cutoff}},
		{cutoff + "b" + strings.Repeat("/x", 16000), []string{"com", domain, cutoff}},
	} {
		if got := PolicyKeys(tc.prefix); !slices.Equal(got, tc.want) {
			t.Errorf("PolicyKeys for %d bytes = %q, want %q", len(tc.prefix), got, tc.want)
		}
	}
}
