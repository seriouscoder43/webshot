package capture

import (
	"testing"
	"time"
	"uuid"

	"github.com/seriouscoder43/webshot/internal/archive"
	"github.com/seriouscoder43/webshot/internal/config"
)

func TestRejectWorkerArchiveInjection(t *testing.T) {
	for _, mutate := range []func(*archive.Response){
		func(r *archive.Response) { r.URL = "https://example.org/\r\nWARC-Type: request" },
		func(r *archive.Response) { r.Method = "GET\r\nX: injected" },
		func(r *archive.Response) { r.StatusText = "OK\r\nX: injected" },
		func(r *archive.Response) { r.Headers["x-test"] = "injected\nvalue" },
		func(r *archive.Response) { r.Body = make([]byte, 2<<20) },
	} {
		c := config.Defaults()
		c.SizeLimitMiB = 1
		r := Result{
			Exchange: archive.Exchange{
				SeedURL: "https://example.org",
				PageID:  uuid.New().String(),
				Main: archive.Response{
					URL:        "https://example.org",
					Method:     "GET",
					Status:     200,
					StatusText: "OK",
					Headers:    map[string]string{},
					Body:       []byte("ok"),
					Time:       time.Now(),
				},
			},
		}
		mutate(&r.Exchange.Main)
		if err := Validate(r, c); err == nil {
			t.Fatal("accepted malicious worker data")
		}
	}
}
