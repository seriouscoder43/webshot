package link

import (
	"errors"
	"strings"
	"testing"
)

const testURLBytesMax = 4096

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
			"example.com",
		},
		{
			"example.com",
			"example.com",
		},
		{
			"http://user:pass@example.com/a#frag",
			"example.com/a",
		},
		{
			"https://example.com./",
			"example.com",
		},
		{
			"https://Example.com:8081/Path/",
			"example.com/Path",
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
			"example.com/http://foo",
		},
		{
			"https://b\u00fccher.de/",
			"xn--bcher-kva.de",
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
			},
		)
	}
}

func TestInvalid(t *testing.T) {
	for _, s := range []string{
		"ftp://example.com/",
		"http:///",
		"//example.com/path",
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

func TestPrefix(t *testing.T) {
	l, err := Parse("https://Example.com:8081/Path?a=1")
	if err != nil {
		t.Fatal(err)
	}

	if l.Prefix() != "com.example/Path" {
		t.Fatal(l.Prefix())
	}

	if got := Tree(l.Prefix()); got != "h.x636f6d.x6578616d706c65.p.x50617468" {
		t.Fatal(got)
	}

	if Tree("com.example/a") == Tree("com.example/ab") {
		t.Fatal("prefix segments collided")
	}
}

func TestTreeComponentBoundaries(t *testing.T) {
	for _, n := range []int{126, 127, 128, 254, 255} {
		part := strings.Repeat("a", n)
		for _, tc := range []struct{ prefix, separator string }{
			{"com.example/", "/"},
			{"com.", "."},
		} {
			key := tc.prefix + part
			parent := Tree(key)
			child := Tree(key + tc.separator + "child")
			longer := Tree(key + "child")
			if !strings.HasPrefix(child, parent+".") {
				t.Errorf("missing ancestor at %d bytes before %q", n, tc.separator)
			}
			if child == longer || strings.HasPrefix(longer, parent+".") {
				t.Errorf("component boundary lost at %d bytes before %q", n, tc.separator)
			}
		}
	}
}
