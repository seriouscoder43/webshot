package storage

import (
	"net/http"
	"strings"
	"uuid"

	"github.com/seriouscoder43/webshot/internal/config"
)

// DownloadURL uses the explicit public object-storage origin. Request headers
// cannot change the origin embedded in an archive download or replay URL.
func DownloadURL(
	c config.Config,
	_ *http.Request,
	id uuid.UUID,
) (string, error) {
	return strings.TrimRight(c.S3.PublicBaseURL, "/") + "/" + id.String() + ".wacz", nil
}
