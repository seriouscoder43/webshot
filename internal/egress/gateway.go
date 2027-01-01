// Package egress implements the HTTP and HTTPS proxy in egressd.
package egress

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/seriouscoder43/webshot/internal/capture"
	"github.com/seriouscoder43/webshot/internal/config"
	"github.com/seriouscoder43/webshot/internal/link"
	"github.com/seriouscoder43/webshot/internal/store"
	"github.com/seriouscoder43/webshot/internal/store/sharedstate"
)

// Gateway authorizes each capture against the shared attempt record and
// enforces destination policy on both HTTP and inspected HTTPS requests.
type Gateway struct {
	Config   config.Config
	DB       *store.Store
	CA       tls.Certificate
	LoadCA   func() (tls.Certificate, error)
	Instance string
	Roots    *x509.CertPool
	// Fixtures are explicit deployment configuration, never inferred from hostnames.
	Fixtures    map[string]string
	mu          sync.Mutex
	connections map[uuid.UUID]int
	plain       map[uuid.UUID]*http.Transport
}

type attempt struct {
	id       uuid.UUID
	deadline time.Time
	token    string
}

func (g *Gateway) authorize(
	ctx context.Context,
	r *http.Request,
) (attempt, error) {
	a := attempt{}
	encoded, ok := strings.CutPrefix(r.Header.Get("Proxy-Authorization"), "Basic ")
	b, err := base64.StdEncoding.DecodeString(encoded)
	if !ok || err != nil {
		return a, errors.New("proxy authentication required")
	}

	token, _, ok := strings.Cut(string(b), ":")
	if !ok || len(token) != 64 {
		return a, errors.New("invalid attempt token for proxy authentication")
	}

	// The first proxy request binds the token to this egressd instance ID.
	// A restarted egressd has a new ID and rejects tokens bound to the old one.
	row, err := sharedstate.New(g.DB.Shared).BindCaptureGateway(ctx, sharedstate.BindCaptureGatewayParams{
		Token:     token,
		GatewayID: g.Instance,
	})
	return attempt{token: token, id: row.AttemptID, deadline: row.Deadline}, err
}

func (g *Gateway) alive(ctx context.Context, a attempt) error {
	ok, err := sharedstate.New(g.DB.Shared).CheckCaptureGateway(ctx, sharedstate.CheckCaptureGatewayParams{
		AttemptID: a.id,
		GatewayID: g.Instance,
	})
	if err != nil {
		return err
	}

	if !ok {
		return errors.New("capture expired")
	}

	return nil
}

// charge counts traffic before forwarding it. One conditional update checks
// authorization and the traffic limit across all concurrent connections.
func (g *Gateway) charge(ctx context.Context, a attempt, n int) error {
	q := sharedstate.New(g.DB.Shared)
	charged, err := q.ChargeCaptureTraffic(ctx, sharedstate.ChargeCaptureTrafficParams{
		AttemptID:    a.id,
		GatewayID:    g.Instance,
		Bytes:        int64(n),
		TrafficLimit: g.Config.Crawler.SizeLimitBytes * g.Config.Crawler.NetworkRatio,
	})
	if err != nil {
		return err
	}

	if charged != 1 {
		// The attempt may have expired. Report a traffic limit failure only
		// if the token is still valid.
		if err := g.alive(ctx, a); err != nil {
			return err
		}

		failure := &capture.Failure{Code: "network_limit"}
		code, message := capture.PublicFailure(failure)
		result, err := json.Marshal(capture.Result{ErrorCode: code, Error: message})
		if err != nil {
			return err
		}

		// Use the same update as webshotd so the traffic limit failure and
		// token revocation commit together.
		_, err = q.SubmitCaptureResult(ctx, sharedstate.SubmitCaptureResultParams{
			AttemptID: a.id,
			Result:    result,
		})
		return errors.Join(failure, err)
	}

	return nil
}

// destination uses the same canonical URL for policy and transport.
func (g *Gateway) destination(ctx context.Context, u *url.URL) (*url.URL, error) {
	raw := u.String()
	if len(raw) > g.Config.URLBytesMax {
		return nil, errors.New("unsupported proxy request")
	}

	canonical, err := link.ParseRequest(raw)
	if err != nil {
		return nil, err
	}

	if g.Config.HTTPSOnly && canonical.Scheme != "https" {
		return nil, errors.New("HTTPS required")
	}

	href := canonical.Href()
	normalized, err := url.Parse(href)
	if err != nil {
		return nil, err
	}

	reason, err := g.DB.Policy(ctx, canonical.Link, g.Config.AllowlistOnly)
	if err != nil {
		return nil, err
	}

	if reason != "" {
		return nil, errors.New(reason)
	}

	return normalized, nil
}

func (g *Gateway) dial(
	ctx context.Context,
	network, address string,
) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}

	if port != "80" && port != "443" {
		return nil, errors.New("destination port denied")
	}

	if target, ok := g.Fixtures[address]; ok {
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(
			ctx,
			"tcp",
			target,
		)
	}

	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}

	// Dial the validated address directly to avoid a second hostname lookup.
	// The transport still uses the request hostname for upstream TLS.
	for _, ip := range ips {
		if !publicIP(ip) {
			continue
		}

		c, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(
			ctx,
			"tcp",
			net.JoinHostPort(ip.String(), port),
		)
		if err == nil {
			return c, nil
		}
	}

	return nil, errors.New("no reachable public address")
}

func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx, stop := context.WithTimeout(r.Context(), 5*time.Second)
	a, err := g.authorize(ctx, r)
	stop()
	if err != nil {
		w.Header().Set("Proxy-Authenticate", `Basic realm="capture"`)
		http.Error(w, "proxy authentication required", 407)

		return
	}

	g.mu.Lock()

	if g.connections == nil {
		g.connections = map[uuid.UUID]int{}
	}

	n := g.connections[a.id]
	if n < 32 {
		g.connections[a.id]++
	}

	g.mu.Unlock()

	if n >= 32 {
		http.Error(w, "connection limit", 429)
		return
	}

	defer func() {
		g.mu.Lock()
		g.connections[a.id]--

		if g.connections[a.id] == 0 {
			delete(g.connections, a.id)
		}

		g.mu.Unlock()
	}()

	ctx, cancel := context.WithDeadline(r.Context(), a.deadline)
	defer cancel()

	// Recheck authorization during long transfers and cancel on revocation or
	// lookup failure. CONNECT also closes its hijacked socket on cancellation.
	done := make(chan struct{})
	go func() {
		defer close(done)

		t := time.NewTicker(200 * time.Millisecond)
		defer t.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				check, stop := context.WithTimeout(ctx, time.Second)
				err := g.alive(check, a)
				stop()
				if err != nil {
					cancel()
					return
				}
			}
		}
	}()
	defer func() {
		cancel()
		<-done
	}()

	if r.Method == "CONNECT" {
		// A CONNECT tunnel serves sequential requests for one authorized origin.
		// Its idle upstream connection belongs to this tunnel alone.
		transport := g.newTransport()
		defer transport.CloseIdleConnections()
		g.connect(ctx, w, r, a, transport)
		return
	}

	if !r.URL.IsAbs() || r.URL.Scheme != "http" {
		http.Error(w, "invalid proxy request", 400)
		return
	}

	resp, err := g.forward(ctx, r, a, g.plainTransport(a))
	if err != nil {
		http.Error(w, "fetch blocked", 403)
		return
	}

	defer resp.Body.Close()

	maps.Copy(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, &chargedReader{
		Reader: resp.Body,
		g:      g,
		a:      a,
		ctx:    ctx,
	})
}

func (g *Gateway) newTransport() *http.Transport {
	return &http.Transport{
		Proxy:              nil,
		DialContext:        g.dial,
		DisableCompression: true,
		IdleConnTimeout:    10 * time.Second,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    g.Roots,
		},
		TLSHandshakeTimeout:    5 * time.Second,
		ResponseHeaderTimeout:  10 * time.Second,
		MaxResponseHeaderBytes: 65536,
		ForceAttemptHTTP2:      false,
	}
}

// Each plain HTTP request enters ServeHTTP separately. Pool connections
// per attempt across those calls, with a bound across all destinations.
func (g *Gateway) plainTransport(a attempt) *http.Transport {
	g.mu.Lock()
	defer g.mu.Unlock()

	id := a.id
	if t := g.plain[id]; t != nil {
		return t
	}
	if g.plain == nil {
		g.plain = make(map[uuid.UUID]*http.Transport)
	}
	t := g.newTransport()
	t.MaxIdleConns = 8
	g.plain[id] = t
	time.AfterFunc(time.Until(a.deadline), func() {
		g.mu.Lock()
		delete(g.plain, id)
		g.mu.Unlock()
		t.CloseIdleConnections()
	})
	return t
}

type upstreamError struct {
	error
}

func (g *Gateway) forward(
	ctx context.Context,
	r *http.Request,
	a attempt,
	t *http.Transport,
) (*http.Response, error) {
	if err := g.alive(ctx, a); err != nil {
		return nil, err
	}

	if r.Method == "CONNECT" || r.Header.Get("Upgrade") != "" || r.URL.User != nil {
		return nil, errors.New("unsupported proxy request")
	}

	normalized, err := g.destination(ctx, r.URL)
	if err != nil {
		return nil, err
	}

	u := r.Clone(ctx)
	u.URL = normalized
	u.RequestURI = ""
	u.Header = r.Header.Clone()
	u.Host = u.URL.Host
	stripHopHeaders(u.Header)

	// Preserve NoBody so the transport can retry a bodyless request if an
	// idle upstream connection closes just as it is reused.
	if u.Body != nil && u.Body != http.NoBody {
		u.Body = io.NopCloser(&chargedReader{
			Reader: u.Body,
			g:      g,
			a:      a,
			ctx:    ctx,
		})
	}

	resp, err := t.RoundTrip(u)
	if err != nil {
		return nil, upstreamError{err}
	}

	if resp.StatusCode == http.StatusSwitchingProtocols {
		resp.Body.Close()
		return nil, errors.New("protocol upgrade denied")
	}

	stripHopHeaders(resp.Header)

	return resp, nil
}

func stripHopHeaders(h http.Header) {
	for k := range strings.SplitSeq(h.Get("Connection"), ",") {
		h.Del(strings.TrimSpace(k))
	}

	for _, k := range []string{
		"Connection",
		"Proxy-Connection",
		"Proxy-Authorization",
		"Proxy-Authenticate",
		"Keep-Alive",
		"TE",
		"Trailer",
		"Transfer-Encoding",
		"Upgrade",
	} {
		h.Del(k)
	}
}

// chargedReader counts request bodies and plain HTTP response bodies in
// chunks of up to 32 KiB. bufferedConn counts TLS writes for CONNECT.
type chargedReader struct {
	io.Reader
	g   *Gateway
	a   attempt
	ctx context.Context
}

func (b *chargedReader) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p[:min(len(p), 32768)])
	if n > 0 {
		if e := b.g.charge(b.ctx, b.a, n); e != nil {
			return 0, e
		}
	}

	return n, err
}

func (g *Gateway) certificate(host string) (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}

	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return tls.Certificate{}, err
	}

	ca := g.CA

	if g.LoadCA != nil {
		ca, err = g.LoadCA()
		if err != nil {
			return tls.Certificate{}, err
		}
	}

	parent, err := x509.ParseCertificate(ca.Certificate[0])
	if err != nil {
		return tls.Certificate{}, err
	}

	if !parent.IsCA {
		return tls.Certificate{}, errors.New("egress signing certificate is not a CA")
	}

	leaf := &x509.Certificate{
		SerialNumber: serial,
		DNSNames:     []string{host},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(
		rand.Reader,
		leaf,
		parent,
		&key.PublicKey,
		ca.PrivateKey,
	)

	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  key,
	}, err
}

// connect terminates TLS from Chromium so egressd can check each HTTPS request URL.
// The upstream transport establishes and verifies its own TLS connection.
func (g *Gateway) connect(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	a attempt,
	t *http.Transport,
) {
	host, port, err := net.SplitHostPort(r.Host)
	if err != nil || port != "443" || host == "" {
		http.Error(w, "CONNECT authority denied", 403)
		return
	}

	if _, err := netip.ParseAddr(host); err == nil {
		http.Error(w, "literal IP denied", 403)
		return
	}

	if strings.ContainsAny(host, "/@?#%\\") || len(host) > 253 {
		http.Error(w, "invalid authority", 400)
		return
	}

	cert, err := g.certificate(host)
	if err != nil {
		http.Error(w, "TLS unavailable", 503)
		return
	}

	conn, rw, err := w.(http.Hijacker).Hijack()
	if err != nil {
		return
	}

	defer conn.Close()

	closeOnCancel := context.AfterFunc(ctx, func() {
		conn.Close()
	})
	defer closeOnCancel()

	_ = conn.SetDeadline(a.deadline)

	if _, err = rw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}

	if rw.Flush() != nil {
		return
	}

	// Buffered TLS bytes must not be discarded after CONNECT parsing.
	wrapped := &bufferedConn{
		Conn: conn,
		r:    rw.Reader,
		g:    g,
		a:    a,
		ctx:  ctx,
	}
	tlsConn := tls.Server(
		wrapped,
		&tls.Config{
			Certificates: []tls.Certificate{cert},
			MinVersion:   tls.VersionTLS12,
			NextProtos:   []string{"http/1.1"},
			GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
				if !strings.EqualFold(h.ServerName, host) {
					return nil, errors.New("SNI does not match CONNECT")
				}

				return nil, nil
			},
		},
	)

	if err = tlsConn.HandshakeContext(ctx); err != nil {
		return
	}

	reader := bufio.NewReaderSize(tlsConn, 65536)
	writer := bufio.NewWriterSize(tlsConn, 32<<10)

	for {
		// Limit request headers independently of attacker-controlled content length.
		inner, err := readRequest(reader)
		if err != nil {
			return
		}

		// Keep every request on the authority established by CONNECT and SNI.
		if inner.URL.IsAbs() || inner.Method == "CONNECT" || (inner.Host != host && inner.Host != net.JoinHostPort(host, "443")) {
			inner.Body.Close()
			return
		}

		inner.URL.Scheme = "https"
		inner.URL.Host = net.JoinHostPort(host, "443")
		resp, err := g.forward(ctx, inner, a, t)
		if err != nil {
			inner.Body.Close()

			if _, ok := errors.AsType[upstreamError](err); ok {
				return
			}

			_, _ = io.WriteString(
				tlsConn,
				"HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\nConnection: close\r\n\r\n",
			)

			return
		}

		resp.Close = inner.Close
		err = writeResponse(writer, resp)
		resp.Body.Close()
		inner.Body.Close()
		if err != nil || inner.Close {
			return
		}
	}
}

// bufferedConn preserves bytes read ahead by the HTTP server and charges TLS
// writes, including encrypted framing, before they reach Chromium.
type bufferedConn struct {
	net.Conn
	r   *bufio.Reader
	g   *Gateway
	a   attempt
	ctx context.Context
}

func (c *bufferedConn) Write(p []byte) (int, error) {
	if err := c.g.charge(c.ctx, c.a, len(p)); err != nil {
		return 0, err
	}

	return c.Conn.Write(p)
}

func (c *bufferedConn) Read(p []byte) (int, error) {
	return c.r.Read(p)
}

// Bound the next request header before parsing it, retaining the same buffer for
// its body and subsequent requests. This also preserves pipelined TLS bytes.
func readRequest(r *bufio.Reader) (*http.Request, error) {
	for {
		buffered, err := r.Peek(r.Buffered())
		if err != nil {
			return nil, err
		}

		if end := bytes.Index(buffered, []byte("\r\n\r\n")); end >= 0 {
			if end+4 > 65536 {
				return nil, errors.New("proxy headers too large")
			}

			return http.ReadRequest(r)
		}

		if len(buffered) >= 65536 {
			return nil, errors.New("proxy headers too large")
		}

		if _, err := r.Peek(len(buffered) + 1); err != nil {
			return nil, err
		}
	}
}

// ValidateFixture ensures fixture exceptions cannot become wildcard proxy routes.
func ValidateFixture(key, target string) error {
	u, err := url.Parse("https://" + key)
	if err != nil || (u.Hostname() != "test-target" && !strings.HasSuffix(u.Hostname(), ".test-target")) {
		return fmt.Errorf("invalid fixture origin")
	}

	_, _, err = net.SplitHostPort(target)

	return err
}
