//go:build integration

package integration

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json/v2"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/seriouscoder43/webshot/internal/capture"
	"github.com/seriouscoder43/webshot/internal/egress"
	"github.com/seriouscoder43/webshot/internal/link"
	"github.com/seriouscoder43/webshot/internal/remote"
	"github.com/seriouscoder43/webshot/internal/store"
	"github.com/seriouscoder43/webshot/internal/store/sharedstate"
)

func gatewayCertificate(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	cert := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		DNSNames:              []string{"test-target", "other.test-target"},
		NotBefore:             time.Now().Add(-time.Minute),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(
		rand.Reader,
		cert,
		cert,
		&key.PublicKey,
		key,
	)
	if err != nil {
		t.Fatal(err)
	}

	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}

	roots := x509.NewCertPool()
	roots.AddCert(parsed)

	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  key,
	}, roots
}

func gatewayAttempt(t *testing.T, db *store.Store) store.Attempt {
	t.Helper()
	return runningAttempt(t, db, time.Minute)
}

func runningAttempt(t *testing.T, db *store.Store, budget time.Duration) store.Attempt {
	t.Helper()
	j, _, err := db.CreateJob(t.Context(), mustLink(t, "test-target"), 0, budget)
	if err != nil {
		t.Fatal(err)
	}

	reserveTestAttempt(t, db, j.ID)
	if err := startTestAttempt(t.Context(), db, j.ID, j.Deadline); err != nil {
		t.Fatal(err)
	}

	a, err := db.Attempt(t.Context(), j.ID)
	if err != nil {
		t.Fatal(err)
	}

	return a
}

func TestEgressdEnforcesHTTPSPolicy(t *testing.T) {
	for _, origin := range []string{"127.0.0.1:0", "[::1]:0"} {
		t.Run(origin, func(t *testing.T) { testHTTPSPolicy(t, origin) })
	}
}

func testHTTPSPolicy(t *testing.T, origin string) {
	db, c := database(t)
	ca, roots := gatewayCertificate(t)
	const resource = "/img//logo.svg?next=//"
	var hits, connections atomic.Int64
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(
		w http.ResponseWriter,
		r *http.Request,
	) {
		hits.Add(1)
		if r.URL.Path == "/close" {
			w.Header().Set("Connection", "close")
		}
		if r.URL.Path == "/redirect" {
			w.Header().Set("Location", "https://test-target"+resource)
			w.WriteHeader(http.StatusFound)
			return
		}
		_, _ = io.WriteString(w, r.RequestURI)
	}))
	// The browser uses IPv4 to reach the proxy even for IPv6-only origins.
	upstream.Listener.Close()
	listener, err := net.Listen("tcp", origin)
	if err != nil {
		t.Fatal(err)
	}
	upstream.Listener = listener
	upstream.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	upstream.TLS = &tls.Config{Certificates: []tls.Certificate{ca}}
	upstream.StartTLS()
	defer upstream.Close()

	g := &egress.Gateway{
		Config:   c,
		DB:       db,
		CA:       ca,
		Roots:    roots,
		Instance: "first",
		Fixtures: map[string]string{"test-target:443": upstream.Listener.Addr().String()},
	}
	proxy := httptest.NewServer(g)
	defer proxy.Close()
	if proxy.Listener.Addr().(*net.TCPAddr).IP.To4() == nil {
		t.Fatal("expected an IPv4 proxy listener")
	}

	a := gatewayAttempt(t, db)
	u, _ := url.Parse(proxy.URL)
	u.User = url.UserPassword(a.Token, "")
	tr := &http.Transport{
		Proxy:           http.ProxyURL(u),
		TLSClientConfig: &tls.Config{RootCAs: roots},
	}
	defer tr.CloseIdleConnections()

	client := &http.Client{
		Transport: tr,
		Timeout:   5 * time.Second,
	}
	for _, path := range []string{"/private", "/img//denied.svg"} {
		l := mustLink(t, "test-target"+path)
		if err := db.AddPrefix(t.Context(), l, false); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct {
		path   string
		status int
		hits   int64
		want   string
	}{
		{"/private", 403, 0, ""},
		{"/public", 200, 1, "/public"},
		{"/img/denied.svg", 403, 1, ""},
		{"/img///denied.svg", 403, 1, ""},
		{resource, 200, 2, "/img/logo.svg?next=//"},
		{"/redirect", 200, 4, "/img/logo.svg?next=//"},
		{"/close", 200, 5, "/close"},
		{"/again", 200, 6, "/again"},
	} {
		r, err := client.Get("https://test-target" + tc.path)
		if err != nil {
			t.Fatal(err)
		}

		body, err := io.ReadAll(r.Body)
		r.Body.Close()
		if tc.want != "" && string(body) != tc.want {
			t.Fatalf("upstream received %q, want %q", body, tc.want)
		}
		if err != nil || r.StatusCode != tc.status || hits.Load() != tc.hits {
			t.Fatalf(
				"%s: status=%d hits=%d err=%v",
				tc.path,
				r.StatusCode,
				hits.Load(),
				err,
			)
		}
	}

	// A denied path closes the first tunnel. The next tunnel reuses its
	// upstream connection through the redirect until the origin closes it.
	if got := connections.Load(); got != 3 {
		t.Fatalf("got %d upstream connections for %d requests, want 3", got, hits.Load())
	}

	if err := db.Revoke(t.Context(), a.JobID); err != nil {
		t.Fatal(err)
	}

	if resp, err := client.Get("https://test-target/public"); err == nil {
		resp.Body.Close()
		t.Fatal("egressd accepted a revoked attempt token")
	}

	if hits.Load() != 6 {
		t.Fatal("revoked capture reached upstream")
	}
}

func TestEgressdHTTP2Multiplexing(t *testing.T) {
	db, c := database(t)
	ca, roots := gatewayCertificate(t)
	stream, release := context.WithCancel(t.Context())
	canceled := make(chan struct{})
	var hits atomic.Int64
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.ProtoMajor != 2 || r.TLS.NegotiatedProtocol != "h2" || r.TLS.ServerName != r.Host ||
			r.Header.Get("Proxy-Authorization") != "" {
			t.Errorf("unexpected upstream request: %s %s, TLS %s %s", r.Proto, r.Host, r.TLS.ServerName, r.TLS.NegotiatedProtocol)
		}
		w.Header().Set("X-Connection", r.RemoteAddr)
		switch r.URL.Path {
		case "/stream":
			w.Header().Set("Trailer", "X-Complete")
			io.WriteString(w, "first")
			w.(http.Flusher).Flush()
			select {
			case <-stream.Done():
				io.WriteString(w, "last")
				w.Header().Set("X-Complete", "yes")
			case <-r.Context().Done():
			}
		case "/pending":
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				close(canceled)
			case <-stream.Done():
			}
		case "/redirect":
			http.Redirect(w, r, "/resource", http.StatusFound)
		case "/post":
			body, err := io.ReadAll(r.Body)
			if err != nil || r.Method != "POST" || string(body) != "payload" {
				t.Errorf("unexpected upload: %s %q %v", r.Method, body, err)
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			io.WriteString(w, "ok")
		}
	}))
	upstream.EnableHTTP2 = true
	upstream.TLS = &tls.Config{Certificates: []tls.Certificate{ca}}
	upstream.StartTLS()
	defer upstream.Close()
	defer release()
	target := upstream.Listener.Addr().String()
	proxy := httptest.NewServer(&egress.Gateway{
		Config: c, DB: db, CA: ca, Roots: roots, Instance: "test",
		Fixtures: map[string]string{"test-target:443": target, "other.test-target:443": target},
	})
	defer proxy.Close()
	client := func(a store.Attempt) *http.Client {
		u, _ := url.Parse(proxy.URL)
		u.User = url.UserPassword(a.Token, "")
		tr := &http.Transport{
			Proxy:             http.ProxyURL(u),
			TLSClientConfig:   &tls.Config{RootCAs: roots},
			ForceAttemptHTTP2: true,
		}
		t.Cleanup(tr.CloseIdleConnections)
		return &http.Client{Transport: tr, Timeout: 10 * time.Second}
	}

	a := gatewayAttempt(t, db)
	first, second := client(a), client(a)
	resp, err := first.Get("https://test-target/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	conn := resp.Header.Get("X-Connection")
	buf := make([]byte, 5)
	if _, err := io.ReadFull(resp.Body, buf); err != nil || string(buf) != "first" || conn == "" || resp.Proto != "HTTP/1.1" {
		t.Fatalf("stream did not start: %q, %v, %v", buf, resp, err)
	}

	// The first stream remains open while another tunnel sends a POST
	// and closes. A new tunnel should still use the same HTTP/2 connection.
	req, err := http.NewRequest("POST", "https://test-target/post", strings.NewReader("payload"))
	if err != nil {
		t.Fatal(err)
	}
	req.Close = true
	post, err := second.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	post.Body.Close()
	if post.StatusCode != 204 || post.Header.Get("X-Connection") != conn || post.Proto != "HTTP/1.1" {
		t.Fatalf("POST did not share the upstream connection: %v", post)
	}

	get := func(path string, status int, shared bool) {
		t.Helper()
		r, err := second.Get("https://" + path)
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(r.Body)
		r.Body.Close()
		if err != nil || r.StatusCode != status || r.Proto != "HTTP/1.1" ||
			(r.Header.Get("X-Connection") == conn) != shared || (status == 200 && string(b) != "ok") {
			t.Fatalf("%s: response %v, body %q, err=%v", path, r, b, err)
		}
	}
	get("test-target/redirect", 200, true)
	get("other.test-target/resource", 200, false)

	// Revoking another attempt at the same origin must leave /stream intact.
	other := gatewayAttempt(t, db)
	pending, err := client(other).Get("https://test-target/pending")
	if err != nil {
		t.Fatal(err)
	}
	defer pending.Body.Close()
	if id := pending.Header.Get("X-Connection"); id == "" || id == conn {
		t.Fatal("expected a separate upstream connection for the second attempt")
	}
	if err := db.Revoke(t.Context(), other.JobID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("revocation did not cancel the HTTP/2 stream")
	}

	if err := db.AddPrefix(t.Context(), mustLink(t, "test-target/resource"), false); err != nil {
		t.Fatal(err)
	}
	get("test-target/resource", 403, false)
	if hits.Load() != 6 {
		t.Fatalf("unexpected upstream request count: %d", hits.Load())
	}
	release()
	body, err := io.ReadAll(resp.Body)
	if err != nil || string(body) != "last" || resp.Trailer.Get("X-Complete") != "yes" {
		t.Fatalf("interrupted stream: %q, trailers %v, err=%v", body, resp.Trailer, err)
	}
}

func TestEgressdPlainHTTPReuse(t *testing.T) {
	db, c := database(t)
	c.HTTPSOnly = false
	var hits, connections atomic.Int64
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, "ok")
	}))
	upstream.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	upstream.Start()
	defer upstream.Close()
	target := upstream.Listener.Addr().String()
	proxy := httptest.NewServer(&egress.Gateway{
		Config: c, DB: db, Instance: "first",
		Fixtures: map[string]string{"test-target:80": target, "other.test-target:80": target},
	})
	defer proxy.Close()

	first, second := gatewayAttempt(t, db), gatewayAttempt(t, db)
	get := func(a store.Attempt, href string, status int, want int64) {
		t.Helper()
		u, _ := url.Parse(proxy.URL)
		u.User = url.UserPassword(a.Token, "")
		// Use a fresh browser connection on every request.
		tr := &http.Transport{Proxy: http.ProxyURL(u)}
		defer tr.CloseIdleConnections()
		client := &http.Client{Transport: tr, Timeout: 5 * time.Second}
		resp, err := client.Get("http://" + href)
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != status || (status == 200 && string(data) != "ok") {
			t.Fatalf("%s: status=%d, body=%q, err=%v", href, resp.StatusCode, data, err)
		}
		if got := connections.Load(); got != want {
			t.Fatalf("%s: got %d upstream connections, want %d", href, got, want)
		}
	}
	get(first, "test-target/one", 200, 1)
	get(first, "test-target/two", 200, 1)
	get(second, "test-target/one", 200, 2)
	get(first, "other.test-target/one", 200, 3)
	if err := db.AddPrefix(t.Context(), mustLink(t, "test-target/two"), false); err != nil {
		t.Fatal(err)
	}
	get(first, "test-target/two", 403, 3)
	if hits.Load() != 4 {
		t.Fatal("blocked request reached a pooled connection")
	}
	for _, tc := range []struct {
		a    store.Attempt
		want int64
	}{{first, 6}, {second, 2}} {
		a, err := db.Attempt(t.Context(), tc.a.JobID)
		if err != nil || a.Downloaded != tc.want {
			t.Fatalf("traffic = %d, want %d, err=%v", a.Downloaded, tc.want, err)
		}
	}
}

func TestEgressdTrafficGrants(t *testing.T) {
	db, _ := database(t)
	a := gatewayAttempt(t, db)
	ctx := t.Context()
	grants, err := os.ReadFile("../deploy/postgres/egress-grants.sql")
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.Shared.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	for _, stmt := range []string{"create role webshot_egress", string(grants), "set local role webshot_egress"} {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	q := sharedstate.New(tx)
	if _, err := q.BindCaptureGateway(ctx, sharedstate.BindCaptureGatewayParams{
		GatewayID: "test", Token: a.Token,
	}); err != nil {
		t.Fatal(err)
	}
	for _, wantRevoked := range []bool{false, true} {
		revoked, err := q.ChargeCaptureTraffic(ctx, sharedstate.ChargeCaptureTrafficParams{
			Bytes: 1, TrafficLimit: 1, AttemptID: a.AttemptID, GatewayID: "test", LimitResult: []byte("limit"),
		})
		if err != nil || revoked != wantRevoked {
			t.Fatalf("revoked=%t, want %t, err=%v", revoked, wantRevoked, err)
		}
	}
}

func TestEgressdConcurrentTrafficLimit(t *testing.T) {
	db, c := database(t)
	c.HTTPSOnly = false
	c.Crawler.SizeLimitBytes = 4
	c.Crawler.NetworkRatio = 1

	// Release eight one-byte responses at once, with room for exactly four.
	const requests = 8
	var waiting atomic.Int64
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if waiting.Add(1) == requests {
			close(release)
		}
		select {
		case <-release:
			_, _ = io.WriteString(w, "x")
		case <-r.Context().Done():
		}
	}))
	defer upstream.Close()
	proxy := httptest.NewServer(&egress.Gateway{
		Config: c, DB: db, Instance: "first",
		Fixtures: map[string]string{"test-target:80": upstream.Listener.Addr().String()},
	})
	defer proxy.Close()
	a := gatewayAttempt(t, db)
	u, _ := url.Parse(proxy.URL)
	u.User = url.UserPassword(a.Token, "")
	tr := &http.Transport{Proxy: http.ProxyURL(u)}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 5 * time.Second}
	sizes := make(chan int, requests)
	for range requests {
		go func() {
			resp, err := client.Get("http://test-target/body")
			if err != nil {
				t.Error(err)
				sizes <- 0
				return
			}
			// A refused charge truncates the advertised body.
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != 200 || (err != nil && !errors.Is(err, io.ErrUnexpectedEOF)) {
				t.Errorf("unexpected response: %d, %v", resp.StatusCode, err)
			}
			sizes <- len(body)
		}()
	}
	var sent int64
	for range requests {
		sent += int64(<-sizes)
	}
	a, err := db.Attempt(t.Context(), a.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if sent != c.Crawler.SizeLimitBytes || a.Downloaded != sent || !a.Revoked {
		t.Fatalf("sent %d bytes, charged %d, revoked %t", sent, a.Downloaded, a.Revoked)
	}
}

// Stop egressd as soon as PostgreSQL has decided the first charge, before
// the caller can do another query or observe request cancellation.
type chargeBarrier struct {
	decided chan struct{}
	resume  chan struct{}
}

func (b *chargeBarrier) TraceQueryStart(ctx context.Context, _ *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	if strings.HasPrefix(q.SQL, "-- name: ChargeCaptureTraffic ") {
		return context.WithValue(ctx, b, true)
	}
	return ctx
}

func (b *chargeBarrier) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) {
	if ctx.Value(b) != nil {
		close(b.decided)
		<-b.resume
	}
}

func TestEgressdLimitRevokesBeforeReturning(t *testing.T) {
	db, c := database(t)
	c.HTTPSOnly = false
	c.Crawler.SizeLimitBytes = 1
	c.Crawler.NetworkRatio = 1
	a := gatewayAttempt(t, db)
	barrier := &chargeBarrier{make(chan struct{}), make(chan struct{})}
	cfg := db.Shared.Config()
	cfg.ConnConfig.Tracer = barrier
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, "over budget")
	}))
	defer origin.Close()
	g := &egress.Gateway{
		Config: c, DB: &store.Store{Shared: pool}, Instance: "test",
		Fixtures: map[string]string{"test-target:80": origin.Listener.Addr().String()},
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.ServeHTTP(w, r.WithContext(ctx))
	}))
	defer proxy.Close()
	defer close(barrier.resume)
	u, _ := url.Parse(proxy.URL)
	u.User = url.UserPassword(a.Token, "")
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(u)}, Timeout: 5 * time.Second}
	defer client.CloseIdleConnections()
	resp, err := client.Get("http://test-target/asset")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	select {
	case <-barrier.decided:
	case <-time.After(5 * time.Second):
		t.Fatal("proxy did not charge the response")
	}
	cancel()

	// A worker can already have passed authorization before the refusal.
	// Exercise its final database write directly on another connection.
	n, err := sharedstate.New(db.Shared).SubmitCaptureResult(t.Context(), sharedstate.SubmitCaptureResultParams{
		AttemptID: a.AttemptID, Result: []byte("late result"),
	})
	if err != nil || n != 0 {
		t.Fatalf("worker saved %d results after a refused charge: %v", n, err)
	}
	saved, err := db.AttemptWithResult(t.Context(), a.JobID)
	if err != nil {
		t.Fatal(err)
	}
	var result capture.Result
	if err := json.Unmarshal(saved.Result, &result); err != nil {
		t.Fatal(err)
	}
	if !saved.Revoked || saved.Downloaded != 0 || result.ErrorCode != "network_limit" {
		t.Fatalf("revoked=%t bytes=%d result=%q", saved.Revoked, saved.Downloaded, result.ErrorCode)
	}
}

type countingProxyConn struct {
	net.Conn
	received *atomic.Int64
}

func (c countingProxyConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.received.Add(int64(n))
	return n, err
}

func TestEgressdTrafficLimitAndInstanceID(t *testing.T) {
	t.Run("HTTP1", func(t *testing.T) { testTrafficLimitAndInstanceID(t, false) })
	t.Run("HTTP2", func(t *testing.T) { testTrafficLimitAndInstanceID(t, true) })
}

func testTrafficLimitAndInstanceID(t *testing.T, http2 bool) {
	db, c := database(t)
	const limit = 2 << 20
	c.Crawler.SizeLimitBytes = limit
	c.Crawler.NetworkRatio = 1
	ca, roots := gatewayCertificate(t)
	up := httptest.NewUnstartedServer(
		http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				if (r.ProtoMajor == 2) != http2 {
					t.Errorf("unexpected upstream protocol: %s", r.Proto)
				}
				_, _ = io.WriteString(w, strings.Repeat("a", limit+1))
			},
		),
	)
	up.EnableHTTP2 = http2
	up.TLS = &tls.Config{Certificates: []tls.Certificate{ca}}
	up.StartTLS()
	defer up.Close()

	g := &egress.Gateway{
		Config:   c,
		DB:       db,
		CA:       ca,
		Roots:    roots,
		Instance: "first",
		Fixtures: map[string]string{"test-target:443": up.Listener.Addr().String()},
	}
	server := httptest.NewServer(g)
	defer server.Close()

	a := gatewayAttempt(t, db)
	u, _ := url.Parse(server.URL)
	u.User = url.UserPassword(a.Token, "")
	var received atomic.Int64
	tr := &http.Transport{
		Proxy:           http.ProxyURL(u),
		TLSClientConfig: &tls.Config{RootCAs: roots},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := new(net.Dialer).DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			return countingProxyConn{conn, &received}, nil
		},
	}
	defer tr.CloseIdleConnections()

	client := &http.Client{
		Transport: tr,
		Timeout:   10 * time.Second,
	}
	resp, err := client.Get("https://test-target/large")
	if err != nil {
		t.Fatal(err)
	}

	b, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err == nil || len(b) > limit {
		t.Fatalf("budget not enforced: %d, %v", len(b), err)
	}

	a, err = db.Attempt(t.Context(), a.JobID)
	if err != nil {
		t.Fatal(err)
	}

	// Only the plaintext CONNECT reply precedes accounting. Count the
	// handshake, TLS framing, HTTP headers and body up to the refused write.
	const connected = "HTTP/1.1 200 Connection Established\r\n\r\n"
	wire := received.Load() - int64(len(connected))
	if wire != a.Downloaded || wire > limit || wire*100 < limit*99 || !a.Revoked {
		t.Fatalf("received %d TLS bytes, charged %d, revoked %t", wire, a.Downloaded, a.Revoked)
	}

	l, err := link.Parse(a.Link)
	if err != nil {
		t.Fatal(err)
	}

	runner := remote.Runner{Config: c, DB: db}
	_, err = runner.Capture(capture.WithJob(t.Context(), a.JobID), l)
	code, message := capture.PublicFailure(err)
	if err == nil || code != "network_limit" || message != "capture exceeded network traffic limit" {
		t.Fatalf("traffic failure lost its reason: %q, %q, %v", code, message, err)
	}

	// A process restart cannot reset the accounting of a previously bound attempt.
	bAttempt := gatewayAttempt(t, db)
	_, err = db.Shared.Exec(
		t.Context(),
		"update capture_attempt set gateway_id='old-process' where job_id=$1",
		bAttempt.JobID,
	)
	if err != nil {
		t.Fatal(err)
	}

	u.User = url.UserPassword(bAttempt.Token, "")

	if resp, err = client.Get("https://test-target/large"); err == nil {
		resp.Body.Close()
		t.Fatal("restarted egressd accepted a token bound to the previous instance")
	}
}

func TestGatewayAllowlistAndHTTPSOnly(t *testing.T) {
	db, c := database(t)
	c.AllowlistOnly = true
	c.HTTPSOnly = true
	ca, roots := gatewayCertificate(t)
	var hits atomic.Int64
	upstream := httptest.NewUnstartedServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			_, _ = io.WriteString(w, r.URL.Path)
		}),
	)
	upstream.TLS = &tls.Config{Certificates: []tls.Certificate{ca}}
	upstream.StartTLS()
	defer upstream.Close()

	allowed, _ := link.Parse("test-target/allowed")

	if err := db.AddPrefix(t.Context(), allowed, true); err != nil {
		t.Fatal(err)
	}

	g := &egress.Gateway{
		Config:   c,
		DB:       db,
		CA:       ca,
		Roots:    roots,
		Instance: "test",
		Fixtures: map[string]string{
			"test-target:443": upstream.Listener.Addr().String(),
			"test-target:80":  upstream.Listener.Addr().String(),
		},
	}
	server := httptest.NewServer(g)
	defer server.Close()

	a := gatewayAttempt(t, db)
	u, _ := url.Parse(server.URL)
	u.User = url.UserPassword(a.Token, "")
	tr := &http.Transport{
		Proxy:           http.ProxyURL(u),
		TLSClientConfig: &tls.Config{RootCAs: roots},
	}
	defer tr.CloseIdleConnections()

	client := &http.Client{
		Transport: tr,
		Timeout:   5 * time.Second,
	}

	for _, tc := range []struct {
		url    string
		status int
	}{
		{
			"http://test-target/allowed",
			403,
		},
		{
			"https://test-target/outside",
			403,
		},
		{
			"https://test-target/allowed/../outside",
			403,
		},
		{
			"https://test-target/outside/../allowed",
			200,
		},
	} {
		resp, err := client.Get(tc.url)
		if err != nil {
			t.Fatal(err)
		}

		_, err = io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != tc.status {
			t.Fatalf("%s: %d %v", tc.url, resp.StatusCode, err)
		}
	}

	if hits.Load() != 1 {
		t.Fatalf("policy bypass: %d upstream requests", hits.Load())
	}
}
