//go:build integration

package integration

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

// Hyper http2_parallel_10. Hold the responses open simultaneously and
// cancel one client while its siblings still need the same connection.
func (p proxyCase) streams(t *testing.T) {
	const count = 10
	release := make(chan struct{})
	cancelled := make(chan struct{})
	stop := make(chan struct{})
	s := p.serve(t, func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil || string(b) != strings.Repeat(r.URL.Path, 4096) {
			t.Errorf("upload on %s: %d bytes, %v", r.URL.Path, len(b), err)
			return
		}
		w.Header().Set("X-Origin", r.RemoteAddr)
		w.(http.Flusher).Flush()
		select {
		case <-release:
			w.Write(b)
		case <-r.Context().Done():
			if r.URL.Path == "/0" {
				close(cancelled)
			}
		case <-stop:
		}
	})
	defer close(stop)
	var replies []*http.Response
	var first net.Conn
	var origin string
	for i := range count {
		c := s.open(t)
		path := fmt.Sprintf("/%d", i)
		sendProxyBytes(t, c, s.request("POST", path, "Content-Length: 8192\r\n")+strings.Repeat(path, 4096))
		resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: "POST"})
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = c
			origin = resp.Header.Get("X-Origin")
		}
		if origin == "" || resp.Header.Get("X-Origin") != origin || resp.StatusCode != 200 {
			t.Fatalf("stream %d did not share connection %q: %v", i, origin, resp)
		}
		replies = append(replies, resp)
	}
	first.Close()
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("origin never saw cancellation")
	}
	close(release)
	for i, resp := range replies {
		if i == 0 {
			resp.Body.Close()
			continue
		}
		b, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || string(b) != strings.Repeat(fmt.Sprintf("/%d", i), 4096) {
			t.Errorf("stream %d got %d bytes, %v", i, len(b), err)
		}
	}
}

// A scripted TLS peer controls the exact order of HEADERS, DATA, resets
// and GOAWAY. The test drives both ends so the client can acknowledge
// each partial response before the peer sends the next frame.
type h2Origin struct {
	*http2.Framer
	t    *testing.T
	conn *tls.Conn
}

func (p proxyCase) listenH2(t *testing.T) (proxySocket, func() *h2Origin) {
	t.Helper()
	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	return p.gateway(t, ln.Addr().String()), func() *h2Origin {
		t.Helper()
		deadline := time.Now().Add(4 * time.Second)
		if err := ln.SetDeadline(deadline); err != nil {
			t.Fatal(err)
		}
		raw, err := ln.Accept()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { raw.Close() })
		if err := raw.SetDeadline(deadline); err != nil {
			t.Fatal(err)
		}
		c := tls.Server(raw, &tls.Config{Certificates: []tls.Certificate{p.ca}, NextProtos: []string{"h2"}})
		preface := make([]byte, len(http2.ClientPreface))
		if _, err := io.ReadFull(c, preface); err != nil || string(preface) != http2.ClientPreface {
			t.Fatalf("HTTP/2 preface: %q, %v", preface, err)
		}
		f := http2.NewFramer(c, c)
		f.ReadMetaHeaders = hpack.NewDecoder(4096, nil)
		if err := f.WriteSettings(); err != nil {
			t.Fatal(err)
		}
		return &h2Origin{f, t, c}
	}
}

func (o *h2Origin) check(err error) {
	o.t.Helper()
	if err != nil {
		o.t.Fatal(err)
	}
}

func (o *h2Origin) request(path string) uint32 {
	o.t.Helper()
	for {
		frame, err := o.ReadFrame()
		o.check(err)
		switch f := frame.(type) {
		case *http2.SettingsFrame:
			if !f.IsAck() {
				o.check(o.WriteSettingsAck())
			}
		case *http2.MetaHeadersFrame:
			if got := f.PseudoValue("path"); got != path || f.PseudoValue("authority") != "test-target" || f.PseudoValue("scheme") != "https" {
				o.t.Fatalf("unexpected request %v", f.Fields)
			}
			return f.StreamID
		case *http2.PingFrame:
			if !f.IsAck() {
				o.check(o.WritePing(true, f.Data))
			}
		}
	}
}

func (o *h2Origin) headers(id uint32, end bool, fields ...string) {
	o.t.Helper()
	var b bytes.Buffer
	enc := hpack.NewEncoder(&b)
	for i := 0; i < len(fields); i += 2 {
		o.check(enc.WriteField(hpack.HeaderField{Name: fields[i], Value: fields[i+1]}))
	}
	o.check(o.WriteHeaders(http2.HeadersFrameParam{StreamID: id, BlockFragment: b.Bytes(), EndHeaders: true, EndStream: end}))
}

func (p proxyCase) frames(t *testing.T) {
	t.Run("lateData", func(t *testing.T) {
		s, accept := p.listenH2(t)
		first := s.open(t)
		sendProxyBytes(t, first, s.request("GET", "/cancel", ""))
		o := accept()
		id := o.request("/cancel")
		o.headers(id, false, ":status", "200")
		resp, err := http.ReadResponse(bufio.NewReader(first), &http.Request{Method: "GET"})
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != 200 {
			t.Fatalf("first response: %s", resp.Status)
		}
		second := s.open(t)
		sendProxyBytes(t, second, s.request("GET", "/active", ""))
		next := o.request("/active")
		first.Close()
		resp.Body.Close()
		for {
			f, err := o.ReadFrame()
			o.check(err)
			if rst, ok := f.(*http2.RSTStreamFrame); ok && rst.StreamID == id {
				break
			}
		}
		// DATA already in flight when the client cancelled must not
		// invalidate other exchanges on the same origin connection.
		o.check(o.WriteData(id, true, []byte("late")))
		o.headers(next, false, ":status", "200")
		o.check(o.WriteData(next, true, []byte("active")))
		proxyResponse(t, bufio.NewReader(second), "GET", 200, "active")
	})
	t.Run("eof", func(t *testing.T) {
		s, accept := p.listenH2(t)
		c := s.open(t)
		sendProxyBytes(t, c, s.request("GET", "/pending", ""))
		o := accept()
		o.request("/pending")
		o.check(o.conn.Close())
		s.failedFetch(t, bufio.NewReader(c), "GET")
	})
	// Hyper h2_response_body_reset_without_end_stream. Even receiving
	// exactly the advertised number of bytes does not replace END_STREAM.
	for _, tc := range []struct{ name, length string }{
		{"unknown", ""}, {"short", "10"}, {"exact", "3"},
	} {
		t.Run("reset/"+tc.name, func(t *testing.T) {
			s, accept := p.listenH2(t)
			c := s.open(t)
			sendProxyBytes(t, c, s.request("GET", "/body", ""))
			o := accept()
			id := o.request("/body")
			fields := []string{":status", "200"}
			if tc.length != "" {
				fields = append(fields, "content-length", tc.length)
			}
			o.headers(id, false, fields...)
			o.check(o.WriteData(id, false, []byte("abc")))
			resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: "GET"})
			if err != nil {
				t.Fatal(err)
			}
			b := make([]byte, 3)
			if _, err := io.ReadFull(resp.Body, b); err != nil || string(b) != "abc" || resp.StatusCode != 200 {
				t.Fatalf("prefix %q, %v, %v", b, resp, err)
			}
			o.check(o.WriteRSTStream(id, http2.ErrCodeNo))
			tail, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if len(tail) != 0 || !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("stream reset ended with %q, %v", tail, err)
			}
		})
	}

	t.Run("earlyReset", func(t *testing.T) {
		// In the reverse order, a reset after END_STREAM stops the
		// upload without invalidating the complete response (RFC 9113 section 8.1).
		s, accept := p.listenH2(t)
		c := s.open(t)
		sendProxyBytes(t, c, s.request("POST", "/upload", "Content-Length: 65536\r\n")+"abc")
		o := accept()
		id := o.request("/upload")
		for {
			f, err := o.ReadFrame()
			o.check(err)
			if data, ok := f.(*http2.DataFrame); ok && data.StreamID == id && len(data.Data()) > 0 {
				break
			}
		}
		o.headers(id, false, ":status", "413", "content-length", "4")
		o.check(o.WriteData(id, true, []byte("stop")))
		o.check(o.WriteRSTStream(id, http2.ErrCodeNo))
		resp := proxyResponse(t, bufio.NewReader(c), "POST", 413, "stop")
		if !resp.Close {
			t.Error("early response left unfinished upload reusable")
		}
	})

	t.Run("goaway", func(t *testing.T) {
		s, accept := p.listenH2(t)
		first := s.open(t)
		sendProxyBytes(t, first, s.request("GET", "/first", ""))
		o := accept()
		id := o.request("/first")
		o.headers(id, false, ":status", "200")
		o.check(o.WriteGoAway(id, http2.ErrCodeNo, nil))
		o.check(o.WriteData(id, false, []byte("start")))
		resp, err := http.ReadResponse(bufio.NewReader(first), &http.Request{Method: "GET"})
		if err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 5)
		if _, err := io.ReadFull(resp.Body, buf); err != nil || string(buf) != "start" || resp.StatusCode != 200 {
			t.Fatalf("first response: %q, %v", buf, err)
		}
		second := s.open(t)
		sendProxyBytes(t, second, s.request("GET", "/second", ""))
		fresh := accept()
		next := fresh.request("/second")
		fresh.headers(next, false, ":status", "200")
		fresh.check(fresh.WriteData(next, true, []byte("new")))
		proxyResponse(t, bufio.NewReader(second), "GET", 200, "new")
		o.check(o.WriteData(id, true, []byte("finish")))
		tail, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || string(tail) != "finish" {
			t.Fatalf("stream interrupted by GOAWAY: %q, %v", tail, err)
		}
	})
}

// Pingora h2_response_*_content_length and Hyper http2_head_response_size_hint.
func (p proxyCase) streamLengths(t *testing.T) {
	for _, tc := range []struct {
		name    string
		lengths []string
		valid   bool
	}{
		{"same", []string{"3", "3"}, true},
		{"conflict", []string{"3", "4"}, false},
		{"short", []string{"10"}, false},
		{"long", []string{"2"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, accept := p.listenH2(t)
			c := s.open(t)
			sendProxyBytes(t, c, s.request("GET", "/length", ""))
			o := accept()
			id := o.request("/length")
			fields := []string{":status", "200"}
			for _, l := range tc.lengths {
				fields = append(fields, "content-length", l)
			}
			o.headers(id, false, fields...)
			o.check(o.WriteData(id, true, []byte("abc")))
			r := bufio.NewReader(c)
			if tc.valid {
				proxyResponse(t, r, "GET", 200, "abc")
				return
			}
			resp, err := http.ReadResponse(r, &http.Request{Method: "GET"})
			if errors.Is(err, io.ErrUnexpectedEOF) {
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			b, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatal(err)
			}
			if err == nil && resp.StatusCode < 400 {
				t.Errorf("origin lengths %v, client received a complete %d response %q", tc.lengths, resp.StatusCode, b)
			}
		})
	}
	for _, tc := range []struct {
		name, method, length string
		end, trailers        bool
	}{
		{"headOnly", "HEAD", "5", true, false},
		{"headEmptyData", "HEAD", "5", false, false},
		{"headTrailers", "HEAD", "5", false, true},
		{"headUnknown", "HEAD", "", false, false},
		{"emptyData", "GET", "0", false, false},
		{"emptyTrailers", "GET", "0", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, accept := p.listenH2(t)
			c := s.open(t)
			sendProxyBytes(t, c, s.request(tc.method, "/first", ""))
			o := accept()
			id := o.request("/first")
			fields := []string{":status", "200"}
			if tc.length != "" {
				fields = append(fields, "content-length", tc.length)
			}
			o.headers(id, tc.end, fields...)
			if tc.trailers {
				o.headers(id, true, "x-done", "yes")
			} else if !tc.end {
				o.check(o.WriteData(id, true, nil))
			}
			r := bufio.NewReader(c)
			resp := proxyResponse(t, r, tc.method, 200, "")
			if tc.method == "HEAD" && (resp.Header.Get("Content-Length") != tc.length || len(resp.TransferEncoding) > 0 || len(resp.Trailer) > 0) {
				t.Errorf("HEAD metadata %v", resp)
			}
			if tc.method == "GET" && tc.trailers && resp.Trailer.Get("X-Done") != "yes" {
				t.Errorf("trailers %v", resp.Trailer)
			}
			sendProxyBytes(t, c, s.request("GET", "/next", ""))
			o.headers(o.request("/next"), true, ":status", "204")
			proxyResponse(t, r, "GET", 204, "")
		})
	}
}

func (p proxyCase) streamFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		code http2.ErrCode
	}{
		{"cancel", http2.ErrCodeCancel}, {"http11Required", http2.ErrCodeHTTP11Required},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, accept := p.listenH2(t)
			c := s.open(t)
			sendProxyBytes(t, c, s.request("GET", "/first", ""))
			o := accept()
			id := o.request("/first")
			o.headers(id, false, ":status", "200")
			// Receiving the first headers establishes that the connection is in use.
			resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: "GET"})
			if err != nil {
				t.Fatal(err)
			}
			other := s.open(t)
			sendProxyBytes(t, other, s.request("GET", "/other", ""))
			o.check(o.WriteRSTStream(o.request("/other"), tc.code))
			s.failedFetch(t, bufio.NewReader(other), "GET")
			o.check(o.WriteData(id, true, []byte("survived")))
			b, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil || string(b) != "survived" || resp.StatusCode != 200 {
				t.Fatalf("sibling stream %q, %v", b, err)
			}
		})
	}
}

// Hyper h2_idle_stream_does_not_pin_connection_window. Consume all
// but one byte of the initial connection window and leave that upload
// open. The peer deliberately sends no WINDOW_UPDATE until B completes.
func (p proxyCase) lastWindowByte(t *testing.T) {
	s, accept := p.listenH2(t)
	first := s.open(t)
	const sent = 65534
	sendProxyBytes(t, first, s.request("POST", "/a", "Content-Length: 65535\r\n")+strings.Repeat("a", sent))
	o := accept()
	a := o.request("/a")
	read := func(id uint32, n int, letter byte) {
		t.Helper()
		for n > 0 {
			frame, err := o.ReadFrame()
			o.check(err)
			if f, ok := frame.(*http2.DataFrame); ok {
				if f.StreamID != id || len(f.Data()) > n || bytes.Count(f.Data(), []byte{letter}) != len(f.Data()) {
					t.Fatalf("unexpected DATA on stream %d, want %d bytes on stream %d", f.StreamID, n, id)
				}
				n -= len(f.Data())
			}
		}
	}
	read(a, sent, 'a')
	second := s.open(t)
	sendProxyBytes(t, second, s.request("POST", "/b", "Content-Length: 1\r\n")+"b")
	b := o.request("/b")
	read(b, 1, 'b')
	o.headers(b, true, ":status", "204")
	proxyResponse(t, bufio.NewReader(second), "POST", 204, "")
	o.check(o.WriteWindowUpdate(0, 1))
	sendProxyBytes(t, first, "a")
	read(a, 1, 'a')
	o.headers(a, true, ":status", "204")
	proxyResponse(t, bufio.NewReader(first), "POST", 204, "")
}
