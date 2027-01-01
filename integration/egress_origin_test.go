//go:build integration

package integration

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Unlike ResponseWriter a hijacked HTTP/1 origin can end in the middle
// of a field or a chunk without net/http repairing the response.
func originReply(t *testing.T, w http.ResponseWriter, wire string) {
	t.Helper()
	c, _, err := w.(http.Hijacker).Hijack()
	if err != nil {
		t.Error(err)
		return
	}
	defer c.Close()
	if _, err := io.WriteString(c, wire); err != nil {
		t.Error(err)
	}
}

// A failed fetch before final headers yields an HTTP error on the plain
// route. A transport failure inside CONNECT can close the tunnel instead.
func (s proxySocket) failedFetch(t *testing.T, r *bufio.Reader, method string) {
	t.Helper()
	resp, err := http.ReadResponse(r, &http.Request{Method: method})
	if s.roots != nil && errors.Is(err, io.ErrUnexpectedEOF) {
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if resp.StatusCode < 400 || resp.StatusCode >= 600 || err != nil || strings.Contains(string(b), "origin-data") {
		t.Fatalf("failed fetch got %d %.100q, %v", resp.StatusCode, b, err)
	}
}

// Pingora HTTP/1 client tests and Hyper client_error_* exercise both
// failure phases separately. Once a response starts, a replacement error
// response or a successful end of the body would both be incorrect.
func (p proxyCase) http1Origin(t *testing.T) {
	const ok = "HTTP/1.1 200 OK\r\n"
	const fixed = "Content-Length: 3\r\n\r\nabc"
	const chunked = "Transfer-Encoding: chunked\r\n\r\n"
	const hints = "HTTP/1.1 103 Early Hints\r\nLink: </a.css>; rel=preload\r\n\r\n"
	const cont = "HTTP/1.1 100 Continue\r\n\r\n"
	for _, tc := range []struct{ name, wire string }{
		{"closed", ""}, {"partial", "HTTP/1.1 200 OK\r\nX-Partial: a"},
		{"http09", "origin-data"}, {"afterContinue", cont + "origin-data"},
		{"protocolName", "OTHER/1.1 200 OK\r\n\r\norigin-data"},
		{"version", "HTTP/3.0 200 OK\r\n\r\norigin-data"},
		{"badStatus", "HTTP/1.1 abc OK\r\n\r\norigin-data"},
		{"lowStatus", "HTTP/1.1 099 OK\r\n\r\norigin-data"},
		{"highStatus", "HTTP/1.1 600 OK\r\n\r\norigin-data"},
		{"oversize", ok + "X-Long: " + strings.Repeat("x", 65536) + "\r\n" + fixed},
		{"badField", ok + "not a field\r\n" + fixed},
		{"fieldName", ok + "X-\x80: bad\r\n" + fixed},
		{"protocolSwitch", "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\norigin-data"},
		{"bare101", "HTTP/1.1 101 Switching Protocols\r\n\r\norigin-data"},
		{"negative", ok + "Content-Length: -1\r\n\r\n"},
		{"decimal", ok + "Content-Length: 1.5\r\n\r\n"},
		{"text", ok + "Content-Length: abc\r\n\r\n"},
		{"emptyLength", ok + "Content-Length:\r\n\r\n"},
		{"spaceLength", ok + "Content-Length:   \r\n\r\n"},
		{"mixedLength", ok + "Content-Length: 123abc\r\n\r\n"},
		{"differentLengths", ok + "Content-Length: 4\r\n" + fixed},
		{"differentList", ok + "Content-Length: 3, 4\r\n\r\nabc"},
		{"badCoding", ok + "Transfer-Encoding: unknown\r\n\r\norigin-data"},
		{"multipleCodings", ok + "Transfer-Encoding: chunked\r\nTransfer-Encoding: gzip\r\n\r\norigin-data"},
		{"repeatedCoding", ok + "Transfer-Encoding: gzip\r\n" + chunked + "0\r\n\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := p.serve(t, func(w http.ResponseWriter, r *http.Request) { originReply(t, w, tc.wire) })
			c := s.open(t)
			sendProxyBytes(t, c, s.request("GET", "/failed", ""))
			s.failedFetch(t, bufio.NewReader(c), "GET")
		})
	}
	// Either reject these lengths or normalize to a single framing.
	for _, tc := range []struct{ name, wire, length string }{
		{"listLengths", ok + "Content-Length: 3, 3\r\n\r\nabc", "3"},
		{"transferText", ok + "Content-Length: abc\r\n" + chunked + "3\r\nabc\r\n0\r\n\r\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := p.serve(t, func(w http.ResponseWriter, r *http.Request) { originReply(t, w, tc.wire) })
			c := s.open(t)
			sendProxyBytes(t, c, s.request("GET", "/lengths", ""))
			resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: "GET"})
			if s.roots != nil && errors.Is(err, io.ErrUnexpectedEOF) {
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode >= 400 && resp.StatusCode < 600 {
				return
			}
			b, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != 200 || string(b) != "abc" || resp.Header.Get("Content-Length") != tc.length {
				t.Fatalf("invalid normalization: %d, %v, %q, %v", resp.StatusCode, resp.Header, b, err)
			}
		})
	}
	t.Run("hintsThenEOF", func(t *testing.T) {
		s := p.serve(t, func(w http.ResponseWriter, r *http.Request) { originReply(t, w, hints) })
		c := s.open(t)
		sendProxyBytes(t, c, s.request("GET", "/hints", ""))
		r := bufio.NewReader(c)
		if b, _ := r.Peek(len("HTTP/1.1 103")); string(b) == "HTTP/1.1 103" {
			proxyResponse(t, r, "GET", 103, "")
		} else {
			t.Error("origin sent 103 before EOF, client received no hints")
		}
		s.failedFetch(t, r, "GET")
	})
	for _, tc := range []struct{ name, wire, prefix string }{
		{"fixedNoData", ok + "Content-Length: 5\r\n\r\n", ""},
		{"fixedShort", ok + "Content-Length: 5\r\n\r\nabc", "abc"},
		{"chunkShort", ok + chunked + "3\r\nabc\r\n", "abc"},
		{"trailerShort", ok + chunked + "3\r\nabc\r\n", "abc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Wait for the client to observe the prefix before cutting
			// the stream, independent of OS and TLS buffering.
			release := make(chan struct{})
			s := p.serve(t, func(w http.ResponseWriter, r *http.Request) {
				c, _, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				defer c.Close()
				if _, err := io.WriteString(c, tc.wire); err != nil {
					t.Error(err)
					return
				}
				<-release
				if tc.name == "trailerShort" {
					if _, err := io.WriteString(c, "0\r\nX-End: done\r\n"); err != nil {
						t.Error(err)
					}
				}
			})
			finish := sync.OnceFunc(func() { close(release) })
			defer finish()
			c := s.open(t)
			sendProxyBytes(t, c, s.request("GET", "/partial", ""))
			r := bufio.NewReader(c)
			resp, err := http.ReadResponse(r, &http.Request{Method: "GET"})
			if err != nil {
				t.Fatal(err)
			}
			b := make([]byte, len(tc.prefix))
			_, err = io.ReadFull(resp.Body, b)
			if err != nil || resp.StatusCode != 200 || string(b) != tc.prefix {
				t.Fatalf("prefix %q, status %d, %v", b, resp.StatusCode, err)
			}
			finish()
			tail, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if !errors.Is(err, io.ErrUnexpectedEOF) || len(tail) != 0 {
				t.Fatalf("incomplete body ended with %q, %v", tail, err)
			}
		})
	}
	for _, tc := range []struct{ name, wire, body string }{
		{"customReason", "HTTP/1.1 200 Saved here\r\n" + fixed, "abc"},
		{"emptyReason", "HTTP/1.1 200 \r\n" + fixed, "abc"},
		{"duplicateLengths", ok + "Content-Length: 3\r\n" + fixed, "abc"},
		{"chunked", ok + chunked + "2\r\nab\r\n1\r\nc\r\n0\r\n\r\n", "abc"},
		{"transferLength", ok + "Content-Length: 3\r\n" + chunked + "3\r\nabc\r\n0\r\n\r\n", "abc"},
		{"fieldSpace", ok + "X-Note : first\r\n" + fixed, "abc"},
		{"close", ok + "Connection: close\r\n\r\nabc", "abc"},
		{"http10", "HTTP/1.0 200 OK\r\n\r\nabc", "abc"},
		{"extra", ok + fixed + "extra", "abc"},
		{"largeHeader", ok + "X-Long: " + strings.Repeat("x", 64000) + "\r\n" + fixed, "abc"},
		{"fold", ok + "X-Note: first\r\n second\r\n" + fixed, "abc"},
		{"binary", ok + "X-Note: \x80\xff\r\n" + fixed, "abc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := p.serve(t, func(w http.ResponseWriter, r *http.Request) { originReply(t, w, tc.wire) })
			c := s.open(t)
			sendProxyBytes(t, c, s.request("GET", "/resource", ""))
			resp := proxyResponse(t, bufio.NewReader(c), "GET", 200, tc.body)
			switch tc.name {
			case "fieldSpace":
				if resp.Header.Get("X-Note") != "first" {
					t.Errorf("expected normalized X-Note, got %v", resp.Header)
				}
			case "transferLength":
				if resp.Header.Get("Content-Length") != "" || len(resp.TransferEncoding) != 1 || resp.TransferEncoding[0] != "chunked" {
					t.Errorf("response framing %v %v", resp.Header, resp.TransferEncoding)
				}
			case "largeHeader":
				if len(resp.Header.Get("X-Long")) != 64000 {
					t.Error("lost large header")
				}
			case "fold":
				if resp.Header.Get("X-Note") != "first second" {
					t.Errorf("folded field: %v", resp.Header)
				}
			case "binary":
				if resp.Header.Get("X-Note") != "\x80\xff" {
					t.Errorf("binary field: %v", resp.Header)
				}
			}
		})
	}
}

// Pingora test_dropped_conn. Close only after reading the entire second
// request on a known reused connection. A raw client cannot retry for us.
func (p proxyCase) retry(t *testing.T) {
	for _, tc := range []struct {
		name, method, body string
		retry              bool
	}{
		{"get", "GET", "", true}, {"postEmpty", "POST", "", false}, {"post", "POST", "payload", false}, {"putStream", "PUT", strings.Repeat("x", 65537), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			var warm atomic.Value
			s := p.serve(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/warm" {
					warm.Store(r.RemoteAddr)
					io.WriteString(w, "warm")
					return
				}
				body, err := io.ReadAll(r.Body)
				if err != nil || string(body) != tc.body || r.Method != tc.method {
					t.Errorf("unexpected %s request with %d bytes, %v", r.Method, len(body), err)
				}
				if hits.Add(1) == 1 {
					if warm.Load() != r.RemoteAddr {
						t.Error("did not exercise a reused connection")
					}
					originReply(t, w, "")
					return
				}
				io.WriteString(w, "retried")
			})
			c := s.open(t)
			r := bufio.NewReader(c)
			sendProxyBytes(t, c, s.request("GET", "/warm", ""))
			proxyResponse(t, r, "GET", 200, "warm")
			fields := ""
			if tc.method != "GET" {
				fields = fmt.Sprintf("Content-Length: %d\r\n", len(tc.body))
			}
			sendProxyBytes(t, c, s.request(tc.method, "/retry", fields)+tc.body)
			want := int32(1)
			if tc.retry {
				proxyResponse(t, r, tc.method, 200, "retried")
				want = 2
			} else {
				s.failedFetch(t, r, tc.method)
			}
			if n := hits.Load(); n != want {
				t.Errorf("%d origin requests, want %d", n, want)
			}
		})
	}
}

// A HEAD response can carry representation metadata after one or more
// informational responses. It must leave the next request usable.
func (p proxyCase) headContinue(t *testing.T) {
	s := p.serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "HEAD" {
			originReply(t, w, "HTTP/1.1 100 Continue\r\n\r\nHTTP/1.1 200 OK\r\nContent-Length: 42\r\n\r\n")
			return
		}
		io.WriteString(w, "next")
	})
	c := s.open(t)
	r := bufio.NewReader(c)
	sendProxyBytes(t, c, s.request("HEAD", "/metadata", "")+s.request("GET", "/next", ""))
	for {
		resp, err := http.ReadResponse(r, &http.Request{Method: "HEAD"})
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode == 100 {
			continue
		}
		if resp.StatusCode != 200 || resp.Header.Get("Content-Length") != "42" {
			t.Fatalf("HEAD metadata %v", resp)
		}
		break
	}
	proxyResponse(t, r, "GET", 200, "next")
}

// Keep the original origin connection alive until the proxy abandons
// it. Check the fate of a second transaction independently of the first.
func (p proxyCase) incompleteUpload(t *testing.T) {
	seen := make(chan string, 1)
	done := make(chan error, 1)
	s := p.serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Origin", r.RemoteAddr)
		if r.URL.Path == "/next" {
			io.WriteString(w, "ok")
			return
		}
		b := make([]byte, 3)
		if _, err := io.ReadFull(r.Body, b); err != nil || string(b) != "abc" {
			t.Errorf("prefix %q, %v", b, err)
			return
		}
		seen <- r.RemoteAddr
		_, err := io.Copy(io.Discard, r.Body)
		done <- err
	})
	c := s.open(t)
	sendProxyBytes(t, c, s.request("POST", "/upload", "Content-Length: 4096\r\n")+"abc")
	var origin string
	select {
	case origin = <-seen:
	case <-time.After(3 * time.Second):
		t.Fatal("upload never started")
	}
	c.Close()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("origin accepted a complete upload")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("origin left waiting for missing bytes")
	}
	next := s.open(t)
	sendProxyBytes(t, next, s.request("GET", "/next", ""))
	after := proxyResponse(t, bufio.NewReader(next), "GET", 200, "ok")
	if p.protocol != "HTTP2" && after.Header.Get("X-Origin") == origin {
		t.Error("incomplete request returned to the origin pool")
	}
}
