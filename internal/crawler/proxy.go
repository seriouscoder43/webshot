package crawler

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/seriouscoder43/webshot/internal/config"
	"github.com/seriouscoder43/webshot/internal/link"
	"github.com/seriouscoder43/webshot/internal/service"
)

type Policy interface {
	Policy(
		context.Context,
		string,
		bool,
	) (string, error)
}

type proxy struct {
	config      config.Config
	policy      Policy
	runID       string
	ctx         context.Context
	cancel      context.CancelFunc
	server      *http.Server
	transport   *http.Transport
	down        atomic.Int64
	max         int64
	mu          sync.Mutex
	connections map[net.Conn]struct{}
	err         error
	done        chan struct{}
}

func startProxy(
	ctx context.Context,
	c config.Config,
	policy Policy,
	path, runID string,
) (*proxy, error) {
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancel(ctx)
	p := &proxy{
		config:      c,
		policy:      policy,
		runID:       runID,
		ctx:         ctx,
		cancel:      cancel,
		max:         (c.SizeLimitMiB << 20) * c.NetworkRatio,
		connections: map[net.Conn]struct{}{},
		done:        make(chan struct{}),
	}
	p.transport = &http.Transport{
		DialContext:            p.dial,
		DisableCompression:     true,
		ResponseHeaderTimeout:  time.Duration(c.CrawlTimeoutSec) * time.Second,
		MaxResponseHeaderBytes: 65536,
	}
	p.server = &http.Server{
		Handler:           p,
		ReadHeaderTimeout: 10 * time.Second,
		MaxHeaderBytes:    65536,
		BaseContext: func(net.Listener) context.Context {
			return ctx
		},
		ConnState: func(c net.Conn, s http.ConnState) {
			p.mu.Lock()
			defer p.mu.Unlock()

			switch s {
			case http.StateNew:
				p.connections[c] = struct{}{}
			case http.StateClosed:
				delete(p.connections, c)
			}
		},
	}
	go func() {
		defer close(p.done)
		_ = p.server.Serve(l)
	}()

	return p, nil
}

func (p *proxy) Close() {
	p.cancel()
	p.server.Close()
	p.transport.CloseIdleConnections()
	p.mu.Lock()

	for c := range p.connections {
		c.Close()
	}

	p.mu.Unlock()
	<-p.done
}

func (p *proxy) Error() error {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.err
}

func (p *proxy) fault(err error) {
	p.mu.Lock()
	if p.err == nil {
		p.err = err
	}

	p.mu.Unlock()
}

func (p *proxy) allowed(ctx context.Context, raw string) error {
	normalized := raw
	if suffix, ok := strings.CutPrefix(raw, "ws://"); ok {
		normalized = "http://" + suffix
	}

	if suffix, ok := strings.CutPrefix(raw, "wss://"); ok {
		normalized = "https://" + suffix
	}

	if p.config.HTTPSOnly && !strings.HasPrefix(normalized, "https://") {
		return errors.New("non-HTTPS fetch blocked")
	}

	l, err := link.Parse(normalized, p.config.URLBytesMax)
	if err != nil {
		return err
	}

	reason, err := p.policy.Policy(
		ctx,
		l.Prefix(),
		p.config.AllowlistOnly,
	)
	if err != nil {
		return err
	}

	if reason != "" {
		return errors.New(reason)
	}

	return nil
}

// publicIP preserves the capture egress policy without scanning a prefix table.
func publicIP(ip netip.Addr) bool {
	if !ip.IsValid() {
		return false
	}

	if ip.Is4() {
		b := ip.As4()

		switch b[0] {
		case 0, 10, 127:
			return false
		case 100:
			return b[1]&0xc0 != 0x40 // 100.64.0.0/10
		case 169:
			return b[1] != 254 // 169.254.0.0/16
		case 172:
			return b[1]&0xf0 != 16 // 172.16.0.0/12
		case 192:
			return b[1] != 168 // 192.168.0.0/16
		case 198:
			return b[1]&0xfe != 18 // 198.18.0.0/15
		}

		return b[0]&0xe0 != 0xe0 // 224.0.0.0/4 and 240.0.0.0/4
	}

	b := ip.As16()
	high := binary.BigEndian.Uint64(b[:8])
	low := binary.BigEndian.Uint64(b[8:])
	if high == 0 && (low <= 1 || low>>32 == 0xffff) {
		return false // Unspecified, loopback, and IPv4-mapped addresses.
	}

	return b[0]&0xfe != 0xfc && // fc00::/7
		!(b[0] == 0xfe && b[1]&0xc0 == 0x80) && // fe80::/10
		b[0] != 0xff // ff00::/8
}

func (p *proxy) dial(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}

	if p.config.LocalFixtureRewrite &&
		(host == "test-target" || host == "asset.test-target" ||
			host == "untrusted.test-target") {
		switch port {
		case "80", strconv.Itoa(p.config.FixtureHTTPPort):
			port = strconv.Itoa(p.config.FixtureHTTPPort)
		case "443", strconv.Itoa(p.config.FixtureHTTPSPort):
			port = strconv.Itoa(p.config.FixtureHTTPSPort)
			if host == "untrusted.test-target" {
				port = strconv.Itoa(p.config.FixtureUntrustedHTTPSPort)
			}
		default:
			return nil, fmt.Errorf("fixture port is not allowed: %s", port)
		}

		return (&net.Dialer{}).DialContext(
			ctx,
			"tcp",
			net.JoinHostPort("127.0.0.1", port),
		)
	}

	addresses, err := net.DefaultResolver.LookupNetIP(
		ctx,
		"ip",
		host,
	)
	if err != nil {
		return nil, err
	}

	var failures []error

	for _, ip := range addresses {
		if !publicIP(ip) {
			continue
		}

		c, err := (&net.Dialer{}).DialContext(
			ctx,
			"tcp",
			net.JoinHostPort(ip.String(), port),
		)
		if err == nil {
			return c, nil
		}

		failures = append(failures, err)
	}

	return nil, fmt.Errorf(
		"no reachable public address for %s: %w",
		host,
		errors.Join(failures...),
	)
}

type budgetWriter struct {
	p *proxy
	w io.Writer
}

func (w budgetWriter) Write(b []byte) (int, error) {
	if w.p.down.Add(int64(len(b))) > w.p.max {
		w.p.fault(service.ErrSizeLimit)
		w.p.cancel()

		return 0, service.ErrSizeLimit
	}

	return w.w.Write(b)
}

func (p *proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	auth, ok := strings.CutPrefix(r.Header.Get("Proxy-Authorization"), "Basic ")
	decoded, err := base64.StdEncoding.DecodeString(auth)
	user, _, hasColon := strings.Cut(string(decoded), ":")
	if !ok || err != nil || !hasColon || user != p.runID {
		w.Header().Set("Proxy-Authenticate", `Basic realm="webshot"`)
		http.Error(
			w,
			"Proxy authentication required",
			407,
		)

		return
	}

	if r.Method == "CONNECT" {
		p.connect(w, r)

		return
	}

	if !r.URL.IsAbs() || r.URL.Scheme != "http" ||
		len(r.URL.String()) > p.config.URLBytesMax {
		http.Error(
			w,
			"invalid proxy URL",
			400,
		)

		return
	}

	if err := p.allowed(r.Context(), r.URL.String()); err != nil {
		http.Error(
			w,
			"fetch blocked",
			403,
		)

		return
	}

	req := r.Clone(r.Context())
	req.RequestURI = ""
	req.Header = r.Header.Clone()
	stripHopHeaders(req.Header)
	response, err := p.transport.RoundTrip(req)
	if err != nil {
		http.Error(
			w,
			"upstream failed",
			502,
		)

		return
	}

	defer response.Body.Close()
	stripHopHeaders(response.Header)
	maps.Copy(w.Header(), response.Header)
	w.WriteHeader(response.StatusCode)
	_, _ = io.Copy(budgetWriter{
		p,
		w,
	}, response.Body)
}

func stripHopHeaders(h http.Header) {
	for key := range strings.SplitSeq(h.Get("Connection"), ",") {
		h.Del(strings.TrimSpace(key))
	}

	for _, key := range []string{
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
		h.Del(key)
	}
}

func (p *proxy) connect(w http.ResponseWriter, r *http.Request) {
	host, port, err := net.SplitHostPort(r.Host)
	if err != nil || host == "" {
		http.Error(
			w,
			"invalid CONNECT authority",
			400,
		)

		return
	}

	n, err := strconv.Atoi(port)
	if err != nil || n <= 0 || n > 65535 {
		http.Error(
			w,
			"invalid CONNECT port",
			400,
		)

		return
	}

	up, err := p.dial(
		r.Context(),
		"tcp",
		r.Host,
	)
	if err != nil {
		http.Error(
			w,
			"upstream failed",
			502,
		)

		return
	}

	defer up.Close()
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(
			w,
			"CONNECT unavailable",
			500,
		)

		return
	}

	client, buffer, err := hj.Hijack()
	if err != nil {
		return
	}

	defer client.Close()
	defer func() {
		p.mu.Lock()
		delete(p.connections, client)
		p.mu.Unlock()
	}()
	stop := context.AfterFunc(p.ctx, func() {
		client.Close()
		up.Close()
	})
	defer stop()
	if _, err = buffer.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}

	if err = buffer.Flush(); err != nil {
		return
	}

	done := make(chan struct{})
	go func() {
		io.Copy(up, buffer)
		up.Close()
		client.Close()
		close(done)
	}()
	io.Copy(budgetWriter{
		p,
		client,
	}, up)
	client.Close()
	up.Close()
	<-done
}
