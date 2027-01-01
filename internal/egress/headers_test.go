package egress

import (
	"bufio"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
)

// Pingora v1/common.rs and v1/server.rs. Check the framing presented
// to forward after the tunnel has parsed and normalized the fields.
func TestTunnelFraming(t *testing.T) {
	const start = "POST / HTTP/1.1\r\nHost: test-target\r\n"
	const cl = "Content-Length: "
	const te = "Transfer-Encoding: "
	for _, tc := range []struct {
		name, fields string
		length       int64
	}{
		{"none", "", 0}, {"zero", cl + "0", 0}, {"one", cl + "3", 3},
		{"large", cl + "4294967296", 4294967296},
		{"identical", cl + "3\r\ncontent-length: 3", 3},
		{"three", strings.Repeat(cl+"3\r\n", 2) + cl + "3", 3},
		{"tabs", cl + "\t3\t", 3},
		{"chunks", te + "chunked", -1},
		{"case", "transfer-encoding: CHUNKED", -1},
		{"space", te + "  chunked\t", -1},
		{"framing", te + "chunked\r\nCONTENT-LENGTH: 3", -1},
		{"reverse", "content-length: 3\r\nTRANSFER-ENCODING: chunked", -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := readRequest(bufio.NewReader(strings.NewReader(start + tc.fields + "\r\n\r\n")))
			if err != nil && (tc.name == "framing" || tc.name == "reverse") {
				return // These combinations can also be rejected outright.
			}
			if err != nil {
				t.Fatal(err)
			}
			defer r.Body.Close()
			if r.ContentLength != tc.length {
				t.Fatalf("length %d, want %d", r.ContentLength, tc.length)
			}
			if tc.length < 0 && (!slices.Equal(r.TransferEncoding, []string{"chunked"}) || r.Header.Get("Content-Length") != "") {
				t.Errorf("framing %v, headers %v", r.TransferEncoding, r.Header)
			}
			if tc.length >= 0 && len(r.TransferEncoding) != 0 {
				t.Errorf("unexpected transfer encoding %v", r.TransferEncoding)
			}
		})
	}
	for _, tc := range []struct{ name, fields string }{
		{"negative", cl + "-1"}, {"float", cl + "1.5"}, {"prefix", cl + "+3"}, {"alpha", cl + "abc"},
		{"mixed", cl + "3abc"}, {"empty", cl}, {"blank", cl + "  "},
		{"overflow", cl + "18446744073709551616"},
		{"different", cl + "3\r\n" + cl + "4"}, {"list", cl + "3,4"},
		{"trailing", cl + "3,"}, {"mixedList", cl + "3, 3\r\n" + cl + "4"},
		{"identity", te + "identity"}, {"emptyEncoding", te}, {"spaceEncoding", te + "  "},
		{"notLast", te + "chunked, gzip"}, {"last", te + "gzip, chunked"},
		{"leadingComma", te + ", chunked"}, {"trailingComma", te + "chunked,"},
		{"twoCommas", te + "chunked,,"}, {"twoFields", te + "gzip\r\n" + te + "chunked"},
		{"threeFields", te + "gzip\r\n" + te + "identity\r\n" + te + "chunked"},
		{"listLast", te + "gzip\r\n" + te + "identity, chunked"},
		{"spaceLast", te + "gzip\r\n" + te + "  chunked  "},
		{"noChunk", te + "gzip\r\n" + te + "identity"},
		{"chunkFirst", te + "chunked\r\n" + te + "gzip"},
		{"badList", te + "identity\r\n" + te + "chunked, gzip"},
		{"trailingField", te + "gzip\r\n" + te + "chunked,"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if req, err := readRequest(bufio.NewReader(strings.NewReader(start + tc.fields + "\r\n\r\n"))); err == nil {
				req.Body.Close()
				t.Errorf("accepted unsupported framing %q", tc.fields)
			}
		})
	}
	// RFC 9110 section 8.6 permits either rejecting a comma list of identical
	// lengths or reducing it to a single value.
	t.Run("identicalList", func(t *testing.T) {
		for _, v := range []string{"3,3", "3, 3", "3, 3\r\nContent-Length: 3"} {
			req, err := readRequest(bufio.NewReader(strings.NewReader(start + cl + v + "\r\n\r\nabc")))
			if err != nil {
				continue
			}
			b, err := io.ReadAll(req.Body)
			req.Body.Close()
			if err != nil || string(b) != "abc" || req.ContentLength != 3 || !slices.Equal(req.Header.Values("Content-Length"), []string{"3"}) {
				t.Errorf("invalid length normalization for %q", v)
			}
		}
	})
	// Pingora test_te_and_cl_disables_keepalive. The tunnel uses
	// Request.Close to decide when to end a completed exchange.
	t.Run("close", func(t *testing.T) {
		wire := start + te + "chunked\r\n" + cl + "3\r\n\r\n3\r\nabc\r\n0\r\n\r\n"
		req, err := readRequest(bufio.NewReader(strings.NewReader(wire)))
		if err != nil {
			return // RFC 9112 section 6.1 also permits rejection.
		}
		defer req.Body.Close()
		if !req.Close {
			t.Error("request with both framing fields left the tunnel eligible for reuse")
		}
	})
}

// Capture all Connection values before deleting fields, including when
// the first value names Connection itself (Pingora proxy_common.rs).
func TestConnectionFields(t *testing.T) {
	h := http.Header{"Connection": {"Connection, X-Hop", " keep-alive,\tx-next ", "x-hop"}, "X-Hop": {"a", "b"}, "X-Next": {"private"}, "X-Hop-Extra": {"keep"}}
	for _, k := range []string{"Proxy-Connection", "Proxy-Authorization", "Proxy-Authenticate", "Keep-Alive", "TE", "Trailer", "Transfer-Encoding", "Upgrade"} {
		h.Add(k, "local")
	}
	stripHopHeaders(h)
	if len(h) != 1 || h.Get("X-Hop-Extra") != "keep" {
		t.Fatalf("remaining headers %v", h)
	}
}

func TestTrailerFields(t *testing.T) {
	h := http.Header{"Connection": {"X-Local", "X-Other"}}
	fields := http.Header{"X-End": nil, "X-Local": nil, "Content-Length": nil, "Upgrade": nil}
	b := withTrailers(io.NopCloser(bodyReadFunc(func([]byte) (int, error) {
		fields.Add("X-End", "one")
		fields.Add("x-end", "two")
		fields.Add("X-Late", "ok")
		for _, k := range []string{"X-Local", "X-Other", "Upgrade", "Trailer", "Content-Length", "Transfer-Encoding", "Host", "Connection", "Proxy-Authorization"} {
			fields.Add(k, "local")
		}
		return 0, io.EOF
	})), &fields, h)
	stripHopHeaders(h)
	if _, ok := fields["X-End"]; !ok || len(fields) != 1 {
		t.Fatalf("initial declaration %v", fields)
	}
	if _, err := io.Copy(io.Discard, b); err != nil {
		t.Fatal(err)
	}
	if len(fields) != 2 || fields.Get("X-Late") != "ok" || !slices.Equal(fields.Values("X-End"), []string{"one", "two"}) {
		t.Errorf("final trailers %v", fields)
	}
}
