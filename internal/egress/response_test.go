package egress

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
)

type responseWrites struct {
	bytes.Buffer
	writes int
}

func (w *responseWrites) Write(p []byte) (int, error) {
	w.writes++
	return w.Buffer.Write(p)
}

func TestWriteResponse(t *testing.T) {
	var dst responseWrites
	writer := bufio.NewWriterSize(&dst, 32<<10)
	for _, tc := range []struct {
		name, method, body string
		length             int64
		chunked            bool
	}{
		{"empty", "GET", "", 0, false},
		{"head", "HEAD", "", 42, false},
		{"fixed", "GET", "hello", 5, false},
		{"large", "GET", strings.Repeat("x", 70000), 70000, false},
		{"chunked", "GET", "hello", -1, true},
		{"close", "GET", "hello", -1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := func() *http.Response {
				r := &http.Response{
					Request:    &http.Request{Method: tc.method},
					ProtoMajor: 1, ProtoMinor: 1, StatusCode: 200,
					Header: http.Header{"Content-Type": {"text/plain"}, "Set-Cookie": {"a=1", "b=2"}},
					Body:   io.NopCloser(strings.NewReader(tc.body)), ContentLength: tc.length,
				}
				if tc.chunked {
					r.TransferEncoding = []string{"chunked"}
					r.Trailer = http.Header{"X-Checksum": {"abc"}}
				}
				if tc.name == "large" {
					r.Header.Set("X-Long", strings.Repeat("x", 40000))
				}
				return r
			}
			var want bytes.Buffer
			if err := response().Write(&want); err != nil {
				t.Fatal(err)
			}
			dst.Reset()
			dst.writes = 0
			if err := writeResponse(writer, response()); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(dst.Bytes(), want.Bytes()) || writer.Buffered() != 0 {
				t.Fatalf("changed response framing, wrote %d bytes, want %d", dst.Len(), want.Len())
			}
			if tc.body == "" && dst.writes != 1 {
				t.Fatalf("header block took %d writes", dst.writes)
			}
		})
	}
}

type bodyReadFunc func([]byte) (int, error)

func (f bodyReadFunc) Read(p []byte) (int, error) { return f(p) }

func TestWriteResponseStreams(t *testing.T) {
	for _, protocol := range []string{"HTTP/1.1", "HTTP/2.0"} {
		t.Run(protocol, func(t *testing.T) { testWriteResponseStreams(t, protocol) })
	}
}

func testWriteResponseStreams(t *testing.T, protocol string) {
	var dst responseWrites
	reads := 0
	body := bodyReadFunc(func(p []byte) (int, error) {
		switch reads {
		case 0:
			if dst.writes != 1 || !strings.HasSuffix(dst.String(), "\r\n\r\n") {
				t.Fatal("headers must arrive together before the first body read")
			}
			reads++
			return copy(p, "part"), nil
		default:
			if !strings.HasSuffix(dst.String(), "4\r\npart\r\n") {
				t.Fatal("chunk withheld while waiting for the next one")
			}
			return 0, io.EOF
		}
	})
	r := &http.Response{
		Request: &http.Request{Method: "GET"}, StatusCode: 200,
		Header: http.Header{"Content-Type": {"text/plain"}},
		Body:   io.NopCloser(body), ContentLength: -1,
	}
	r.ProtoMajor, r.ProtoMinor, _ = http.ParseHTTPVersion(protocol)
	if r.ProtoMajor == 1 {
		r.TransferEncoding = []string{"chunked"}
	}
	if err := writeResponse(bufio.NewWriter(&dst), r); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(dst.String(), "HTTP/1.1 200 OK\r\n") || !strings.HasSuffix(dst.String(), "4\r\npart\r\n0\r\n\r\n") {
		t.Fatalf("incorrect framing: %q", dst.String())
	}
}

func TestResponseFraming(t *testing.T) {
	for _, protocol := range []string{"HTTP/1.1", "HTTP/2.0"} {
		t.Run(protocol, func(t *testing.T) { testResponseFraming(t, protocol) })
	}
}

func testResponseFraming(t *testing.T, protocol string) {
	for _, tc := range []struct {
		method string
		status int
		length int64
		body   string
		close  bool
	}{
		{"GET", 200, 5, "hello", false},
		{"GET", 200, 0, "", false},
		{"HEAD", 200, 42, "", false},
		{"HEAD", 200, -1, "", false},
		{"POST", 204, 0, "", true},
		{"GET", 304, -1, "", false},
		{"GET", 304, 42, "", false},
	} {
		req := &http.Request{Method: tc.method}
		r := &http.Response{
			StatusCode: tc.status, Request: req, ContentLength: tc.length, Close: tc.close,
			Header: http.Header{"Set-Cookie": {"a=1", "b=2"}},
			Body:   io.NopCloser(strings.NewReader(tc.body)),
		}
		r.ProtoMajor, r.ProtoMinor, _ = http.ParseHTTPVersion(protocol)
		if tc.length == 0 {
			r.Body = http.NoBody
		}
		if r.ProtoMajor == 1 && tc.status == 304 && tc.length < 0 {
			r.TransferEncoding = []string{"chunked"}
		}
		length := ""
		if tc.length >= 0 {
			length = strconv.FormatInt(tc.length, 10)
			r.Header.Set("Content-Length", length)
		}
		var transfer []string
		if r.ProtoMajor == 2 && tc.body != "" {
			transfer = []string{"chunked"}
			length = ""
		} else if tc.status == http.StatusNoContent {
			length = ""
		}
		var dst bytes.Buffer
		if err := writeResponse(bufio.NewWriter(&dst), r); err != nil {
			t.Fatal(err)
		}
		dst.WriteString("next")
		reader := bufio.NewReader(&dst)
		got, err := http.ReadResponse(reader, req)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(got.Body)
		got.Body.Close()
		if err != nil || string(body) != tc.body || got.Proto != "HTTP/1.1" || got.StatusCode != tc.status ||
			got.Close != tc.close || !slices.Equal(got.TransferEncoding, transfer) || len(got.Header.Values("Set-Cookie")) != 2 {
			t.Fatalf("%+v: response %+v body %q, err=%v", tc, got, body, err)
		}
		if value := got.Header.Get("Content-Length"); value != length {
			t.Fatalf("%+v: Content-Length %q, want %q", tc, value, length)
		}
		if remaining, _ := io.ReadAll(reader); string(remaining) != "next" {
			t.Fatalf("%+v: lost message boundary: %q", tc, remaining)
		}
	}
}

func TestHTTP2TrailersUseChunkedFraming(t *testing.T) {
	r := &http.Response{
		ProtoMajor: 2, StatusCode: 200, Request: &http.Request{Method: "GET"}, ContentLength: 2,
		Header:  http.Header{"Content-Length": {"2"}},
		Trailer: http.Header{"X-Complete": {"yes"}},
		Body:    io.NopCloser(strings.NewReader("ok")),
	}
	var dst bytes.Buffer
	if err := writeResponse(bufio.NewWriter(&dst), r); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(dst.String(), "Content-Length:") ||
		!strings.Contains(dst.String(), "Transfer-Encoding: chunked\r\n") ||
		!strings.HasSuffix(dst.String(), "2\r\nok\r\n0\r\nX-Complete: yes\r\n\r\n") {
		t.Fatalf("incorrect trailer framing: %q", dst.String())
	}
}

func TestHTTP2EmptyStreamFlushesBeforeTrailers(t *testing.T) {
	var dst bytes.Buffer
	r := &http.Response{
		ProtoMajor: 2, StatusCode: 200, ContentLength: 0,
		Header: http.Header{"Content-Length": {"0"}}, Trailer: http.Header{"X-Done": nil},
	}
	r.Body = io.NopCloser(bodyReadFunc(func([]byte) (int, error) {
		if !strings.HasSuffix(dst.String(), "\r\n\r\n") {
			t.Fatal("waiting for trailers before sending headers")
		}
		r.Trailer.Set("X-Done", "done")
		return 0, io.EOF
	}))
	if err := writeResponse(bufio.NewWriter(&dst), r); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(dst.String(), "Content-Length:") ||
		!strings.HasSuffix(dst.String(), "\r\n\r\n0\r\nX-Done: done\r\n\r\n") {
		t.Fatalf("incorrect trailer framing: %q", dst.String())
	}
}

type failedWrite struct{ err error }

func (w failedWrite) Write([]byte) (int, error) { return 0, w.err }

func TestWriteResponseFlushError(t *testing.T) {
	failure := errors.New("write denied")
	for _, length := range []int64{0, 1} {
		r := &http.Response{ProtoMajor: 1, ProtoMinor: 1, StatusCode: 200, ContentLength: length, Body: http.NoBody}
		if length > 0 {
			r.Body = io.NopCloser(bodyReadFunc(func([]byte) (int, error) {
				t.Fatal("read body after failed header write")
				return 0, io.EOF
			}))
		}
		if err := writeResponse(bufio.NewWriter(failedWrite{failure}), r); !errors.Is(err, failure) {
			t.Fatalf("length %d: got %v, want %v", length, err, failure)
		}
	}
}
