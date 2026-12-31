//go:build integration && browserintegration

package integration

import (
	"encoding/json/v2"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestBrowserEndToEndReplay(t *testing.T) {
	j := clusterCapture(t, "test-target/responsive-page")
	if j.Result == nil {
		t.Fatalf("capture: %+v", j.Error)
	}

	var c struct {
		StorageURL string `json:"storage_url"`
	}

	if err := json.Unmarshal(
		request(
			t,
			*browserURL,
			"GET",
			"/v1/capture/"+j.Result.ID.String(),
			nil,
			200,
		),
		&c,
	); err != nil {
		t.Fatal(err)
	}

	r, err := http.NewRequestWithContext(
		t.Context(),
		"GET",
		c.StorageURL,
		nil,
	)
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
		t.Fatalf(
			"S3 replay range/CORS: %d %v",
			resp.StatusCode,
			resp.Header,
		)
	}

	out := probeReplay(t, j.Result.ID.String())
	var replay struct {
		Text        string `json:"text"`
		ImageWidths []int  `json:"imageWidths"`
	}
	if err := json.Unmarshal(out, &replay); err != nil {
		t.Fatalf("read replay probe: %v\n%s", err, out)
	}
	if strings.TrimSpace(replay.Text) != "text" || !slices.Equal(replay.ImageWidths, []int{100, 32, 100, 32}) {
		t.Fatalf("replay failed: %s", out)
	}
}
