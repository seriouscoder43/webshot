//go:build integration

package integration

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/seriouscoder43/webshot/internal/config"
	"github.com/seriouscoder43/webshot/internal/egress"
	"github.com/seriouscoder43/webshot/internal/store"
)

// The same HTTP/1.1 client talks to the three origin configurations
// supported by egressd. Each case gets its own origin and connection pool.
type proxyCase struct {
	protocol string
	db       *store.Store
	cfg      config.Config
	ca       tls.Certificate
	roots    *x509.CertPool
	attempt  store.Attempt
}

func TestEgressdProxy(t *testing.T) {
	db, cfg := database(t)
	cfg.HTTPSOnly = false
	ca, roots := gatewayCertificate(t)
	for _, protocol := range []string{"plain", "HTTP1", "HTTP2"} {
		t.Run(protocol, func(t *testing.T) {
			p := proxyCase{protocol, db, cfg, ca, roots, gatewayAttempt(t, db)}
			t.Run("requests", p.requests)
			t.Run("headers", p.headers)
			t.Run("encoded", p.encoded)
			t.Run("ranges", p.ranges)
			t.Run("trailers", p.trailers)
			t.Run("bodyless", p.bodyless)
			t.Run("continue", p.continueUpload)
			t.Run("hints", p.earlyHints)
			t.Run("disconnect", p.disconnect)
			t.Run("clientClose", p.clientClose)
			t.Run("early", p.earlyResponse)
			t.Run("incompleteUpload", p.incompleteUpload)
			t.Run("interruptedResponse", p.interruptedResponse)
			t.Run("refused", p.refused)
			t.Run("upgrade", p.upgrade)
			t.Run("routing", p.routing)
			if protocol == "plain" {
				t.Run("targets", p.targets)
			} else {
				t.Run("tls", p.originTLS)
			}
			if protocol != "HTTP2" {
				t.Run("origin", p.http1Origin)
				t.Run("headContinue", p.headContinue)
				t.Run("retry", p.retry)
			} else {
				t.Run("streams", p.streams)
				t.Run("frames", p.frames)
				t.Run("window", p.lastWindowByte)
				t.Run("lengths", p.streamLengths)
				t.Run("failure", p.streamFailure)
			}
		})
	}
}

func (p proxyCase) gateway(t *testing.T, addr string) proxySocket {
	t.Helper()
	target := "test-target:443"
	s := proxySocket{auth: base64.StdEncoding.EncodeToString([]byte(p.attempt.Token + ":")), roots: p.roots}
	if p.protocol == "plain" {
		target = "test-target:80"
		s.roots = nil
	}
	server := httptest.NewServer(&egress.Gateway{DB: p.db, Config: p.cfg, CA: p.ca, Roots: p.roots, Instance: "test", Fixtures: map[string]string{target: addr}})
	t.Cleanup(server.Close)
	s.addr = server.Listener.Addr().String()
	return s
}

func (p proxyCase) serve(t *testing.T, h http.HandlerFunc) proxySocket {
	t.Helper()
	origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (p.protocol == "HTTP2") != (r.ProtoMajor == 2) || (p.protocol == "plain") != (r.TLS == nil) {
			t.Errorf("unexpected origin protocol %s, TLS=%t", r.Proto, r.TLS != nil)
		}
		h(w, r)
	}))
	if p.protocol == "plain" {
		origin.Start()
	} else {
		origin.EnableHTTP2 = p.protocol == "HTTP2"
		origin.TLS = &tls.Config{Certificates: []tls.Certificate{p.ca}}
		origin.StartTLS()
	}
	t.Cleanup(origin.Close)
	return p.gateway(t, origin.Listener.Addr().String())
}

// Avoid client-side retries, automatic decompression and consumption of
// informational responses. Preserve a single reader for the whole exchange.
func (s proxySocket) request(method, path, fields string) string {
	auth := ""
	if s.roots == nil {
		path = "http://test-target" + path
		auth = "Proxy-Authorization: Basic " + s.auth + "\r\n"
	}
	return method + " " + path + " HTTP/1.1\r\nHost: test-target\r\n" + auth + fields + "\r\n"
}

func sendProxyBytes(t *testing.T, c net.Conn, wire string) {
	t.Helper()
	if _, err := io.WriteString(c, wire); err != nil {
		t.Fatal(err)
	}
}

func proxyResponse(t *testing.T, r *bufio.Reader, method string, status int, body string) *http.Response {
	t.Helper()
	resp, err := http.ReadResponse(r, &http.Request{Method: method})
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != status || string(b) != body {
		t.Fatalf("%s got %d %.100q (%d bytes), %v, want %d %.100q (%d bytes)", method, resp.StatusCode, b, len(b), err, status, body, len(body))
	}
	return resp
}

// Hyper tests/client.rs and tests/integration.rs, Pingora test_upstream.rs.
// Use a second transaction to catch surplus or lost framing bytes.
func (p proxyCase) requests(t *testing.T) {
	for _, tc := range []struct{ name, method, path, fields, wire, body string }{
		{"implicit", "GET", "/", "", "", ""},
		{"query", "GET", "/docs?q=a%2Fb&b=2&b=1", "", "", ""},
		{"escaped", "GET", "/a%20b?link=http://host/path", "", "", ""},
		{"emptyQuery", "GET", "/path?", "", "", ""},
		{"getFixed", "GET", "/data", "Content-Length: 3\r\n", "abc", "abc"},
		{"getChunked", "GET", "/data", "Transfer-Encoding: chunked\r\n", "3\r\nabc\r\n0\r\n\r\n", "abc"},
		{"postEmpty", "POST", "/data", "", "", ""},
		{"postZero", "POST", "/data", "Content-Length: 0\r\n", "", ""},
		{"postEmptyChunk", "POST", "/data", "Transfer-Encoding: chunked\r\n", "0\r\n\r\n", ""},
		{"postFixed", "POST", "/data", "Content-Length: 5\r\n", "abcde", "abcde"},
		{"postChunked", "POST", "/data", "Transfer-Encoding: chunked\r\n", "2;k=v\r\nab\r\n3\r\ncde\r\n0\r\n\r\n", "abcde"},
		{"reframe", "POST", "/data", "Connection: Transfer-Encoding\r\nTransfer-Encoding: chunked\r\n", "3\r\nabc\r\n0\r\n\r\n", "abc"},
		{"namedLength", "POST", "/data", "Connection: Content-Length\r\nContent-Length: 3\r\n", "abc", "abc"},
		{"namedZero", "POST", "/data", "Connection: Content-Length\r\nContent-Length: 0\r\n", "", ""},
		{"fixedLarge", "PUT", "/data", "Content-Length: 131072\r\n", strings.Repeat("x", 128<<10), strings.Repeat("x", 128<<10)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := p.serve(t, func(w http.ResponseWriter, r *http.Request) {
				b, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				if r.Host != "test-target" || r.URL.IsAbs() || r.Header.Get("Proxy-Authorization") != "" {
					t.Errorf("unexpected forwarded request for %q at %q", r.Host, r.RequestURI)
				}
				w.Header().Set("X-Origin", r.RemoteAddr)
				fmt.Fprintf(w, "%s %s %d", r.Method, r.RequestURI, len(b))
				if r.RequestURI != "/next" && string(b) != tc.body {
					t.Errorf("origin got %.60q", b)
				}
			})
			c := s.open(t)
			r := bufio.NewReader(c)
			wire := s.request(tc.method, tc.path, tc.fields) + tc.wire
			if tc.name == "implicit" && p.protocol == "plain" {
				wire = s.request("GET", "", "")
			}
			sendProxyBytes(t, c, wire+s.request("GET", "/next", ""))
			first := proxyResponse(t, r, tc.method, 200, fmt.Sprintf("%s %s %d", tc.method, tc.path, len(tc.body)))
			second := proxyResponse(t, r, "GET", 200, "GET /next 0")
			if id := first.Header.Get("X-Origin"); id == "" || id != second.Header.Get("X-Origin") {
				t.Error("origin connection was not reused")
			}
		})
	}
}

func (p proxyCase) headers(t *testing.T) {
	// Check both directions. The proxy consumes TE and determines framing on each hop.
	check := func(h http.Header) {
		t.Helper()
		for _, k := range []string{"Connection", "Keep-Alive", "Proxy-Connection", "Proxy-Authorization", "Proxy-Authenticate", "TE", "X-First", "X-Second"} {
			if _, ok := h[http.CanonicalHeaderKey(k)]; ok {
				t.Errorf("forwarded hop header %s", k)
			}
		}
		if !slices.Equal(h.Values("X-Regular"), []string{"one", "two"}) || !slices.Equal(h.Values("X-Empty"), []string{""}) {
			t.Errorf("repeated or empty field changed: %v", h)
		}
	}
	s := p.serve(t, func(w http.ResponseWriter, r *http.Request) {
		check(r.Header)
		h := w.Header()
		if r.ProtoMajor == 1 {
			h["Connection"] = []string{"X-First", "keep-alive, x-second"}
			h.Set("Keep-Alive", "timeout=20")
			h.Set("X-First", "private")
			h.Set("X-Second", "private")
			h.Set("Proxy-Connection", "keep-alive")
		}
		h.Set("Proxy-Authenticate", "Basic")
		h["Set-Cookie"] = []string{"one=1", "two=2"}
		h["X-Regular"] = []string{"one", "two"}
		h.Set("X-Empty", "")
		h.Set("Date", "Mon, 01 Jan 2024 00:00:00 GMT")
		io.WriteString(w, "ok")
	})
	for _, te := range []string{"TE: trailers\r\n", "TE: deflate, trailers\r\n", "TE: deflate\r\nTE: trailers\r\n", "TE: deflate\r\n"} {
		c := s.open(t)
		sendProxyBytes(t, c, s.request("GET", "/headers", "Connection: X-First, TE\r\nConnection: keep-alive, x-second\r\nKeep-Alive: timeout=5\r\nProxy-Connection: keep-alive\r\nX-First: local\r\nX-Second: local\r\nx-Regular:\tone\t\r\nX-Regular: two\r\nX-Empty:\r\n"+te))
		resp := proxyResponse(t, bufio.NewReader(c), "GET", 200, "ok")
		check(resp.Header)
		if !slices.Equal(resp.Header.Values("Set-Cookie"), []string{"one=1", "two=2"}) || resp.Header.Get("Date") != "Mon, 01 Jan 2024 00:00:00 GMT" {
			t.Errorf("response metadata changed: %v", resp.Header)
		}
		c.Close()
	}
}

func (p proxyCase) encoded(t *testing.T) {
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	io.WriteString(z, strings.Repeat("resource", 256))
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	for _, accept := range []string{"", "gzip"} {
		s := p.serve(t, func(w http.ResponseWriter, r *http.Request) {
			if got := r.Header.Get("Accept-Encoding"); got != accept {
				t.Errorf("origin got Accept-Encoding %q, want %q", got, accept)
			}
			w.Header().Set("Content-Encoding", "gzip")
			w.Write(b.Bytes())
		})
		fields := ""
		if accept != "" {
			fields = "Accept-Encoding: " + accept + "\r\n"
		}
		c := s.open(t)
		sendProxyBytes(t, c, s.request("GET", "/compressed", fields))
		resp := proxyResponse(t, bufio.NewReader(c), "GET", 200, b.String())
		if resp.Header.Get("Content-Encoding") != "gzip" {
			t.Fatal("lost content encoding")
		}
		c.Close()
	}
}

func (p proxyCase) ranges(t *testing.T) {
	const multi = "--part\r\nContent-Range: bytes 0-1/6\r\n\r\nab\r\n--part\r\nContent-Range: bytes 4-5/6\r\n\r\nef\r\n--part--\r\n"
	s := p.serve(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Range") {
		case "bytes=0-1":
			w.Header().Set("Content-Range", "bytes 0-1/6")
			w.WriteHeader(206)
			io.WriteString(w, "ab")
		case "bytes=0-1,4-5":
			w.Header().Set("Content-Type", "multipart/byteranges; boundary=part")
			w.WriteHeader(206)
			io.WriteString(w, multi)
		default:
			t.Errorf("unexpected Range %q", r.Header.Get("Range"))
		}
	})
	c := s.open(t)
	r := bufio.NewReader(c)
	sendProxyBytes(t, c, s.request("GET", "/part", "Range: bytes=0-1\r\n")+s.request("GET", "/part", "Range: bytes=0-1,4-5\r\n"))
	if proxyResponse(t, r, "GET", 206, "ab").Header.Get("Content-Range") != "bytes 0-1/6" {
		t.Error("lost content range")
	}
	if proxyResponse(t, r, "GET", 206, multi).Header.Get("Content-Type") != "multipart/byteranges; boundary=part" {
		t.Error("lost multipart boundary")
	}
}

func (p proxyCase) trailers(t *testing.T) {
	for _, tc := range []struct{ name, decl string }{
		{"declared", "Trailer: X-End, X-Other, X-Local\r\n"},
		{"late", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := p.serve(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/next" {
					io.WriteString(w, "next")
					return
				}
				b, err := io.ReadAll(r.Body)
				if err != nil || string(b) != "abc" || !slices.Equal(r.Trailer.Values("X-End"), []string{"one", "two"}) || r.Trailer.Get("X-Other") != "more" || len(r.Trailer) != 2 {
					t.Errorf("origin body %q, trailers %v, %v, want ordered X-End and X-Other", b, r.Trailer, err)
				}
				if r.ProtoMajor == 1 {
					w.Header().Set("Connection", "X-Local")
					w.Header().Set("Trailer", "X-Local, X-End")
				} else {
					w.Header().Set("Trailer", "X-End")
				}
				io.WriteString(w, "abc")
				w.Header()["X-End"] = []string{"first", "second"}
				w.Header().Set(http.TrailerPrefix+"X-Late", "late")
				if r.ProtoMajor == 1 {
					w.Header().Set("X-Local", "local")
				}
			})
			c := s.open(t)
			r := bufio.NewReader(c)
			sendProxyBytes(t, c, s.request("POST", "/trailers", "Transfer-Encoding: chunked\r\nConnection: X-Local, TE\r\nTE: trailers\r\n"+tc.decl)+
				"3\r\nabc\r\n0\r\nx-end: one\r\nX-Other: more\r\nX-End: two\r\nX-Local: local\r\n\r\n"+s.request("GET", "/next", ""))
			resp := proxyResponse(t, r, "POST", 200, "abc")
			if !slices.Equal(resp.Trailer.Values("X-End"), []string{"first", "second"}) || resp.Trailer.Get("X-Late") != "late" || len(resp.Trailer) != 2 {
				t.Errorf("client trailers %v", resp.Trailer)
			}
			proxyResponse(t, r, "GET", 200, "next")
		})
	}
}

func (p proxyCase) bodyless(t *testing.T) {
	for _, tc := range []struct {
		name, method, length string
		status               int
	}{
		{"head", "HEAD", "42", 200}, {"noLength", "HEAD", "", 200}, {"head204", "HEAD", "", 204},
		{"head304", "HEAD", "", 304}, {"noContent", "POST", "", 204}, {"notModified", "GET", "", 304}, {"zero", "GET", "0", 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := p.serve(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/next" {
					io.WriteString(w, "next")
					return
				}
				if tc.length != "" {
					w.Header().Set("Content-Length", tc.length)
				}
				w.Header().Set("ETag", `"abc"`)
				w.WriteHeader(tc.status)
				w.(http.Flusher).Flush()
			})
			c := s.open(t)
			r := bufio.NewReader(c)
			sendProxyBytes(t, c, s.request(tc.method, "/first", "")+s.request("GET", "/next", ""))
			resp := proxyResponse(t, r, tc.method, tc.status, "")
			if resp.Header.Get("ETag") != `"abc"` || resp.Close || (tc.method == "HEAD" && resp.Header.Get("Content-Length") != tc.length) || (tc.status == 204 && resp.Header.Get("Content-Length") != "") {
				t.Errorf("unexpected metadata %v, close=%t", resp.Header, resp.Close)
			}
			proxyResponse(t, r, "GET", 200, "next")
		})
	}
}

func (p proxyCase) continueUpload(t *testing.T) {
	s := p.serve(t, func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		fmt.Fprintf(w, "read:%s", b)
	})
	for _, tc := range []struct{ name, expect, fields, wire, want string }{
		{"upper", "100-CONTINUE", "Content-Length: 3\r\n", "abc", "abc"},
		{"chunks", "100-continue", "Transfer-Encoding: chunked\r\n", "3\r\nabc\r\n0\r\n\r\n", "abc"},
		{"empty", "100-continue", "Content-Length: 0\r\n", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := s.open(t)
			r := bufio.NewReader(c)
			sendProxyBytes(t, c, s.request("GET", "/prior", "")+s.request("POST", "/expect", "Expect: "+tc.expect+"\r\n"+tc.fields))
			proxyResponse(t, r, "GET", 200, "read:")
			if tc.wire != "" {
				proxyResponse(t, r, "POST", 100, "")
				sendProxyBytes(t, c, tc.wire)
			}
			proxyResponse(t, r, "POST", 200, "read:"+tc.want)
		})
	}
}

// Pingora test_103 and read_informational_multiple_combined_with_final.
// RFC 9110 section 15.2 requires relaying origin-initiated hints. Read
// the interim responses explicitly so losing them cannot look like success.
func (p proxyCase) earlyHints(t *testing.T) {
	for _, method := range []string{"GET", "HEAD"} {
		t.Run(method, func(t *testing.T) {
			s := p.serve(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/next" {
					io.WriteString(w, "next")
					return
				}
				for _, link := range []string{"</a.css>; rel=preload", "</b.js>; rel=preload"} {
					w.Header().Set("Link", link)
					w.WriteHeader(http.StatusEarlyHints)
				}
				w.Header().Del("Link")
				w.Header().Set("Content-Length", "4")
				io.WriteString(w, "done")
			})
			c := s.open(t)
			r := bufio.NewReader(c)
			sendProxyBytes(t, c, s.request(method, "/hints", "")+s.request("GET", "/next", ""))
			var got []string
			for {
				resp, err := http.ReadResponse(r, &http.Request{Method: method})
				if err != nil {
					t.Fatal(err)
				}
				body, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err != nil {
					t.Fatal(err)
				}
				if resp.StatusCode == 103 {
					got = append(got, resp.Header.Get("Link"))
					continue
				}
				want := "done"
				if method == "HEAD" {
					want = ""
				}
				if resp.StatusCode != 200 || string(body) != want || resp.Header.Get("Link") != "" {
					t.Fatalf("final response %d, headers %v, body %q", resp.StatusCode, resp.Header, body)
				}
				break
			}
			if !slices.Equal(got, []string{"</a.css>; rel=preload", "</b.js>; rel=preload"}) {
				t.Errorf("got %d of 2 origin 103 responses, links %q", len(got), got)
			}
			proxyResponse(t, r, "GET", 200, "next")
		})
	}
}

func (p proxyCase) disconnect(t *testing.T) {
	received, done := make(chan struct{}), make(chan struct{})
	stop := make(chan struct{})
	s := p.serve(t, func(_ http.ResponseWriter, r *http.Request) {
		close(received)
		select {
		case <-r.Context().Done():
			close(done)
		case <-stop:
		}
	})
	defer close(stop)
	c := s.open(t)
	sendProxyBytes(t, c, s.request("GET", "/pending", ""))
	select {
	case <-received:
	case <-time.After(3 * time.Second):
		t.Fatal("request did not reach origin")
	}
	c.Close()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("origin still active after disconnect before headers")
	}
}

func (p proxyCase) earlyResponse(t *testing.T) {
	// Hyper http2_responds_before_consuming_request_body_with_trailers
	// and Pingora test_close_on_response_before_downstream_finish.
	s := p.serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Origin", r.RemoteAddr)
		if r.URL.Path == "/next" {
			io.WriteString(w, "next")
			return
		}
		if r.ProtoMajor == 1 {
			if err := http.NewResponseController(w).EnableFullDuplex(); err != nil {
				t.Error(err)
				return
			}
		}
		if _, err := io.ReadFull(r.Body, make([]byte, 1)); err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Trailer", "X-End")
		w.WriteHeader(413)
		io.WriteString(w, "too large")
		w.Header().Set("X-End", "yes")
	})
	c := s.open(t)
	sendProxyBytes(t, c, s.request("POST", "/early", "Content-Length: 1000000\r\n")+"a")
	resp := proxyResponse(t, bufio.NewReader(c), "POST", 413, "too large")
	if !resp.Close || resp.Trailer.Get("X-End") != "yes" {
		t.Errorf("close=%t, trailers %v", resp.Close, resp.Trailer)
	}
	c.Close()
	next := s.open(t)
	sendProxyBytes(t, next, s.request("GET", "/next", ""))
	after := proxyResponse(t, bufio.NewReader(next), "GET", 200, "next")
	if p.protocol != "HTTP2" && resp.Header.Get("X-Origin") == after.Header.Get("X-Origin") {
		t.Error("reused HTTP/1 origin with unfinished upload")
	}
}

func (p proxyCase) upgrade(t *testing.T) {
	s := p.serve(t, func(w http.ResponseWriter, r *http.Request) { t.Errorf("origin received %s", r.RequestURI) })
	for _, tc := range []struct{ name, fields, body string }{
		{"websocket", "Connection: Upgrade\r\nUpgrade: websocket\r\n", ""},
		{"mixedCase", "Connection: UpGrAdE\r\nUpGrAdE: WebSocket\r\nContent-Length: 3\r\n", "abc"},
		{"h2c", "Upgrade: h2c\r\n", ""},
		{"chunked", "Upgrade: websocket\r\nTransfer-Encoding: chunked\r\n", "3\r\nabc\r\n0\r\n\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := s.open(t)
			sendProxyBytes(t, c, s.request("GET", "/upgrade", tc.fields)+tc.body)
			resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: "GET"})
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != 403 {
				t.Fatalf("upgrade returned %d", resp.StatusCode)
			}
		})
	}
}

func (p proxyCase) clientClose(t *testing.T) {
	s := p.serve(t, func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if len(b) != 0 || err != nil {
			t.Errorf("unframed GET body %q, %v", b, err)
		}
		io.WriteString(w, "complete")
	})
	c := s.open(t)
	sendProxyBytes(t, c, s.request("GET", "/close", "Connection: close\r\n")+"unused")
	resp := proxyResponse(t, bufio.NewReader(c), "GET", 200, "complete")
	if !resp.Close {
		t.Error("response ignored client close")
	}
}

// Pingora test_upload_connection_die uses a delayed origin close. Make
// the order explicit instead, keeping the rest of the upload pending.
func (p proxyCase) interruptedResponse(t *testing.T) {
	release := make(chan struct{})
	s := p.serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 1 {
			if err := http.NewResponseController(w).EnableFullDuplex(); err != nil {
				t.Error(err)
				return
			}
		}
		if _, err := io.ReadFull(r.Body, make([]byte, 1)); err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Length", "10")
		io.WriteString(w, "first")
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
		panic(http.ErrAbortHandler)
	})
	finish := sync.OnceFunc(func() { close(release) })
	defer finish()
	c := s.open(t)
	sendProxyBytes(t, c, s.request("POST", "/upload", "Content-Length: 1048576\r\n")+"a")
	resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: "POST"})
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 5)
	if _, err := io.ReadFull(resp.Body, b); err != nil || string(b) != "first" || resp.StatusCode != 200 {
		t.Fatalf("prefix %q, %v, %v", b, resp, err)
	}
	finish()
	tail, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if len(tail) != 0 || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("expected a truncated download, got %q, %v", tail, err)
	}
}

func (p proxyCase) refused(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	s := p.gateway(t, addr)
	c := s.open(t)
	sendProxyBytes(t, c, s.request("GET", "/refused", ""))
	s.failedFetch(t, bufio.NewReader(c), "GET")
}
