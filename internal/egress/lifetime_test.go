package egress

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/http2"
)

// Use the deadlines from egressd's real transports. Time advances only
// when all the goroutines in the test are blocked.
func TestOriginTimeouts(t *testing.T) {
	for _, name := range []string{"handshake", "headers", "partial", "afterHints", "h2Headers", "h2Body"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var tr *http.Transport
				url := "http://test-target/"
				if strings.HasPrefix(name, "h2") {
					var peer net.Conn
					tr, peer = http2Pipe(t)
					go new(http2.Server).ServeConn(peer, &http2.ServeConnOpts{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if name == "h2Body" {
							io.WriteString(w, "abc")
							w.(http.Flusher).Flush()
						}
						<-r.Context().Done()
					})})
				} else {
					client, peer := net.Pipe()
					defer peer.Close()
					tr = new(Gateway).newTransport(t.Context())
					tr.DialContext = func(context.Context, string, string) (net.Conn, error) { return client, nil }
					if name == "handshake" {
						url = "https://test-target/"
					} else {
						go func() {
							r, err := http.ReadRequest(bufio.NewReader(peer))
							if err != nil {
								t.Error(err)
								return
							}
							r.Body.Close()
							switch name {
							case "partial":
								_, err = io.WriteString(peer, "HTTP/1.1 200 OK\r\nX-Note: wait")
							case "afterHints":
								_, err = io.WriteString(peer, "HTTP/1.1 103 Early Hints\r\nLink: </a>\r\n\r\n")
							}
							if err != nil {
								t.Error(err)
							}
						}()
					}
				}
				defer tr.CloseIdleConnections()
				const budget = 30 * time.Second
				ctx, cancel := context.WithTimeout(t.Context(), budget)
				defer cancel()
				req, _ := http.NewRequestWithContext(ctx, "GET", url, nil)
				start := time.Now()
				resp, err := tr.RoundTrip(req)
				want := tr.ResponseHeaderTimeout
				if name == "handshake" {
					want = tr.TLSHandshakeTimeout
				}
				if name == "h2Body" {
					if err != nil {
						t.Fatal(err)
					}
					want = budget
					var b []byte
					b, err = io.ReadAll(resp.Body)
					resp.Body.Close()
					if string(b) != "abc" {
						t.Fatalf("body %q", b)
					}
				}
				var timeout net.Error
				if elapsed := time.Since(start); !errors.As(err, &timeout) || !timeout.Timeout() || elapsed != want {
					t.Fatalf("%s returned %v after %v, want timeout at %v", name, err, elapsed, want)
				}
			})
		})
	}
}

func TestOriginIdleTimeout(t *testing.T) {
	for _, protocol := range []string{"HTTP1", "HTTP2"} {
		t.Run(protocol, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var tr *http.Transport
				var peer net.Conn
				closed := make(chan struct{})
				if protocol == "HTTP2" {
					tr, peer = http2Pipe(t)
					go func() {
						defer close(closed)
						new(http2.Server).ServeConn(peer, &http2.ServeConnOpts{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							io.WriteString(w, "a")
							w.(http.Flusher).Flush()
							time.Sleep(15 * time.Second)
							io.WriteString(w, "b")
						})})
					}()
				} else {
					var client net.Conn
					client, peer = net.Pipe()
					defer peer.Close()
					tr = new(Gateway).newTransport(t.Context())
					tr.DialContext = func(context.Context, string, string) (net.Conn, error) { return client, nil }
					go func() {
						defer close(closed)
						r, err := http.ReadRequest(bufio.NewReader(peer))
						if err != nil {
							t.Error(err)
							return
						}
						r.Body.Close()
						io.WriteString(peer, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\na")
						time.Sleep(15 * time.Second)
						io.WriteString(peer, "b")
						io.Copy(io.Discard, peer)
					}()
				}
				defer tr.CloseIdleConnections()
				req, _ := http.NewRequestWithContext(t.Context(), "GET", "http://test-target/", nil)
				resp, err := tr.RoundTrip(req)
				if err != nil {
					t.Fatal(err)
				}
				b, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err != nil || string(b) != "ab" {
					t.Fatalf("idle timeout interrupted an active response %q: %v", b, err)
				}
				synctest.Wait()
				time.Sleep(tr.IdleConnTimeout - time.Millisecond)
				select {
				case <-closed:
					t.Fatal("connection expired too soon")
				default:
				}
				time.Sleep(time.Millisecond)
				synctest.Wait()
				select {
				case <-closed:
				default:
					t.Fatal("idle connection remained open")
				}
			})
		})
	}
}

func TestUploadCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader, writer := io.Pipe()
		defer writer.Close()
		interrupts := 0
		b := newUpload(reader, func() { interrupts++; reader.CloseWithError(context.Canceled) })
		done := make(chan error, 1)
		go func() { _, err := b.Read(make([]byte, 1)); done <- err }()
		synctest.Wait()
		b.Close()
		b.Close()
		if err := <-done; err == nil || interrupts != 1 {
			t.Fatalf("blocked read returned %v, interrupted %d times", err, interrupts)
		}
		if _, err := b.Read(make([]byte, 1)); !errors.Is(err, http.ErrBodyReadAfterClose) {
			t.Errorf("read after cancellation: %v", err)
		}
	})
}

func TestUploadContinueOnce(t *testing.T) {
	var wire strings.Builder
	b := newUpload(strings.NewReader("abc"), func() { t.Error("completed upload interrupted") })
	b.continueTo = &wire
	ends := 0
	b.onEOF = func() { ends++ }
	for _, want := range []string{"a", "b", "c", "", ""} {
		var p [1]byte
		n, err := b.Read(p[:])
		if string(p[:n]) != want || (want == "" && err != io.EOF) || (want != "" && err != nil) {
			t.Fatalf("read %q, %v", p[:n], err)
		}
	}
	b.Close()
	if wire.String() != "HTTP/1.1 100 Continue\r\n\r\n" || ends != 1 || !b.eof.Load() {
		t.Errorf("reply %q, completed %d times", wire.String(), ends)
	}
}
