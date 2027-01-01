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
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/seriouscoder43/webshot/internal/capture"
	"github.com/seriouscoder43/webshot/internal/config"
	"github.com/seriouscoder43/webshot/internal/link"
	"github.com/seriouscoder43/webshot/internal/store"
	"github.com/seriouscoder43/webshot/internal/store/sharedstate"
	"golang.org/x/net/http/httpguts"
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
	https       map[tunnelKey]*tunnelPool
}

type tunnelKey struct {
	attempt uuid.UUID
	host    string
}

type tunnelPool struct {
	transport *http.Transport
	cancel    context.CancelFunc
	tunnels   int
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

// The same failure payload is passed to every charge. Serialize it once.
var networkLimitResult = sync.OnceValues(func() ([]byte, error) {
	code, message := capture.PublicFailure(&capture.Failure{Code: "network_limit"})
	return json.Marshal(capture.Result{ErrorCode: code, Error: message})
})

// A single update either charges the bytes or revokes the attempt and
// stores the failure. Stale or unauthorized attempts match no row.
func (g *Gateway) charge(ctx context.Context, a attempt, n int) error {
	result, err := networkLimitResult()
	if err != nil {
		return err
	}
	revoked, err := sharedstate.New(g.DB.Shared).ChargeCaptureTraffic(ctx, sharedstate.ChargeCaptureTrafficParams{
		AttemptID:    a.id,
		GatewayID:    g.Instance,
		Bytes:        int64(n),
		TrafficLimit: g.Config.Crawler.SizeLimitBytes * g.Config.Crawler.NetworkRatio,
		LimitResult:  result,
	})
	if err != nil {
		return err
	}
	if revoked {
		return &capture.Failure{Code: "network_limit"}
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
		g.connect(ctx, w, r, a)
		return
	}

	if !r.URL.IsAbs() || r.URL.Scheme != "http" {
		http.Error(w, "invalid proxy request", 400)
		return
	}

	rc := http.NewResponseController(w)
	var upload *uploadBody
	if r.Body != nil && r.Body != http.NoBody {
		// The transport may still be sending the upload when the origin
		// flushes its headers. Leave the body to that single reader.
		if err := rc.EnableFullDuplex(); err != nil {
			http.Error(w, "full duplex unavailable", http.StatusInternalServerError)
			return
		}
		upload = newUpload(r.Body, func() { _ = rc.SetReadDeadline(time.Now()) })
		defer upload.Close()
	}

	// A revoked attempt may be waiting for either side of the client
	// socket, even for a GET with no request body.
	interrupt := sync.OnceFunc(func() {
		now := time.Now()
		_ = rc.SetWriteDeadline(now)
		_ = rc.SetReadDeadline(now)
	})
	stopIO := context.AfterFunc(ctx, interrupt)
	defer func() {
		// A ResponseController must not outlive the handler.
		if !stopIO() {
			interrupt()
		}
	}()

	resp, err := g.forward(ctx, r, a, g.plainTransport(a), upload, w)
	// An early final response does not imply the request body was consumed.
	if upload != nil && !upload.eof.Load() {
		w.Header().Set("Connection", "close")
	}
	if err != nil {
		if ctx.Err() != nil {
			panic(http.ErrAbortHandler)
		}
		http.Error(w, "fetch blocked", 403)
		return
	}

	defer resp.Body.Close()

	body := &chargedBody{ReadCloser: resp.Body, g: g, a: a, ctx: ctx}
	if err := writePlainResponse(w, resp, body); err != nil {
		// A normal return would finish the chunked message successfully.
		panic(http.ErrAbortHandler)
	}
}

// Detach the pool's close callback when the transport retires a connection.
type upstreamConn struct {
	net.Conn
	stop   func() bool
	life   context.Context
	cancel context.CancelFunc
}

func (c *upstreamConn) Close() error {
	c.stop()
	c.cancel()
	return c.Conn.Close()
}

func (g *Gateway) newTransport(pool context.Context) *http.Transport {
	return &http.Transport{
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			// net/http detaches dials from request cancellation for reuse.
			if err := pool.Err(); err != nil {
				return nil, err
			}
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			stop := context.AfterFunc(pool, cancel)
			defer stop()
			conn, err := g.dial(ctx, network, address)
			if err != nil {
				return nil, err
			}

			// HTTP/2 sets and clears write deadlines as it makes progress.
			// Close the socket independently, even during a blocked write.
			life, retire := context.WithCancel(pool)
			return &upstreamConn{
				Conn:   conn,
				stop:   context.AfterFunc(life, func() { conn.Close() }),
				life:   life,
				cancel: retire,
			}, nil
		},
		DisableCompression: true,
		IdleConnTimeout:    10 * time.Second,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    g.Roots,
		},
		TLSHandshakeTimeout:    5 * time.Second,
		ExpectContinueTimeout:  time.Second,
		ResponseHeaderTimeout:  10 * time.Second,
		MaxResponseHeaderBytes: 65536,
	}
}

// Chromium sends one request at a time in each tunnel. Share a transport
// across simultaneous tunnels so they can use separate HTTP/2 streams on
// one upstream connection. CONNECT only accepts port 443.
func (g *Gateway) httpsTransport(a attempt, host string) (*http.Transport, func()) {
	key := tunnelKey{a.id, strings.ToLower(host)}
	g.mu.Lock()
	if g.https == nil {
		g.https = make(map[tunnelKey]*tunnelPool)
	}
	p := g.https[key]
	if p == nil {
		ctx, cancel := context.WithDeadline(context.Background(), a.deadline)
		t := g.newTransport(ctx)
		t.ForceAttemptHTTP2 = true
		t.HTTP2 = &http.HTTP2Config{
			WriteByteTimeout:          5 * time.Second,
			MaxReadFrameSize:          64 << 10,
			MaxDecoderHeaderTableSize: 4096,
			// Bound response data buffered before Chromium's TLS writes
			// are charged, including concurrent streams on one connection.
			MaxReceiveBufferPerStream:     64 << 10,
			MaxReceiveBufferPerConnection: 1 << 20,
		}
		t.DialTLSContext = originTLSDialer(t)
		p = &tunnelPool{transport: t, cancel: cancel}
		g.https[key] = p
	}
	p.tunnels++
	g.mu.Unlock()

	return p.transport, func() {
		g.mu.Lock()
		p.tunnels--
		last := p.tunnels == 0
		if last {
			delete(g.https, key)
		}
		g.mu.Unlock()
		if last {
			p.cancel()
			p.transport.CloseIdleConnections()
		}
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
	ctx, cancel := context.WithCancel(context.Background())
	t := g.newTransport(ctx)
	t.MaxIdleConns = 8
	g.plain[id] = t
	time.AfterFunc(time.Until(a.deadline), func() {
		cancel()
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
	upload *uploadBody,
	client io.Writer,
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
	u.Host = u.URL.Host
	stripHopHeaders(u.Header)
	if u.URL.Scheme == "https" {
		// Connection: close ends only the requesting Chromium tunnel.
		u.Close = false
	}

	// Preserve NoBody so the transport can retry a bodyless request if an
	// idle upstream connection closes just as it is reused.
	if upload != nil {
		u.Body = upload
		if r.ProtoAtLeast(1, 1) && httpguts.HeaderValuesContainsToken(r.Header.Values("Expect"), "100-continue") {
			upload.continueTo = client
		}
		if len(r.TransferEncoding) != 0 || r.Trailer != nil {
			// ReadRequest fills the original trailer map at EOF.
			u.Body = withTrailers(upload, &r.Trailer, r.Header)
			u.Trailer = r.Trailer
		}
		u.Body = &chargedBody{ReadCloser: u.Body, g: g, a: a, ctx: ctx}
	}

	resp, err := roundTrip(t, u, upload, client)
	if err != nil {
		return nil, upstreamError{err}
	}

	if resp.StatusCode == http.StatusSwitchingProtocols {
		resp.Body.Close()
		return nil, errors.New("protocol upgrade denied")
	}

	if err := validateResponse(resp); err != nil {
		resp.Body.Close()
		return nil, upstreamError{err}
	}

	if resp.Trailer != nil || len(resp.TransferEncoding) != 0 || (resp.ProtoMajor == 2 && resp.Body != http.NoBody) {
		resp.Body = withTrailers(resp.Body, &resp.Trailer, resp.Header)
	}
	stripHopHeaders(resp.Header)

	return resp, nil
}

func stripConnectionFields(h http.Header, fields []string) {
	for _, field := range fields {
		for k := range strings.SplitSeq(field, ",") {
			h.Del(strings.TrimSpace(k))
		}
	}
}

func stripHopHeaders(h http.Header) {
	stripConnectionFields(h, h.Values("Connection"))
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

// Filter both the initial declaration and the values populated by the
// final read, including any fields omitted from the declaration.
type trailerBody struct {
	io.ReadCloser
	trailer    http.Header
	connection []string
}

func withTrailers(body io.ReadCloser, trailer *http.Header, header http.Header) *trailerBody {
	if *trailer == nil {
		*trailer = make(http.Header)
	}
	b := &trailerBody{body, *trailer, header.Values("Connection")}
	b.filter()
	return b
}

func (b *trailerBody) filter() {
	stripConnectionFields(b.trailer, b.connection)
	for k := range b.trailer {
		if !httpguts.ValidTrailerHeader(k) || k == "Upgrade" {
			delete(b.trailer, k)
		}
	}
}

func (b *trailerBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF {
		b.filter()
	}
	return n, err
}

// chargedBody counts request bodies and plain HTTP response bodies in
// chunks of up to 32 KiB. bufferedConn counts TLS writes for CONNECT.
type chargedBody struct {
	io.ReadCloser
	g   *Gateway
	a   attempt
	ctx context.Context
}

func (b *chargedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p[:min(len(p), 32768)])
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

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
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

	t, release := g.httpsTransport(a, host)
	defer release()

	reader := bufio.NewReaderSize(tlsConn, maxTunnelHeader+1)
	writer := bufio.NewWriterSize(tlsConn, 32<<10)

	for {
		// Limit request headers independently of attacker-controlled content length.
		inner, err := readRequest(reader)
		if err != nil {
			if !errors.Is(err, io.EOF) {
				_, _ = io.WriteString(tlsConn, "HTTP/1.1 400 Bad Request\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
			}
			return
		}

		// Keep every request on the authority established by CONNECT and SNI.
		if inner.URL.IsAbs() || inner.Method == "CONNECT" ||
			!strings.EqualFold(strings.TrimSuffix(inner.Host, ":443"), host) {
			return
		}

		inner.URL.Scheme = "https"
		inner.URL.Host = host
		idle := make(chan struct{})
		watch := func() { go watchDisconnect(reader, cancel, idle) }
		var upload *uploadBody
		if inner.Body != http.NoBody {
			if len(inner.TransferEncoding) != 0 {
				announceBufferedTrailers(reader, inner)
			}
			upload = newUpload(inner.Body, func() { _ = conn.SetReadDeadline(time.Now()) })
			upload.onEOF = watch
		} else {
			watch()
		}
		resp, err := g.forward(ctx, inner, a, t, upload, writer)
		if err != nil {
			if _, ok := errors.AsType[upstreamError](err); ok {
				return
			}

			// Do not drain a denied upload. The client may be waiting for 100.
			_, _ = io.WriteString(
				tlsConn,
				"HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\nConnection: close\r\n\r\n",
			)

			return
		}

		resp.Close = inner.Close || (upload != nil && !upload.eof.Load())
		err = writeResponse(writer, resp)
		if err != nil || resp.Close {
			return
		}

		// Interrupt the peek and reclaim the reader before parsing the
		// next request. Any pipelined bytes remain in its buffer.
		if conn.SetReadDeadline(time.Now()) != nil {
			return
		}
		<-idle
		if ctx.Err() != nil || conn.SetReadDeadline(a.deadline) != nil {
			return
		}
	}
}

// After hijacking, watch for EOF once the current body has been read.
// Peek keeps reading through pipelined requests until the response is
// sent. Close a tunnel that queues more than one header buffer.
func watchDisconnect(reader *bufio.Reader, cancel context.CancelFunc, done chan<- struct{}) {
	defer close(done)
	if _, err := reader.Peek(reader.Size()); !errors.Is(err, os.ErrDeadlineExceeded) {
		cancel()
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
	if c.r.Buffered() != 0 {
		return c.r.Read(p)
	}
	// Once the CONNECT read-ahead is gone, read the hijacked socket
	// directly. The server reader cancels the request on any timeout,
	// including the one used to stop a disconnect check.
	return c.Conn.Read(p)
}

const maxTunnelHeader = 64 << 10

// Bound the next request header before parsing it, retaining the same buffer for
// its body and subsequent requests. This also preserves pipelined TLS bytes.
func readRequest(r *bufio.Reader) (*http.Request, error) {
	scanned := 0
	for {
		buffered, err := r.Peek(r.Buffered())
		if err != nil {
			return nil, err
		}

		if i := bytes.Index(buffered[scanned:], []byte("\r\n\r\n")); i >= 0 {
			end := scanned + i
			if end+4 > maxTunnelHeader {
				return nil, errors.New("proxy headers too large")
			}
			if !validTunnelHeader(buffered[:end+2]) {
				return nil, errors.New("invalid proxy headers")
			}
			return http.ReadRequest(r)
		}

		if len(buffered) >= maxTunnelHeader {
			return nil, errors.New("proxy headers too large")
		}

		// The terminator can straddle two reads.
		scanned = max(0, len(buffered)-3)
		if _, err := r.Peek(len(buffered) + 1); err != nil {
			return nil, err
		}
	}
}

// ReadRequest accepts spaces in field names and drops Content-Length
// when decoding chunked bodies. Check the original lines first.
func validTunnelHeader(head []byte) bool {
	requestLine, fields, _ := bytes.Cut(head, []byte("\n"))
	if !bytes.HasSuffix(requestLine, []byte("\r")) {
		return false
	}
	var length, transfer bool
	for line := range bytes.Lines(fields) {
		name, _, ok := bytes.Cut(line, []byte(":"))
		if !ok || !bytes.HasSuffix(line, []byte("\r\n")) || !httpguts.ValidHeaderFieldName(string(name)) {
			return false
		}
		length = length || bytes.EqualFold(name, []byte("Content-Length"))
		transfer = transfer || bytes.EqualFold(name, []byte("Transfer-Encoding"))
	}
	return !length || !transfer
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
