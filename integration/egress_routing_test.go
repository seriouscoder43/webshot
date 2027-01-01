//go:build integration

package integration

import (
	"bufio"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/seriouscoder43/webshot/internal/egress"
)

// Pingora's request-target tests include a proxy-to-proxy path. Here
// the next hop is always the origin and receives only path and query.
func (p proxyCase) targets(t *testing.T) {
	t.Run("fragment", func(t *testing.T) {
		// Fragments are URL metadata. Construct the request directly
		// so the client transport cannot discard it before the test.
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, r.RequestURI)
		}))
		defer origin.Close()
		g := egress.Gateway{Config: p.cfg, DB: p.db, Instance: "test", Fixtures: map[string]string{"test-target:80": origin.Listener.Addr().String()}}
		req := httptest.NewRequestWithContext(t.Context(), "GET", "http://test-target/doc?q=1", nil)
		req.URL.Fragment = "section"
		req.Header.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(p.attempt.Token+":")))
		w := httptest.NewRecorder()
		g.ServeHTTP(w, req)
		if w.Code != 200 || w.Body.String() != "/doc?q=1" {
			t.Errorf("status %d, target %q", w.Code, w.Body.String())
		}
	})
	t.Run("http10Transfer", func(t *testing.T) {
		s := p.serve(t, func(w http.ResponseWriter, r *http.Request) {
			b, err := io.ReadAll(r.Body)
			if err != nil || len(b) != 0 {
				t.Errorf("unexpected HTTP/1.0 body %q, %v", b, err)
			}
			w.WriteHeader(204)
		})
		c := s.open(t)
		sendProxyBytes(t, c, "POST http://test-target/ HTTP/1.0\r\nProxy-Authorization: Basic "+s.auth+"\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\n")
		resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: "POST"})
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if !resp.Close {
			t.Fatal("HTTP/1.0 transfer coding left the connection reusable")
		}
	})
	t.Run("http10Expect", func(t *testing.T) {
		s := p.serve(t, func(w http.ResponseWriter, r *http.Request) {
			b, err := io.ReadAll(r.Body)
			if err != nil || string(b) != "abc" {
				t.Errorf("HTTP/1.0 body %q, %v", b, err)
			}
			io.WriteString(w, "ok")
		})
		c := s.open(t)
		sendProxyBytes(t, c, "POST http://test-target/ HTTP/1.0\r\nProxy-Authorization: Basic "+s.auth+"\r\nExpect: 100-continue\r\nContent-Length: 3\r\n\r\nabc")
		proxyResponse(t, bufio.NewReader(c), "POST", 200, "ok")
	})
	s := p.serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Proto != "HTTP/1.1" || r.Host != "test-target" || r.URL.IsAbs() {
			t.Errorf("origin got %s %s %s", r.Proto, r.Host, r.RequestURI)
		}
		io.WriteString(w, r.RequestURI)
	})
	for _, tc := range []struct{ name, target, want string }{
		{"root", "http://test-target/", "/"},
		{"queryOnly", "http://test-target?key=yes", "/?key=yes"},
		{"defaultPort", "http://test-target:80/path", "/path"},
		{"schemeCase", "HTTP://TEST-TARGET/api?q=1", "/api?q=1"},
		{"nonUTF8", "http://test-target/\xff", "/%FF"},
		{"otherHost", "http://test-target/asset", "/asset"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := s.open(t)
			host := "test-target"
			if tc.name == "otherHost" {
				host = "other.test-target"
			}
			sendProxyBytes(t, c, fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: Basic %s\r\n\r\n", tc.target, host, s.auth))
			proxyResponse(t, bufio.NewReader(c), "GET", 200, tc.want)
		})
	}
	for _, tc := range []struct {
		name, fields string
		close        bool
	}{
		{"http10", "", true}, {"http10KeepAlive", "Connection: keep-alive\r\n", false}, {"http10Close", "Connection: close\r\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := s.open(t)
			r := bufio.NewReader(c)
			wire := "GET http://test-target/old HTTP/1.0\r\nProxy-Authorization: Basic " + s.auth + "\r\n" + tc.fields + "\r\n"
			sendProxyBytes(t, c, wire)
			resp := proxyResponse(t, r, "GET", 200, "/old")
			if resp.Close != tc.close || resp.Proto != "HTTP/1.0" {
				t.Errorf("HTTP/1.0 response %s, close=%t", resp.Proto, resp.Close)
			}
			if !tc.close {
				sendProxyBytes(t, c, wire)
				proxyResponse(t, r, "GET", 200, "/old")
			}
		})
	}
}

func (p proxyCase) routing(t *testing.T) {
	t.Run("fieldSpace", func(t *testing.T) {
		// Check the eventual response, since request validation may
		// occur after parsing (RFC 9112 section 5.1).
		s := p.serve(t, func(http.ResponseWriter, *http.Request) { t.Error("origin received invalid field name") })
		c := s.open(t)
		sendProxyBytes(t, c, s.request("GET", "/", "X-Note : value\r\n"))
		resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: "GET"})
		if err != nil {
			t.Fatalf("want 400 for whitespace before colon, got %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != 400 {
			t.Errorf("got %d for whitespace before colon, want 400", resp.StatusCode)
		}
	})
	s := p.serve(t, func(w http.ResponseWriter, r *http.Request) { t.Errorf("unexpected origin request for %q", r.Host) })
	if p.protocol == "plain" {
		for _, tc := range []struct {
			name, line, fields string
			status             int
		}{
			{"relative", "GET /path", "", 400},
			{"scheme", "GET https://test-target/path", "", 400},
			{"ftp", "GET ftp://test-target/path", "", 400},
			{"method", "GE T /", "", 400},
			{"length", "POST http://test-target/", "Content-Length: foo\r\n", 400},
			{"userinfo", "GET http://user@test-target/", "", 403},
			{"port", "CONNECT test-target:80", "", 403},
			{"literal", "CONNECT 127.0.0.1:443", "", 403},
			{"missingPort", "CONNECT test-target", "", 403},
		} {
			t.Run(tc.name, func(t *testing.T) {
				c := s.open(t)
				sendProxyBytes(t, c, tc.line+" HTTP/1.1\r\nHost: test-target\r\nProxy-Authorization: Basic "+s.auth+"\r\n"+tc.fields+"\r\n")
				resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: strings.Fields(tc.line)[0]})
				if err != nil {
					t.Fatal(err)
				}
				resp.Body.Close()
				if resp.StatusCode != tc.status {
					t.Errorf("status %d, want %d", resp.StatusCode, tc.status)
				}
			})
		}
		return
	}
	for _, tc := range []struct{ name, line, host string }{
		{"host", "GET /path", "other.test-target"},
		{"port", "GET /path", "test-target:80"},
		{"missing", "GET /path", ""},
		{"absolute", "GET https://test-target/path", "test-target"},
		{"nested", "CONNECT test-target:443", "test-target"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := s.open(t)
			sendProxyBytes(t, c, tc.line+" HTTP/1.1\r\nHost: "+tc.host+"\r\n\r\n")
			if n, err := c.Read(make([]byte, 1)); n != 0 || !errors.Is(err, io.EOF) {
				t.Fatalf("expected tunnel close, got %d bytes, %v", n, err)
			}
		})
	}
}

func (p proxyCase) originTLS(t *testing.T) {
	for _, name := range []string{"untrusted", "wrongName"} {
		t.Run(name, func(t *testing.T) {
			origin := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("origin received HTTP after failed verification") }))
			origin.EnableHTTP2 = p.protocol == "HTTP2"
			if name == "untrusted" {
				other, _ := gatewayCertificate(t)
				origin.TLS = &tls.Config{Certificates: []tls.Certificate{other}}
			}
			origin.StartTLS()
			t.Cleanup(origin.Close)
			if name == "wrongName" {
				// Trust httptest's certificate, issued for a different name.
				p.roots = p.roots.Clone()
				p.roots.AddCert(origin.Certificate())
			}
			s := p.gateway(t, origin.Listener.Addr().String())
			c := s.open(t)
			sendProxyBytes(t, c, s.request("GET", "/tls", ""))
			s.failedFetch(t, bufio.NewReader(c), "GET")
		})
	}
}

// A slow request holds a slot until ServeHTTP returns. Coordinate on
// origin arrival to distinguish admission from a dial or a queued write.
func TestEgressdConnectionSlots(t *testing.T) {
	db, cfg := database(t)
	cfg.HTTPSOnly = false
	a := gatewayAttempt(t, db)
	other := gatewayAttempt(t, db)
	const slots = 32
	ready := make(chan struct{}, slots)
	release := make(chan struct{})
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/held" {
			ready <- struct{}{}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		w.WriteHeader(204)
	}))
	defer origin.Close()
	g := &egress.Gateway{Config: cfg, DB: db, Instance: "test", Fixtures: map[string]string{"test-target:80": origin.Listener.Addr().String()}}
	request := func(token, path string, want int) {
		req := httptest.NewRequestWithContext(t.Context(), "GET", "http://test-target"+path, nil)
		req.Header.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(token+":")))
		w := httptest.NewRecorder()
		g.ServeHTTP(w, req)
		if w.Code != want {
			t.Errorf("%s got %d, want %d", path, w.Code, want)
		}
	}
	var wg sync.WaitGroup
	finish := sync.OnceFunc(func() { close(release); wg.Wait() })
	defer finish()
	for range slots {
		wg.Go(func() { request(a.Token, "/held", 204) })
	}
	timeout := time.After(5 * time.Second)
	for range slots {
		select {
		case <-ready:
		case <-timeout:
			t.Fatal("not all connections reached the origin")
		}
	}
	request(a.Token, "/full", 429)
	request(other.Token, "/other", 204)
	finish()
	request(a.Token, "/released", 204)
}

// In plain HTTP the charge covers the two bodies, excluding the framing,
// interim responses and trailers (Pingora body_bytes_* tests).
func TestEgressdBodyAccounting(t *testing.T) {
	db, cfg := database(t)
	cfg.HTTPSOnly = false
	for _, tc := range []struct {
		name, framing, wire string
		limit               int64
	}{
		{"fixed", "Content-Length: 3\r\n", "abc", 6},
		{"chunked", "Transfer-Encoding: chunked\r\nTrailer: X-End\r\n", "1\r\na\r\n2\r\nbc\r\n0\r\nX-End: yes\r\n\r\n", 6},
		{"overFixed", "Content-Length: 3\r\n", "abc", 2},
		{"overChunked", "Transfer-Encoding: chunked\r\n", "3\r\nabc\r\n0\r\n\r\n", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := gatewayAttempt(t, db)
			cfg.Crawler.SizeLimitBytes = tc.limit
			cfg.Crawler.NetworkRatio = 1
			p := proxyCase{db: db, cfg: cfg, protocol: "plain", attempt: a}
			var received atomic.Int64
			s := p.serve(t, func(w http.ResponseWriter, r *http.Request) {
				n, err := io.Copy(io.Discard, r.Body)
				received.Add(n)
				if err != nil {
					return
				}
				w.Header().Set("Trailer", "X-End")
				io.WriteString(w, "abc")
				w.Header().Set("X-End", "yes")
			})
			c := s.open(t)
			sendProxyBytes(t, c, s.request("POST", "/charge", tc.framing)+tc.wire)
			r := bufio.NewReader(c)
			if tc.limit == 6 {
				resp := proxyResponse(t, r, "POST", 200, "abc")
				if resp.Trailer.Get("X-End") != "yes" {
					t.Error("lost trailer")
				}
			} else {
				s.failedFetch(t, r, "POST")
			}
			saved, err := db.Attempt(t.Context(), a.JobID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.limit == 6 {
				if saved.Revoked || saved.Downloaded != 6 || received.Load() != 3 {
					t.Errorf("charged %d bytes, origin received %d, revoked=%t", saved.Downloaded, received.Load(), saved.Revoked)
				}
			} else if !saved.Revoked || saved.Downloaded > tc.limit || received.Load() > tc.limit {
				t.Errorf("charged %d bytes, received %d, revoked=%t", saved.Downloaded, received.Load(), saved.Revoked)
			}
		})
	}
}
