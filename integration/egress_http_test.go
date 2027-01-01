//go:build integration

package integration

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/seriouscoder43/webshot/internal/egress"
)

func TestEgressdHTTPForwarding(t *testing.T) {
	for _, protocol := range []string{"plain", "HTTP1", "HTTP2"} {
		t.Run(protocol, func(t *testing.T) { testHTTPForwarding(t, protocol) })
	}
}

func testHTTPForwarding(t *testing.T, protocol string) {
	db, c := database(t)
	c.HTTPSOnly = false
	ca, roots := gatewayCertificate(t)
	a := gatewayAttempt(t, db)
	if err := db.AddPrefix(t.Context(), mustLink(t, "test-target/denied"), false); err != nil {
		t.Fatal(err)
	}
	stopped := make(chan struct{})
	disconnected := make(chan struct{})
	aborted := make(chan struct{})
	origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (r.ProtoMajor == 2) != (protocol == "HTTP2") {
			t.Errorf("unexpected upstream protocol %s", r.Proto)
		}
		switch r.URL.Path {
		case "/duplex", "/early":
			if r.ProtoMajor == 1 {
				if err := http.NewResponseController(w).EnableFullDuplex(); err != nil {
					t.Error(err)
				}
			}
			if r.URL.Path == "/early" {
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				io.WriteString(w, "too large")
				w.(http.Flusher).Flush()
				return
			}
			w.(http.Flusher).Flush()
			n, err := io.Copy(io.Discard, r.Body)
			if err != nil {
				t.Error(err)
			}
			fmt.Fprint(w, n)
		case "/abort":
			// Wait for the upload to start before closing mid-request.
			if _, err := io.ReadFull(r.Body, make([]byte, 1)); err != nil {
				t.Error(err)
			}
			defer close(aborted)
			if r.ProtoMajor == 2 {
				panic(http.ErrAbortHandler)
			}
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			conn.Close()
		case "/first", "/second":
			io.WriteString(w, r.URL.Path)
		case "/pending":
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				close(disconnected)
			case <-t.Context().Done():
			}
		case "/events":
			io.WriteString(w, "data: ready\n\n")
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				close(stopped)
			case <-t.Context().Done():
			}
		case "/reject":
			w.WriteHeader(http.StatusRequestEntityTooLarge)
		case "/upload", "/trailers":
			body, err := io.ReadAll(r.Body)
			if err != nil || string(body) != "data" {
				t.Errorf("unexpected request body %q, err=%v", body, err)
			}
			if r.URL.Path == "/trailers" {
				if r.Trailer.Get("X-End") != "end" || len(r.Trailer) != 1 ||
					r.Header.Get("X-First") != "" || r.Header.Get("X-Second") != "" {
					t.Errorf("upstream headers %v, trailers %v", r.Header, r.Trailer)
				}
				if r.ProtoMajor == 2 {
					// The trailer is unknown when the client sees the length.
					w.Header().Set("Content-Length", "2")
					w.(http.Flusher).Flush()
					io.WriteString(w, "ok")
					w.Header().Set(http.TrailerPrefix+"X-Done", "done")
					return
				}
				w.Header().Set("Trailer", "X-Done")
				io.WriteString(w, "ok")
				w.Header().Set("X-Done", "done")
			} else {
				w.WriteHeader(http.StatusNoContent)
			}
		case "/close", "/incomplete":
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			if r.URL.Path == "/close" {
				io.WriteString(conn, "HTTP/1.1 200 OK\r\nConnection: close\r\n\r\nhello")
			} else {
				io.WriteString(conn, "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n")
			}
		default:
			if len("https://test-target")+len(r.RequestURI) != c.URLBytesMax {
				t.Errorf("unexpected upstream path with length %d", len(r.RequestURI))
			}
		}
	}))

	base, target := "https://test-target", "test-target:443"
	if protocol == "plain" {
		base, target = "http://test-target", "test-target:80"
		origin.Start()
	} else {
		origin.EnableHTTP2 = protocol == "HTTP2"
		origin.TLS = &tls.Config{Certificates: []tls.Certificate{ca}}
		origin.StartTLS()
	}
	t.Cleanup(origin.Close)
	proxy := httptest.NewServer(&egress.Gateway{
		Config: c, DB: db, CA: ca, Roots: roots, Instance: "test",
		Fixtures: map[string]string{target: origin.Listener.Addr().String()},
	})
	t.Cleanup(proxy.Close)
	u, _ := url.Parse(proxy.URL)
	u.User = url.UserPassword(a.Token, "")
	tr := &http.Transport{
		Proxy: http.ProxyURL(u), TLSClientConfig: &tls.Config{RootCAs: roots},
		ExpectContinueTimeout: 10 * time.Second,
	}
	t.Cleanup(tr.CloseIdleConnections)
	client := &http.Client{Transport: tr, Timeout: 5 * time.Second}
	raw := proxySocket{
		addr: u.Host, auth: base64.StdEncoding.EncodeToString([]byte(a.Token + ":")),
	}
	if protocol != "plain" {
		raw.roots = roots
	}
	for _, path := range []string{"/duplex", "/early", "/abort"} {
		t.Run("upload"+path, func(t *testing.T) { raw.testUpload(t, path, aborted) })
	}
	if protocol != "plain" {
		t.Run("pipeline", func(t *testing.T) { raw.testPipeline(t, disconnected) })
		t.Run("URL length", func(t *testing.T) {
			href := base + "/" + strings.Repeat("x", c.URLBytesMax-len(base)-1)
			for _, status := range []int{200, 403} {
				resp, err := client.Get(href)
				if err != nil {
					t.Fatal(err)
				}
				resp.Body.Close()
				if resp.StatusCode != status {
					t.Fatalf("URL length %d returned %d, want %d", len(href), resp.StatusCode, status)
				}
				href += "x"
			}
		})
	}

	for _, tc := range []struct {
		path         string
		status       int
		wantContinue bool
	}{
		{"/denied", 403, false},
		{"/reject", 413, false},
		{"/upload", 204, true},
	} {
		t.Run("expect"+tc.path, func(t *testing.T) {
			var gotContinue atomic.Bool
			ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
				Got100Continue: func() { gotContinue.Store(true) },
			})
			req, err := http.NewRequestWithContext(ctx, "POST", base+tc.path, strings.NewReader("data"))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Expect", "100-continue")
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if gotContinue.Load() != tc.wantContinue || resp.StatusCode != tc.status {
				t.Fatalf("100 Continue=%t, final status=%d", gotContinue.Load(), resp.StatusCode)
			}
		})
	}
	t.Run("trailers", func(t *testing.T) {
		req, err := http.NewRequest("POST", base+"/trailers", io.NopCloser(strings.NewReader("data")))
		if err != nil {
			t.Fatal(err)
		}
		req.Header["Connection"] = []string{"X-First", "keep-alive, X-Second, X-Local"}
		req.Header.Set("X-First", "one")
		req.Header.Set("X-Second", "two")
		req.Trailer = http.Header{"X-End": {"end"}, "X-Local": {"local"}}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil || string(body) != "ok" || resp.Trailer.Get("X-Done") != "done" {
			t.Fatalf("response body %q, trailers %v, err=%v", body, resp.Trailer, err)
		}
	})
	t.Run("stream and disconnect", func(t *testing.T) {
		resp, err := client.Get(base + "/events")
		if err != nil {
			t.Fatal(err)
		}
		const event = "data: ready\n\n"
		b := make([]byte, len(event))
		_, err = io.ReadFull(resp.Body, b)
		resp.Body.Close()
		if err != nil || string(b) != event {
			t.Fatalf("event %q, err=%v", b, err)
		}
		select {
		case <-stopped:
		case <-time.After(2 * time.Second):
			t.Fatal("origin request still active after disconnect")
		}
	})

	if protocol == "HTTP1" {
		resp, err := client.Get(base + "/close")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil || string(b) != "hello" || !resp.Close {
			t.Fatalf("close-delimited response %q, close=%t, err=%v", b, resp.Close, err)
		}
	}
	if protocol == "plain" {
		resp, err := client.Get(base + "/incomplete")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if _, err := io.ReadAll(resp.Body); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("incomplete chunked response returned %v", err)
		}
	}
}

// A raw client controls exactly when the next upload bytes arrive and
// can pipeline requests while a response is still in progress.
type proxySocket struct {
	addr, auth string
	roots      *x509.CertPool
}

func (s proxySocket) open(t *testing.T) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", s.addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	conn.SetDeadline(time.Now().Add(4 * time.Second))
	if s.roots == nil {
		return conn
	}
	fmt.Fprintf(conn, "CONNECT test-target:443 HTTP/1.1\r\nHost: test-target:443\r\nProxy-Authorization: Basic %s\r\n\r\n", s.auth)
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: "CONNECT"})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("CONNECT: %v, %v", resp, err)
	}
	return tls.Client(conn, &tls.Config{RootCAs: s.roots, ServerName: "test-target"})
}

func (s proxySocket) testUpload(t *testing.T, path string, aborted <-chan struct{}) {
	conn := s.open(t)
	target, auth := path, ""
	if s.roots == nil {
		target = "http://test-target" + path
		auth = "Proxy-Authorization: Basic " + s.auth + "\r\n"
	}
	const size, prefix = 128 << 10, 8 << 10
	_, err := fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: test-target\r\n%sContent-Length: %d\r\n\r\n%s",
		target, auth, size, strings.Repeat("x", prefix))
	if err != nil {
		t.Fatal(err)
	}
	if path == "/abort" {
		select {
		case <-aborted:
		case <-time.After(2 * time.Second):
			t.Fatal("origin never received the upload")
		}
		// The gateway must end the exchange without more upload bytes.
		// Unread client bytes can turn the TCP close into a reset.
		if _, err := io.Copy(io.Discard, conn); err != nil && !errors.Is(err, syscall.ECONNRESET) {
			t.Fatalf("waiting for gateway to close: %v", err)
		}
		return
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: "POST"})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	status, want := 413, "too large"
	if path == "/duplex" {
		if _, err := io.WriteString(conn, strings.Repeat("x", size-prefix)); err != nil {
			t.Fatal(err)
		}
		status, want = 200, fmt.Sprint(size)
	}
	b, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != status || string(b) != want {
		t.Fatalf("got %d %q, want %d %q, err=%v", resp.StatusCode, b, status, want, err)
	}
}

func (s proxySocket) testPipeline(t *testing.T, disconnected <-chan struct{}) {
	conn := s.open(t)
	reader := bufio.NewReader(conn)
	const next = "GET /second HTTP/1.1\r\nHost: TEST-target:443\r\n\r\n"
	io.WriteString(conn, "GET /first HTTP/1.1\r\nHost: TEST-TARGET\r\n\r\n"+next)
	for _, path := range []string{"/first", "/second"} {
		resp, err := http.ReadResponse(reader, &http.Request{Method: "GET"})
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || string(body) != path {
			t.Fatalf("%s got %q, %v", path, body, err)
		}
	}
	io.WriteString(conn, "GET /pending HTTP/1.1\r\nHost: test-target\r\n\r\n")
	if _, err := http.ReadResponse(reader, &http.Request{Method: "GET"}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(conn, next); err != nil {
		t.Fatal(err)
	}
	conn.Close()
	select {
	case <-disconnected:
	case <-time.After(2 * time.Second):
		t.Fatal("pipelined input hid TLS disconnect")
	}
}

func TestEgressdRevokedUpload(t *testing.T) {
	db, cfg := database(t)
	cfg.HTTPSOnly = false
	a := gatewayAttempt(t, db)
	received := make(chan struct{})
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(received)
		io.Copy(io.Discard, r.Body)
	}))
	defer origin.Close()
	g := &egress.Gateway{
		Config: cfg, DB: db, Instance: "test",
		Fixtures: map[string]string{"test-target:80": origin.Listener.Addr().String()},
	}
	returned := make(chan struct{})
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(returned)
		g.ServeHTTP(w, r)
	}))
	defer proxy.Close()

	// Leave the TCP connection open without sending the promised bytes.
	conn, err := net.DialTimeout("tcp", proxy.Listener.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	auth := base64.StdEncoding.EncodeToString([]byte(a.Token + ":"))
	_, err = fmt.Fprintf(conn, "POST http://test-target/ HTTP/1.1\r\nHost: test-target\r\nProxy-Authorization: Basic %s\r\nContent-Length: 4\r\n\r\n", auth)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-received:
	case <-time.After(3 * time.Second):
		t.Fatal("origin did not receive the upload headers")
	}
	if err := db.Revoke(t.Context(), a.JobID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-returned:
	case <-time.After(2 * time.Second):
		t.Fatal("revocation left the gateway reading the upload")
	}
}

// An unread pipe blocks the first body write without depending on the
// size of TCP buffers or the time it takes for a slow client to fill them.
type stalledDownload struct {
	*httptest.ResponseRecorder
	conn    net.Conn
	writing chan struct{}
}

func (w *stalledDownload) Write(p []byte) (int, error) {
	close(w.writing)
	return w.conn.Write(p)
}

func (w *stalledDownload) SetWriteDeadline(d time.Time) error {
	return w.conn.SetWriteDeadline(d)
}

func TestEgressdRevokedDownload(t *testing.T) {
	db, cfg := database(t)
	cfg.HTTPSOnly = false
	a := gatewayAttempt(t, db)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, "data")
	}))
	defer origin.Close()
	g := &egress.Gateway{
		Config: cfg, DB: db, Instance: "test",
		Fixtures: map[string]string{"test-target:80": origin.Listener.Addr().String()},
	}
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()
	w := &stalledDownload{httptest.NewRecorder(), server, make(chan struct{})}
	req := httptest.NewRequestWithContext(t.Context(), "GET", "http://test-target/", nil)
	req.Header.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(a.Token+":")))
	returned := make(chan any, 1)
	go func() {
		defer func() { returned <- recover() }()
		g.ServeHTTP(w, req)
	}()
	select {
	case <-w.writing:
	case <-time.After(3 * time.Second):
		t.Fatal("gateway never started the download")
	}
	if err := db.Revoke(t.Context(), a.JobID); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-returned:
		if result != http.ErrAbortHandler {
			t.Fatalf("expected download to abort, got %v", result)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("revocation left the gateway writing to the client")
	}
}
