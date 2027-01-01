package egress

import (
	"bufio"
	"fmt"
	"io"
	"maps"
	"net/http"
)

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
