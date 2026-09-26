package link

import (
	"strings"
	"testing"
)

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
				got, err := Parse(tc.input, 4096)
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
		strings.Repeat("a", 4097),
	} {
		t.Run(
			s,
			func(t *testing.T) {
				if _, err := Parse(s, 4096); err == nil {
					t.Fatal("accepted invalid URL")
				}
			},
		)
	}
}

func TestPrefix(t *testing.T) {
	l, err := Parse("https://Example.com:8081/Path?a=1", 4096)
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
