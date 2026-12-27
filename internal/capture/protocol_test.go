package capture

import (
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/seriouscoder43/webshot/internal/archive"
	"github.com/seriouscoder43/webshot/internal/config"
	"github.com/seriouscoder43/webshot/internal/link"
)

func TestMain(m *testing.M) {
	if err := link.Init(config.Defaults().URLBytesMax); err != nil {
		panic(err)
	}

	m.Run()
}

type resultBody struct {
	io.Reader
	ready atomic.Bool
}

func (b *resultBody) Read(p []byte) (int, error) {
	if !b.ready.Load() {
		return 0, errors.New("client read the result before receiving HTTP 100 Continue")
	}
	return b.Reader.Read(p)
}

func TestResultWaitsForContinue(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Expect") != "100-continue" {
			t.Error("result submission omitted Expect header")
		}
		b, err := io.ReadAll(req.Body)
		if err != nil || string(b) != "result" {
			t.Errorf("received %q: %v", b, err)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	client, err := NewClient(server.URL, "token")
	if err != nil {
		t.Fatal(err)
	}
	defer client.HTTP.CloseIdleConnections()
	body := &resultBody{Reader: strings.NewReader("result")}
	ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
		Got100Continue: func() { body.ready.Store(true) },
	})
	resp, err := client.Request(ctx, http.MethodPut, "/v1/result", body)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
}

func TestAssignmentPreservesByteLimits(t *testing.T) {
	c := config.Defaults()
	c.URLBytesMax = 4096
	c.Crawler.SizeLimitBytes = 12345
	data, err := json.Marshal(Assignment{Options: OptionsFrom(c)})
	if err != nil {
		t.Fatal(err)
	}

	var assignment Assignment

	if err := json.Unmarshal(data, &assignment, json.RejectUnknownMembers(true)); err != nil {
		t.Fatal(err)
	}

	settings := assignment.Options.Config()
	if settings.URLBytesMax != c.URLBytesMax {
		t.Fatalf("captured URL limit = %d, want %d bytes", settings.URLBytesMax, c.URLBytesMax)
	}

	if settings.Crawler.SizeLimitBytes != c.Crawler.SizeLimitBytes {
		t.Fatalf("capture size limit = %d, want %d bytes", settings.Crawler.SizeLimitBytes, c.Crawler.SizeLimitBytes)
	}

	var fields struct {
		Options map[string]any `json:"options"`
	}

	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}

	if _, ok := fields.Options["size_limit_bytes"]; !ok {
		t.Fatal("capture assignment omitted size_limit_bytes")
	}
}

func TestResponseBodySizeLimit(t *testing.T) {
	c := config.Defaults()
	c.Crawler.SizeLimitBytes = 3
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

	if err := Validate(r, c); !errors.Is(err, ErrSizeLimit) {
		t.Fatalf("body over limit lost size reason: %v", err)
	}
}

func TestSubmissionStartupValidation(t *testing.T) {
	c := config.Defaults()
	c.HTTPSOnly = false
	start := BrowserStartup{Chromium: .6, Devtools: .1}
	failed := Result{ErrorCode: "navigation_failed", Error: "navigation: HTTP 503"}
	for _, runs := range [][]BrowserStartup{nil, {start}, {start, start}} {
		failed.Startups = runs
		if err := ValidateSubmission(failed, c); err != nil {
			t.Errorf("rejected %d completed startups: %v", len(runs), err)
		}
	}
	c.HTTPSOnly = true
	if ValidateSubmission(failed, c) == nil {
		t.Error("accepted HTTP retry with HTTPS only")
	}
	c.HTTPSOnly = false
	for _, runs := range [][]BrowserStartup{
		{start, start, start},
		{start, {}},
		{{Chromium: -1, Devtools: .1}},
		{{Chromium: .6, Devtools: -1}},
		{{Chromium: c.Crawler.RunTimeout.Seconds(), Devtools: .1}},
	} {
		failed.Startups = runs
		if ValidateSubmission(failed, c) == nil {
			t.Errorf("accepted invalid timings %+v", runs)
		}
	}
}

func TestRejectArchiveInjectionInAttemptResult(t *testing.T) {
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
		c.Crawler.SizeLimitBytes = 1 << 20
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
			t.Fatal("accepted an invalid response in the attempt result")
		}
	}

	for _, tc := range []struct {
		code, detail, message string
		valid                 bool
	}{
		{"timeout", "secret endpoint", "capture timed out", true},
		{"memory_limit", "private container ID", "capture exceeded RAM limit", true},
		{"size_limit", "private path", "capture size limit exceeded", true},
		{"navigation_failed", "navigation: net::ERR_CONNECTION_REFUSED", "navigation: net::ERR_CONNECTION_REFUSED", true},
		{"navigation_failed", "navigation: HTTP 502", "navigation: HTTP 502", true},
		{"navigation_failed", "navigation: net::ERR_SECRET_TOKEN", "page navigation failed", true},
		{"navigation_failed", "navigation: HTTP 404\npassword", "page navigation failed", true},
		{"crawler_failed", "https://user:password@private.internal/?token=secret", "capture failed", true},
		{"unknown", "error", "", false},
		{"timeout", "", "", false},
		{"", "error", "", false},
		{"timeout", strings.Repeat("x", 4097), "", false},
	} {
		r := Result{ErrorCode: tc.code, Error: tc.detail}
		if err := Validate(r, config.Defaults()); (err == nil) != tc.valid {
			t.Fatalf("code %q validation: %v", tc.code, err)
		}

		if tc.valid {
			message, _ := FailureMessage(tc.code, tc.detail)
			if message != tc.message || !SafeFailureMessage(message) {
				t.Fatalf("code %q public message: %q", tc.code, message)
			}
		}
	}
}
