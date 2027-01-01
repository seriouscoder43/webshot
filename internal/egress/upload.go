package egress

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/http/httputil"
	"net/textproto"
	"sync"
	"sync/atomic"
)

// Some HTTP/2 servers expose only trailers named in the initial headers.
// Announce any already in the tunnel buffer without waiting for more body
// bytes. The real body reader still delivers and filters the values at EOF.
func announceBufferedTrailers(reader *bufio.Reader, req *http.Request) {
	buffered, _ := reader.Peek(reader.Buffered())
	if !bytes.Contains(buffered, []byte("\r\n\r\n")) {
		return
	}
	preview := bufio.NewReader(bytes.NewReader(buffered))
	if _, err := io.Copy(io.Discard, httputil.NewChunkedReader(preview)); err != nil {
		return
	}
	fields, err := textproto.NewReader(preview).ReadMIMEHeader()
	if err != nil || len(fields) == 0 {
		return
	}
	if req.Trailer == nil {
		req.Trailer = make(http.Header)
	}
	for k := range fields {
		req.Trailer[k] = nil
	}
}

// The server owns the incoming body. Close must interrupt a pending
// read without draining any more data from the client.
type uploadBody struct {
	mu         sync.Mutex
	reader     io.Reader
	interrupt  func()
	stop       func() bool
	onEOF      func()
	continueMu sync.Mutex
	continueTo io.Writer
	start      sync.Once
	eof        atomic.Bool
}

func newUpload(r io.Reader, interrupt func()) *uploadBody {
	b := &uploadBody{reader: r}
	b.interrupt = sync.OnceFunc(func() {
		if !b.eof.Load() {
			interrupt()
		}
	})
	return b
}

// On an HTTP/1.x read error RoundTrip waits for its writer to finish.
// Wake that writer when the transport closes this particular connection.
// HTTP/2 closes the request body separately for each stream.
func (b *uploadBody) gotConn(info httptrace.GotConnInfo) {
	b.detach()
	conn := info.Conn
	switch c := conn.(type) {
	case *http2Conn:
		return
	case *tls.Conn:
		conn = c.NetConn()
	}
	b.stop = context.AfterFunc(conn.(*upstreamConn).life, b.interrupt)
}

func (b *uploadBody) detach() {
	if b.stop != nil {
		b.stop()
		b.stop = nil
	}
}

func (b *uploadBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.reader == nil {
		return 0, http.ErrBodyReadAfterClose
	}
	if b.eof.Load() {
		return 0, io.EOF
	}
	// Send 100 only once the transport starts the approved upload.
	var err error
	b.start.Do(func() {
		b.continueMu.Lock()
		defer b.continueMu.Unlock()
		if b.continueTo != nil {
			err = writeInterim(b.continueTo, http.StatusContinue, nil)
		}
	})
	if err != nil {
		return 0, err
	}
	n, err := b.reader.Read(p)
	if err == io.EOF {
		if b.onEOF != nil {
			b.onEOF()
		}
		b.eof.Store(true)
	}
	return n, err
}

func (b *uploadBody) Close() error {
	b.interrupt()
	// A transport writer may still be running after RoundTrip returns.
	// Wait for its read before returning the body to the server.
	b.mu.Lock()
	b.reader = nil
	b.mu.Unlock()
	return nil
}
