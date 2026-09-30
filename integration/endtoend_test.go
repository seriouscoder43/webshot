//go:build integration && browserintegration

package integration

import (
	"bytes"
	"encoding/json/v2"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestBrowserEndToEndReplay(t *testing.T) {
	j := clusterCapture(t, "test-target/with-subresource")
	if j.Result == nil {
		t.Fatalf("capture: %+v", j.Error)
	}
	var c struct {
		StorageURL string `json:"storage_url"`
	}
	if err := json.Unmarshal(request(t, *browserURL, "GET", "/v1/capture/"+j.Result.ID.String(), nil, 200), &c); err != nil {
		t.Fatal(err)
	}
	r, err := http.NewRequestWithContext(t.Context(), "GET", c.StorageURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Range", "bytes=0-3")
	r.Header.Set("Origin", *browserURL)
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 206 || resp.Header.Get("Access-Control-Allow-Origin") == "" {
		t.Fatalf("S3 replay range/CORS: %d %v", resp.StatusCode, resp.Header)
	}
	cmd := exec.CommandContext(t.Context(), "../scripts/replay-test.sh", j.Result.ID.String())
	cmd.Dir = "."
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("isolated replay: %v", err)
	}
	if !bytes.Contains(out, []byte(`"text"`)) || strings.Contains(string(out), "Sorry, the page") {
		t.Fatalf("replay failed: %s", out)
	}
}
