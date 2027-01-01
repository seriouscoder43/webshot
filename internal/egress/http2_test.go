package egress

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/http2"
)

// Use an in-memory pipe so stalled writes and flow control can be
// observed under the test clock without waiting for TCP buffers to fill.
func http2Pipe(t *testing.T) (*http.Transport, net.Conn) {
	g := new(Gateway)
	tr, release := g.httpsTransport(attempt{deadline: time.Now().Add(time.Minute)}, "test-target")
	client, server := net.Pipe()
	t.Cleanup(release)
	t.Cleanup(func() {
		server.Close()
		client.Close()
	})
	tr.Protocols = new(http.Protocols)
	tr.Protocols.SetUnencryptedHTTP2(true)
	tr.DialContext = func(context.Context, string, string) (net.Conn, error) { return client, nil }
	return tr, server
}

func TestHTTP2WriteTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr, _ := http2Pipe(t)
		req, _ := http.NewRequestWithContext(t.Context(), "GET", "http://test-target", nil)
		start := time.Now()
		_, err := tr.RoundTrip(req)
		if elapsed := time.Since(start); err == nil || elapsed != 5*time.Second {
			t.Fatalf("stalled write returned %v after %v", err, elapsed)
		}
	})
}

func TestHTTP2ReadAhead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr, server := http2Pipe(t)
		var sent atomic.Int64
		const size = 128 << 10
		origin := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			f := w.(http.Flusher)
			f.Flush()
			buf := make([]byte, 16<<10)
			for range size / len(buf) {
				if _, err := w.Write(buf); err != nil {
					return
				}
				f.Flush()
				if r.URL.Path != "/abort" {
					sent.Add(int64(len(buf)))
				}
			}
		})
		go new(http2.Server).ServeConn(server, &http2.ServeConnOpts{Handler: origin})

		// Abort while a full receive window is unread. Closing the body
		// twice would grant the remaining streams an extra window.
		req, _ := http.NewRequestWithContext(t.Context(), "GET", "http://test-target/abort", nil)
		resp, err := tr.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if err := writeResponse(bufio.NewWriter(failedWrite{io.ErrClosedPipe}), resp); !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("aborted write returned %v", err)
		}
		synctest.Wait()

		var bodies []io.ReadCloser
		for i := range 32 {
			req, _ := http.NewRequestWithContext(t.Context(), "GET", "http://test-target", nil)
			resp, err := tr.RoundTrip(req)
			if err != nil {
				t.Fatal(err)
			}
			bodies = append(bodies, resp.Body)
			if i == 0 {
				synctest.Wait()
				if got := sent.Load(); got != 64<<10 {
					t.Fatalf("sent %d bytes before first read", got)
				}
			}
		}
		synctest.Wait()
		// Go adds the connection window to HTTP/2's initial 65,535 bytes.
		if got := sent.Load(); got < 1<<20 || got > (1<<20)+65535 {
			t.Fatalf("sent %d bytes across unread streams", got)
		}
		var wg sync.WaitGroup
		for _, body := range bodies {
			wg.Go(func() {
				defer body.Close()
				n, err := io.Copy(io.Discard, body)
				if n != size || err != nil {
					t.Errorf("body read %d %v", n, err)
				}
			})
		}
		wg.Wait()
	})
}
