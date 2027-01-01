package egress

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
)

// Pingora's HTTP/1 body and pipeline tests vary how much of a request
// arrives with its headers. Force every split, including inside the
// terminator, then verify the next message on the very same reader.
func TestTunnelMessageBoundaries(t *testing.T) {
	const next = "GET /next?q=%2F HTTP/1.1\r\nHost: test-target\r\n\r\n"
	for _, tc := range []struct {
		name, fields, wire, want string
	}{
		{"absent", "", "", ""},
		{"zero", "Content-Length: 0\r\n", "", ""},
		{"fixed", "Content-Length: 5\r\n", "a\r\nbc", "a\r\nbc"},
		{"emptyChunk", "Transfer-Encoding: chunked\r\n", "0\r\n\r\n", ""},
		{"extensions", "Transfer-Encoding: chunked\r\n", "a;lang=en\r\n0123456789\r\n2\r\nab\r\n0;last\r\n\r\n", "0123456789ab"},
		{"trailers", "Transfer-Encoding: chunked\r\nTrailer: X-End\r\n", "2\r\nab\r\n1\r\nc\r\n0\r\nX-End: a\r\nx-end: b\r\nX-Late: yes\r\n\r\n", "abc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := "POST /a%20b HTTP/1.1\r\nHost: test-target\r\n" + tc.fields + "\r\n" + tc.wire
			both := first + next
			for i := 0; i <= len(both); i++ {
				r := bufio.NewReader(io.MultiReader(strings.NewReader(both[:i]), strings.NewReader(both[i:])))
				req, err := readRequest(r)
				if err != nil || req.RequestURI != "/a%20b" {
					t.Fatalf("split %d, first request %v, %v", i, req, err)
				}
				body, err := io.ReadAll(req.Body)
				if err != nil || string(body) != tc.want {
					t.Fatalf("split %d, body %q, %v", i, body, err)
				}
				if tc.name == "trailers" && (!slices.Equal(req.Trailer.Values("X-End"), []string{"a", "b"}) || req.Trailer.Get("X-Late") != "yes") {
					t.Fatalf("split %d, trailers %v", i, req.Trailer)
				}
				if n, err := req.Body.Read(make([]byte, 1)); n != 0 || err != io.EOF {
					t.Fatalf("split %d, read after end = %d, %v", i, n, err)
				}
				req.Body.Close()
				second, err := readRequest(r)
				if err != nil || second.RequestURI != "/next?q=%2F" || second.Body != http.NoBody {
					t.Fatalf("split %d, next request %v, %v", i, second, err)
				}
				second.Body.Close()
			}
		})
	}
}

func TestTunnelHeaderBoundary(t *testing.T) {
	const head = "GET / HTTP/1.1\r\nHost: test-target\r\nX-Pad: "
	const end = "\r\n\r\n"
	for _, size := range []int{maxTunnelHeader - 1, maxTunnelHeader, maxTunnelHeader + 1} {
		wire := head + strings.Repeat("x", size-len(head)-len(end)) + end
		r := bufio.NewReaderSize(io.MultiReader(strings.NewReader(wire[:size-1]), strings.NewReader("\nGET /next")), maxTunnelHeader+1)
		req, err := readRequest(r)
		if size > maxTunnelHeader {
			if err == nil {
				t.Fatalf("accepted %d header bytes", size)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%d header bytes: %v", size, err)
		}
		req.Body.Close()
		if b, _ := r.Peek(4); string(b) != "GET " {
			t.Fatalf("lost next request at size %d", size)
		}
	}
}

// Exercise the tunnel reader with Hyper's early EOF and broken chunk
// cases. A body that cannot be completed must never look like a clean EOF.
func TestTunnelIncompleteRequest(t *testing.T) {
	const head = "POST / HTTP/1.1\r\nHost: test-target\r\n"
	const chunks = head + "Transfer-Encoding: chunked\r\n\r\n"
	for _, tc := range []struct{ name, wire string }{
		{"idle", ""}, {"partialHead", head}, {"badMethod", "BAD METHOD / HTTP/1.1\r\n\r\n"},
		{"fixed", head + "Content-Length: 5\r\n\r\nabc"},
		{"size", chunks + "a"}, {"sizeEnd", chunks + "1\r"},
		{"missingSize", chunks + "\r\n\r\n"},
		{"overflow", chunks + "10000000000000000\r\n"},
		{"largeSize", chunks + "ffffffffffffffff\r\n"},
		{"longExtension", chunks + "1;" + strings.Repeat("x", 9000) + "\r\nx\r\n0\r\n\r\n"},
		{"data", chunks + "3\r\nab"}, {"end", chunks + "1\r\na\r"},
		{"wrongEnd", chunks + "1\r\na!\n0\r\n\r\n"},
		{"second", chunks + "1\r\na\r\nq\r\n"},
		{"missingZero", chunks + "1\r\na\r\n"},
		{"last", chunks + "0\r\n\r"}, {"trailer", chunks + "0\r\nX: a\r\n"},
		{"trailerLine", chunks + "0\r\nbad\r\n\r\n"},
		{"trailerLF", chunks + "0\r\nX: a\n\n"},
		{"trailerSize", chunks + "0\r\nX: " + strings.Repeat("x", maxTunnelHeader+1) + "\r\n\r\n"},
		{"trailerCount", chunks + "0\r\n" + strings.Repeat("X: x\r\n", 12000) + "\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := bufio.NewReaderSize(iotest.OneByteReader(strings.NewReader(tc.wire)), maxTunnelHeader+1)
			req, err := readRequest(r)
			if err == nil {
				_, err = io.Copy(io.Discard, req.Body)
				req.Body.Close()
			}
			if err == nil {
				t.Fatal("incomplete request accepted")
			}
		})
	}
}

// Vary the point at which the input stops in each framing mode, as
// in Pingora's body reader tests. The last byte belongs to the message.
func TestTunnelTruncation(t *testing.T) {
	for _, fields := range []string{"Content-Length: 6\r\n\r\nabcdef", "Transfer-Encoding: chunked\r\n\r\n3\r\nabc\r\n3\r\ndef\r\n0\r\nX-End: yes\r\n\r\n"} {
		input := "POST / HTTP/1.1\r\nHost: test-target\r\n" + fields
		for i := 0; i < len(input); i++ {
			for _, end := range []error{io.EOF, io.ErrClosedPipe} {
				r := bufio.NewReader(io.MultiReader(strings.NewReader(input[:i]), iotest.ErrReader(end)))
				req, err := readRequest(r)
				if err == nil {
					_, err = io.ReadAll(req.Body)
					req.Body.Close()
				}
				if err == nil {
					t.Fatalf("accepted %q before %v", input[:i], end)
				}
			}
		}
	}
}

type countedBody struct {
	io.Reader
	closes int
}

func (b *countedBody) Close() error { b.closes++; return nil }

// A read may return the last bytes and an error together. No successful
// terminator or trailers may follow a failed body, even if its length fit.
func TestResponseInterrupted(t *testing.T) {
	for _, tc := range []struct {
		name    string
		major   int
		length  int64
		chunked bool
	}{
		{"fixed", 1, 9, false}, {"chunked", 1, -1, true}, {"close", 1, -1, false},
		{"h2Unknown", 2, -1, false}, {"h2Short", 2, 9, false}, {"h2Exact", 2, 3, false},
	} {
		for _, together := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/together=%t", tc.name, together), func(t *testing.T) {
				var dst bytes.Buffer
				left := "abc"
				body := &countedBody{Reader: bodyReadFunc(func(p []byte) (int, error) {
					n := copy(p, left)
					left = left[n:]
					if n > 0 && !together {
						return n, nil
					}
					return n, io.ErrUnexpectedEOF
				})}
				resp := &http.Response{ProtoMajor: tc.major, ProtoMinor: 1, StatusCode: 200, Header: make(http.Header), Body: body, ContentLength: tc.length}
				if tc.chunked {
					resp.TransferEncoding = []string{"chunked"}
				}
				if tc.chunked || tc.major == 2 {
					resp.Trailer = http.Header{"X-End": {"done"}}
				}
				err := writeResponse(bufio.NewWriter(&dst), resp)
				if !errors.Is(err, io.ErrUnexpectedEOF) || body.closes != 1 {
					t.Fatalf("write returned %v, closes %d", err, body.closes)
				}
				_, wire, ok := strings.Cut(dst.String(), "\r\n\r\n")
				if !ok || strings.Contains(wire, "0\r\n\r\n") || strings.Contains(wire, "X-End:") {
					t.Fatalf("unexpected completion %q", dst.String())
				}
				if !together && !strings.Contains(wire, "abc") {
					t.Fatalf("lost flushed prefix %q", wire)
				}
			})
		}
	}
}

// Hyper's encoder ignores empty data frames. The tunnel must only
// terminate chunked output once, after the final nonempty read.
func TestResponseEmptyReads(t *testing.T) {
	for _, major := range []int{1, 2} {
		parts := []string{"", "first", "", "second", ""}
		body := &countedBody{Reader: bodyReadFunc(func(p []byte) (int, error) {
			if len(parts) == 0 {
				return 0, io.EOF
			}
			part := parts[0]
			parts = parts[1:]
			return copy(p, part), nil
		})}
		resp := &http.Response{ProtoMajor: major, ProtoMinor: 1, StatusCode: 200, ContentLength: -1, Header: make(http.Header), Body: body}
		if major == 1 {
			resp.TransferEncoding = []string{"chunked"}
		}
		var dst bytes.Buffer
		if err := writeResponse(bufio.NewWriter(&dst), resp); err != nil {
			t.Fatal(err)
		}
		_, wire, ok := strings.Cut(dst.String(), "\r\n\r\n")
		if !ok || wire != "5\r\nfirst\r\n6\r\nsecond\r\n0\r\n\r\n" || body.closes != 1 {
			t.Errorf("HTTP/%d got %q with %d closes", major, wire, body.closes)
		}
	}
}

func TestTunnelSyntax(t *testing.T) {
	for _, tc := range []struct{ name, wire string }{
		{"bareLF", "GET / HTTP/1.1\nHost: test-target\n\n"},
		{"invalidVersion", "GET / HTP/1.1\r\nHost: test-target\r\n\r\n"},
		{"extraSpaces", "GET  /  HTTP/1.1\r\nHost: test-target\r\n\r\n"},
		{"targetSpace", "GET /two words HTTP/1.1\r\nHost: test-target\r\n\r\n"},
		{"targetControl", "GET /\x01\xf0\x90\x80 HTTP/1.1\r\nHost: test-target\r\n\r\n"},
		{"targetNUL", "GET /a\x00b HTTP/1.1\r\nHost: test-target\r\n\r\n"},
		{"targetCR", "GET /a\rb HTTP/1.1\r\nHost: test-target\r\n\r\n"},
		{"targetLF", "GET /a\nb HTTP/1.1\r\nHost: test-target\r\n\r\n"},
		{"twoHosts", "GET / HTTP/1.1\r\nHost: test-target\r\nHost: test-target\r\n\r\n"},
		{"badField", "GET / HTTP/1.1\r\nHost: test-target\r\nX-Note\r\n\r\n"},
		{"fieldEnd", "POST / HTTP/1.1\r\nHost: test-target\r\nContent-Length: 3\r\r\nConnection: keep-alive\r\n\r\nabc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := readRequest(bufio.NewReader(strings.NewReader(tc.wire)))
			if err == nil {
				req.Body.Close()
				t.Errorf("accepted malformed request %q", tc.wire)
			}
		})
	}
}
