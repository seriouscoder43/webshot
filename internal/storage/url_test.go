package storage

import (
	"net/http"
	"testing"
	"uuid"

	"github.com/seriouscoder43/webshot/internal/config"
)

func TestDownloadURL(t *testing.T) {
	id := uuid.MustParse("123e4567-e89b-12d3-a456-426614174000")

	for _, tc := range []struct {
		name, mode, host, forwarded, proto, want string
	}{
		{
			"external",
			"external",
			"client.example:8080",
			"",
			"",
			"https://storage.example/webshot/",
		},
		{
			"local",
			"local",
			"client.example:8080",
			"",
			"",
			"http://client.example:8333/webshot/",
		},
		{
			"ipv6",
			"local",
			"[2001:db8::1]:8080",
			"",
			"",
			"http://[2001:db8::1]:8333/webshot/",
		},
		{
			"forwarded",
			"local",
			"backend:8080",
			"site.example",
			"https",
			"https://site.example/webshot/",
		},
		{
			"forwarded-port",
			"local",
			"backend",
			"site.example:8443, proxy",
			"https, http",
			"https://site.example:8443/webshot/",
		},
		{
			"missing",
			"local",
			"",
			"",
			"",
			"",
		},
		{
			"invalid-host",
			"local",
			"client.example/path",
			"",
			"",
			"",
		},
		{
			"invalid-proto",
			"local",
			"client.example",
			"site.example",
			"ftp",
			"",
		},
	} {
		t.Run(
			tc.name,
			func(t *testing.T) {
				t.Parallel()
				c := config.Defaults()
				c.S3Mode = tc.mode
				if tc.mode == "external" {
					c.PublicBaseURL = "https://storage.example/webshot"
				}

				r := &http.Request{
					Host:   tc.host,
					Header: make(http.Header),
				}
				if tc.forwarded != "" {
					r.Header.Set("X-Forwarded-Host", tc.forwarded)
				}

				if tc.proto != "" {
					r.Header.Set("X-Forwarded-Proto", tc.proto)
				}

				got, e := DownloadURL(
					c,
					r,
					id,
				)
				if tc.want == "" {
					if e == nil {
						t.Fatal("accepted invalid host/proto")
					}

					return
				}

				if e != nil || got != tc.want+id.String()+".wacz" {
					t.Fatalf(
						"%s: %v",
						got,
						e,
					)
				}
			},
		)
	}
}
