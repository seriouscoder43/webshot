package storage

import (
	"net/http"
	"testing"
	"uuid"

	"github.com/seriouscoder43/webshot/internal/config"
)

func TestDownloadOriginIgnoresForwardedHeaders(t *testing.T) {
	c := config.Defaults()
	c.S3.PublicBaseURL = "https://objects.example/archives/"
	r := &http.Request{
		Host: "attacker.example",
		Header: http.Header{
			"X-Forwarded-Host":  {"attacker.example"},
			"X-Forwarded-Proto": {"http"},
		},
	}
	id := uuid.New()
	got, err := DownloadURL(c, r, id)
	if err != nil || got != "https://objects.example/archives/"+id.String()+".wacz" {
		t.Fatalf("download URL: %s, %v", got, err)
	}
}
