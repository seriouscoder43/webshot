package capture

import (
	"encoding/json/v2"
	"testing"
	"time"
	"uuid"

	"github.com/seriouscoder43/webshot/internal/archive"
	"github.com/seriouscoder43/webshot/internal/config"
)

func TestOptionsPreserveByteLimit(t *testing.T) {
	c := config.Defaults()
	c.SizeLimitBytes = 12345
	data, err := json.Marshal(OptionsFrom(c))
	if err != nil {
		t.Fatal(err)
	}

	var options Options

	if err := json.Unmarshal(data, &options, json.RejectUnknownMembers(true)); err != nil {
		t.Fatal(err)
	}

	if got := options.Config().SizeLimitBytes; got != c.SizeLimitBytes {
		t.Fatalf("worker limit = %d, want %d bytes", got, c.SizeLimitBytes)
	}

	var fields map[string]any

	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}

	if _, ok := fields["size_limit_bytes"]; !ok {
		t.Fatal("worker protocol omitted the byte limit")
	}
}

func TestWorkerBodyByteLimit(t *testing.T) {
	c := config.Defaults()
	c.SizeLimitBytes = 3
	r := Result{
		Exchange: archive.Exchange{
			SeedURL: "https://example.org",
			PageID:  uuid.New().String(),
			Main: archive.Response{
				URL:  "https://example.org",
				Body: []byte("abc"),
			},
		},
	}

	if err := Validate(r, c); err != nil {
		t.Fatalf("rejected body at byte limit: %v", err)
	}

	r.Exchange.Main.Body = []byte("abcd")

	if err := Validate(r, c); err == nil {
		t.Fatal("accepted body one byte over limit")
	}
}

func TestRejectWorkerArchiveInjection(t *testing.T) {
	for _, mutate := range []func(*archive.Response){
		func(r *archive.Response) {
			r.URL = "https://example.org/\r\nWARC-Type: request"
		},
		func(r *archive.Response) {
			r.Method = "GET\r\nX: injected"
		},
		func(r *archive.Response) {
			r.StatusText = "OK\r\nX: injected"
		},
		func(r *archive.Response) {
			r.Headers["x-test"] = "injected\nvalue"
		},
		func(r *archive.Response) {
			r.Body = make([]byte, 2<<20)
		},
	} {
		c := config.Defaults()
		c.SizeLimitBytes = 1 << 20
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
