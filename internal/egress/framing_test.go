package egress

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

func TestHintsBeforeContinue(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Connection", "X-Local")
		w.Header().Set("X-Local", "private")
		w.Header().Set("Link", "</a.css>")
		w.WriteHeader(http.StatusEarlyHints)
		clear(w.Header())
		// Reading the body triggers the origin's own 100 Continue.
		if b, err := io.ReadAll(r.Body); err != nil || string(b) != "abc" {
			t.Errorf("upload %q, %v", b, err)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer origin.Close()
	g := Gateway{Fixtures: map[string]string{"test-target:80": origin.Listener.Addr().String()}}
	tr := g.newTransport(t.Context())
	defer tr.CloseIdleConnections()
	var wire bytes.Buffer
	upload := newUpload(strings.NewReader("abc"), func() {})
	upload.continueTo = &wire
	req, _ := http.NewRequestWithContext(t.Context(), "POST", "http://test-target/", upload)
	req.Header.Set("Expect", "100-continue")
	resp, err := roundTrip(tr, req, upload, &wire)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	const want = "HTTP/1.1 103 Early Hints\r\nLink: </a.css>\r\n\r\nHTTP/1.1 100 Continue\r\n\r\n"
	if resp.StatusCode != 204 || wire.String() != want {
		t.Fatalf("interim responses %q, final %s", wire.String(), resp.Status)
	}
}

func TestHTTPSOriginHandshakeTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr, release := new(Gateway).httpsTransport(attempt{deadline: time.Now().Add(time.Minute)}, "test-target")
		defer release()
		client, peer := net.Pipe()
		defer peer.Close()
		tr.DialContext = func(context.Context, string, string) (net.Conn, error) { return client, nil }
		req, _ := http.NewRequestWithContext(t.Context(), "GET", "https://test-target/", nil)
		start := time.Now()
		_, err := tr.RoundTrip(req)
		var timeout net.Error
		if elapsed := time.Since(start); elapsed != tr.TLSHandshakeTimeout || !errors.As(err, &timeout) || !timeout.Timeout() {
			t.Fatalf("handshake returned %v after %v", err, elapsed)
		}
	})
}

func TestBufferedUploadTrailers(t *testing.T) {
	const head = "POST / HTTP/1.1\r\nHost: test-target\r\nTransfer-Encoding: chunked\r\n\r\n"
	const body = "3;ext\r\nabc\r\n0\r\nX-End: first\r\nX-End: second\r\n\r\n"
	const next = "GET / HTTP/1.1\r\nHost: test-target\r\nX-Next: next\r\n\r\n"
	for split := 0; split <= len(body+next); split++ {
		later := strings.NewReader((body + next)[split:])
		r := bufio.NewReader(io.MultiReader(strings.NewReader(head+(body + next)[:split]), later))
		req, err := readRequest(r)
		if err != nil {
			t.Fatal(err)
		}
		remaining := later.Len()
		announceBufferedTrailers(r, req)
		if later.Len() != remaining {
			t.Fatalf("split %d: waited for upload bytes before forwarding", split)
		}
		if v, ok := req.Trailer["X-End"]; ok != (split >= len(body)) || v != nil {
			t.Fatalf("split %d: announced %v", split, req.Trailer)
		}
		b, err := io.ReadAll(req.Body)
		req.Body.Close()
		if err != nil || string(b) != "abc" || len(req.Trailer) != 1 || !slices.Equal(req.Trailer.Values("X-End"), []string{"first", "second"}) {
			t.Fatalf("split %d: body %q, trailers %v, %v", split, b, req.Trailer, err)
		}
	}
}

func TestHTTP2ResponseFrames(t *testing.T) {
	tr, release := new(Gateway).httpsTransport(attempt{deadline: time.Now().Add(time.Minute)}, "test-target")
	defer release()
	for _, length := range []string{"3", "4", "bad"} {
		t.Run(length, func(t *testing.T) {
			var wire, block bytes.Buffer
			f := http2.NewFramer(&wire, nil)
			enc := hpack.NewEncoder(&block)
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			// The second stream references the first one's HPACK table.
			// Put the repeated length in a separate CONTINUATION frame.
			offset := 0
			for _, id := range []uint32{1, 3} {
				block.Reset()
				check(enc.WriteField(hpack.HeaderField{Name: ":status", Value: "200"}))
				check(enc.WriteField(hpack.HeaderField{Name: "content-length", Value: "3"}))
				check(f.WriteHeaders(http2.HeadersFrameParam{StreamID: id, BlockFragment: block.Bytes(), EndHeaders: id == 1}))
				if id == 3 {
					block.Reset()
					check(enc.WriteField(hpack.HeaderField{Name: "content-length", Value: length}))
					check(f.WriteContinuation(id, true, block.Bytes()))
				}
				check(f.WriteData(id, true, []byte("abc")))
				if id == 1 {
					offset = wire.Len()
				}
			}
			r := newHTTP2Reader(iotest.OneByteReader(bytes.NewReader(wire.Bytes())), tr)
			got, err := io.ReadAll(r)
			if length == "3" {
				if err != nil || !bytes.Equal(got, wire.Bytes()) {
					t.Fatalf("changed valid frames: %x, %v", got, err)
				}
			} else if err == nil || !bytes.Equal(got, wire.Bytes()[:offset]) {
				t.Fatalf("invalid headers reached the transport: %x, %v", got, err)
			}
		})
	}
}
