package egress

import (
	"context"
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptrace"
	"sync"
	"sync/atomic"
)

// The server owns the incoming body. Close must interrupt a pending
// read without draining any more data from the client.
type uploadBody struct {
	mu         sync.Mutex
	reader     io.Reader
	interrupt  func()
	stop       func() bool
	onEOF      func()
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
	if tc, ok := conn.(*tls.Conn); ok {
		if tc.ConnectionState().NegotiatedProtocol == "h2" {
			return
		}
		conn = tc.NetConn()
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
		if b.continueTo != nil {
			_, err = io.WriteString(b.continueTo, "HTTP/1.1 100 Continue\r\n\r\n")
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
