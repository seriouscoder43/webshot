package egress

import (
	"bufio"
	"io"
	"net/http"
)

// Response.Write emits each header field in several pieces. Group them
// before TLS so each piece doesn't incur a separate traffic charge.
func writeResponse(w *bufio.Writer, resp *http.Response) error {
	// A zero-length response may be probed before its headers are written.
	if resp.ContentLength != 0 && resp.Body != nil {
		resp.Body = flushingBody{resp.Body, w}
	}

	// Hide ReadFrom. It would lend the buffer to Read while Read flushes it.
	if err := resp.Write(struct{ io.Writer }{w}); err != nil {
		return err
	}
	return w.Flush()
}

type flushingBody struct {
	io.ReadCloser
	w *bufio.Writer
}

// Deliver headers and each chunk before waiting for more upstream data.
func (b flushingBody) Read(p []byte) (int, error) {
	if err := b.w.Flush(); err != nil {
		return 0, err
	}
	return b.ReadCloser.Read(p)
}
