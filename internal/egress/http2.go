package egress

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

func originTLSDialer(t *http.Transport) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		raw, err := t.DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		config := t.TLSClientConfig.Clone()
		config.ServerName = host
		conn := tls.Client(raw, config)
		ctx, cancel := context.WithTimeout(ctx, t.TLSHandshakeTimeout)
		defer cancel()
		if err := conn.HandshakeContext(ctx); err != nil {
			raw.Close()
			return nil, err
		}
		if conn.ConnectionState().NegotiatedProtocol != "h2" {
			return conn, nil
		}

		return &http2Conn{conn, newHTTP2Reader(conn, t)}, nil
	}
}

type http2Conn struct {
	*tls.Conn
	reader *http2Reader
}

func (c *http2Conn) Read(p []byte) (int, error) { return c.reader.Read(p) }

// Go drops conflicting HTTP/2 lengths before RoundTrip returns. Check the
// original header blocks with one HPACK decoder per connection. Pass DATA
// and control payloads straight through to the transport.
type http2Reader struct {
	frames  *http2.Framer
	input   io.LimitedReader
	pending bytes.Buffer
	err     error
}

func newHTTP2Reader(src io.Reader, t *http.Transport) *http2Reader {
	r := &http2Reader{input: io.LimitedReader{R: src}}
	r.frames = http2.NewFramer(nil, io.TeeReader(&r.input, &r.pending))
	r.frames.SetMaxReadFrameSize(uint32(t.HTTP2.MaxReadFrameSize))
	r.frames.MaxHeaderListSize = uint32(t.MaxResponseHeaderBytes)
	r.frames.ReadMetaHeaders = hpack.NewDecoder(uint32(t.HTTP2.MaxDecoderHeaderTableSize), nil)
	return r
}

func (r *http2Reader) Read(p []byte) (int, error) {
	if r.err != nil {
		return 0, r.err
	}
	if r.pending.Len() == 0 {
		if r.input.N > 0 {
			return r.input.Read(p)
		}
		if r.err = r.nextFrame(); r.err != nil {
			return 0, r.err
		}
	}
	return r.pending.Read(p)
}

func (r *http2Reader) nextFrame() error {
	// Bound the encoded block too, including CONTINUATION frame overhead.
	r.input.N = 2 * int64(r.frames.MaxHeaderListSize)
	h, err := r.frames.ReadFrameHeader()
	if err != nil {
		return err
	}
	if h.Type != http2.FrameHeaders {
		r.input.N = int64(h.Length)
		return nil
	}
	f, err := r.frames.ReadFrameForHeader(h)
	if err != nil {
		return err
	}
	r.input.N = 0
	block := f.(*http2.MetaHeadersFrame)
	if block.Truncated {
		return errors.New("HTTP/2 origin headers too large")
	}
	var length string
	for _, field := range block.RegularFields() {
		if field.Name != "content-length" {
			continue
		}
		if _, err := strconv.ParseUint(field.Value, 10, 63); err != nil || (length != "" && field.Value != length) {
			return errors.New("invalid HTTP/2 origin content length")
		}
		length = field.Value
	}
	return nil
}
