package storage

import (
	"net/http"
	"strings"
	"uuid"

	"github.com/seriouscoder43/webshot/internal/config"
)

// DownloadURL combines the configured public origin with the capture's object
// key. Replay clients fetch the WACZ directly from this origin.
func DownloadURL(
	c config.Config,
	_ *http.Request,
	id uuid.UUID,
) (string, error) {
	return strings.TrimRight(c.S3.PublicBaseURL, "/") + "/" + id.String() + ".wacz", nil
}
