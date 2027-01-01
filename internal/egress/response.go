package egress

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptrace"
	"net/textproto"
	"strings"
	"sync"

	"golang.org/x/net/http/httpguts"
)

// Once Got1xxResponse is installed, the transport leaves bounding the
// informational responses to us. Serialize them with the upload's 100 and
// detach the client before returning, even if a trace hook runs late.
func roundTrip(t *http.Transport, r *http.Request, upload *uploadBody, client io.Writer) (*http.Response, error) {
	mu := new(sync.Mutex)
	trace := &httptrace.ClientTrace{}
	if upload != nil {
		trace.GotConn = upload.gotConn
		defer upload.detach()
		mu = &upload.continueMu
	}
	remaining := t.MaxResponseHeaderBytes
	trace.Got1xxResponse = func(code int, fields textproto.MIMEHeader) error {
		mu.Lock()
		defer mu.Unlock()
		remaining -= 32
		for k, values := range fields {
			for _, v := range values {
				remaining -= int64(len(k) + len(v) + 4)
			}
		}
		if remaining < 0 || code == http.StatusSwitchingProtocols {
			return errors.New("invalid informational response")
		}
		// The first upload read sends 100 only if the client expects it.
		if client == nil || code == http.StatusContinue || !r.ProtoAtLeast(1, 1) {
			return nil
		}
		h := http.Header(fields)
		if err := normalizeResponseFields(h); err != nil {
			return err
		}
		stripHopHeaders(h)
		h.Del("Content-Length")
		return writeInterim(client, code, h)
	}
	resp, err := t.RoundTrip(r.WithContext(httptrace.WithClientTrace(r.Context(), trace)))
	mu.Lock()
	client = nil
	if upload != nil {
		upload.continueTo = nil
	}
	mu.Unlock()
	return resp, err
}

func writeInterim(client io.Writer, code int, h http.Header) error {
	if w, ok := client.(http.ResponseWriter); ok {
		header := w.Header()
		maps.Copy(header, h)
		w.WriteHeader(code)
		clear(header)
		return nil
	}
	return writeBodyless(bufio.NewWriter(client), &http.Response{StatusCode: code, Header: h})
}

func validateResponse(resp *http.Response) error {
	if resp.StatusCode < 200 || resp.StatusCode > 599 {
		return errors.New("invalid origin status")
	}
	switch resp.Proto {
	case "HTTP/1.0", "HTTP/1.1":
	case "HTTP/2.0":
		if resp.TLS == nil || resp.TLS.NegotiatedProtocol != "h2" {
			return errors.New("unexpected HTTP/2 response")
		}
	default:
		return errors.New("invalid origin protocol")
	}
	return normalizeResponseFields(resp.Header)
}

// Remove whitespace before the colon on origin fields before filtering
// hop headers. Never introduce framing that the transport didn't parse.
func normalizeResponseFields(h http.Header) error {
	for k, values := range h {
		name := strings.TrimRight(k, " \t")
		if !httpguts.ValidHeaderFieldName(name) {
			return errors.New("invalid origin header name")
		}
		if name == k {
			continue
		}
		name = http.CanonicalHeaderKey(name)
		switch name {
		case "Content-Length", "Transfer-Encoding", "Trailer":
			return errors.New("invalid origin framing")
		}
		delete(h, k)
		h[name] = append(h[name], values...)
	}
	return nil
}

func writePlainResponse(w http.ResponseWriter, resp *http.Response, body io.Reader) error {
	header := w.Header()
	maps.Copy(header, resp.Header)
	for k := range resp.Trailer {
		header.Add("Trailer", k)
	}
	w.WriteHeader(resp.StatusCode)

	// Flush headers before waiting for a body and stream each chunk as it
	// arrives. Hide ReadFrom so net/http cannot buffer a partial event.
	reader := flushingReader{body, http.NewResponseController(w).Flush}
	if _, err := io.Copy(struct{ io.Writer }{w}, reader); err != nil {
		return err
	}
	for k, values := range resp.Trailer {
		header[http.TrailerPrefix+k] = values
	}
	return nil
}

// writeResponse owns the upstream body. Response.Write closes its body
// during copying, but may return earlier on a header error. Give it a
// non-closing reader so HTTP/2 flow credit is returned exactly once.
func writeResponse(w *bufio.Writer, resp *http.Response) error {
	if resp.Body != nil {
		defer resp.Body.Close()
	}

	if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotModified ||
		(resp.Request != nil && resp.Request.Method == http.MethodHead) {
		return writeBodyless(w, resp)
	}

	if resp.ProtoMajor == 2 {
		resp.Proto, resp.ProtoMajor, resp.ProtoMinor = "HTTP/1.1", 1, 1
		// An open HTTP/2 stream can end with unannounced trailers even
		// with a known length. Use chunked framing from the start. A
		// zero length would make Response.Write read before sending headers.
		if resp.Body != nil && resp.Body != http.NoBody {
			resp.ContentLength = -1
			resp.TransferEncoding = []string{"chunked"}
		}
	} else if resp.ContentLength < 0 && len(resp.TransferEncoding) == 0 {
		// The client needs EOF to delimit this HTTP/1.x response.
		resp.Close = true
	}

	if resp.Body != nil {
		var body io.Reader = resp.Body
		if resp.ContentLength != 0 {
			body = flushingReader{body, w.Flush}
		}
		resp.Body = io.NopCloser(body)
	}

	// Hide ReadFrom. It would lend the buffer to Read while Read flushes it.
	if err := resp.Write(struct{ io.Writer }{w}); err != nil {
		return err
	}
	return w.Flush()
}

// HEAD and 304 may describe a representation with a nonzero length but
// have no body. Response.Write would try to copy that many bytes for a
// 304, or force a connection close for a HEAD without a length.
func writeBodyless(w *bufio.Writer, resp *http.Response) error {
	resp.Header.Del("Transfer-Encoding")
	if resp.StatusCode == http.StatusNoContent {
		resp.Header.Del("Content-Length")
	} else if resp.ContentLength > 0 {
		resp.Header.Set("Content-Length", fmt.Sprint(resp.ContentLength))
	}
	if resp.Close {
		resp.Header.Set("Connection", "close")
	}
	if _, err := fmt.Fprintf(w, "HTTP/1.1 %03d %s\r\n", resp.StatusCode, http.StatusText(resp.StatusCode)); err != nil {
		return err
	}
	if err := resp.Header.Write(w); err != nil {
		return err
	}
	if _, err := w.WriteString("\r\n"); err != nil {
		return err
	}
	return w.Flush()
}

type flushingReader struct {
	io.Reader
	flush func() error
}

// Deliver headers and each chunk before waiting for more upstream data.
func (b flushingReader) Read(p []byte) (int, error) {
	if err := b.flush(); err != nil {
		return 0, err
	}
	return b.Reader.Read(p)
}
