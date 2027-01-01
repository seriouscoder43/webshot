package egress

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net/http"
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
		ProtoMajor: 1, ProtoMinor: 1, StatusCode: 200,
		Header: http.Header{"Content-Type": {"text/plain"}},
		Body:   io.NopCloser(body), ContentLength: -1, TransferEncoding: []string{"chunked"},
	}
	if err := writeResponse(bufio.NewWriter(&dst), r); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(dst.String(), "4\r\npart\r\n0\r\n\r\n") {
		t.Fatal("missing final chunk")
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
