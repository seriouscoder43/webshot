package storage

import (
	"net/http"
	"strings"
	"uuid"

	"github.com/seriouscoder43/webshot/internal/config"
)

// DownloadURL appends the archive's object key to the public base URL.
// Replay clients fetch this URL directly without a signature.
func DownloadURL(
	c config.Config,
	_ *http.Request,
	id uuid.UUID,
) (string, error) {
	return strings.TrimRight(c.S3.PublicBaseURL, "/") + "/" + id.String() + ".wacz", nil
}
