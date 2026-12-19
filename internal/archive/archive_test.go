package archive

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

func fixture() Exchange {
	return Exchange{
		SeedURL: "https://example.com/start",
		PageID:  "page-id",
		Title:   "Example",
		Main: Response{
			URL:    "https://example.com/",
			Method: "GET",
			Status: 200,
			Headers: map[string]string{
				"content-type":     "text/html",
				"content-encoding": "gzip",
			},
			Body:         []byte("<title>Example</title>"),
			Time:         time.Unix(1700000000, 0),
			ResourceType: "Document",
		},
		Resources: []Response{
			{
				URL:          "https://example.com/asset",
				Method:       "POST",
				Status:       200,
				Headers:      map[string]string{"content-type": "text/plain"},
				Body:         []byte("payload"),
				Time:         time.Unix(1700000001, 0),
				ResourceType: "Fetch",
			},
		},
	}
}

func TestBuildCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Build(ctx, fixture(), "", ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("building a canceled job: %v", err)
	}
}

func TestWACZOffsets(t *testing.T) {
	a, err := Build(
		t.Context(),
		fixture(),
		"log",
		"",
	)
	if err != nil {
		t.Fatal(err)
	}

	z, err := zip.NewReader(bytes.NewReader(a.WACZ), int64(len(a.WACZ)))
	if err != nil {
		t.Fatal(err)
	}

	files := map[string][]byte{}

	for _, f := range z.File {
		if f.Method != zip.Store {
			t.Fatal("WACZ entries must support range access")
		}

		r, _ := f.Open()
		files[f.Name], err = io.ReadAll(r)
		r.Close()
		if err != nil {
			t.Fatal(err)
		}
	}

	for line := range strings.SplitSeq(
		strings.TrimSpace(string(files["indexes/index.cdx"])),
		"\n",
	) {
		parts := strings.SplitN(
			line,
			" ",
			3,
		)
		if len(parts) != 3 {
			t.Fatal(line)
		}

		var v struct {
			Offset       int    `json:"offset"`
			Length       int    `json:"length"`
			URL          string `json:"url"`
			RecordDigest string `json:"recordDigest"`
		}

		if err = json.Unmarshal([]byte(parts[2]), &v); err != nil {
			t.Fatal(err)
		}

		compressed := files["archive/data.warc.gz"][v.Offset : v.Offset+v.Length]
		if v.RecordDigest != "sha256:"+hexDigest(compressed) {
			t.Fatal("record digest differs")
		}

		r, err := gzip.NewReader(bytes.NewReader(compressed))
		if err != nil {
			t.Fatal(err)
		}

		raw, err := io.ReadAll(r)
		r.Close()
		if err != nil {
			t.Fatal(err)
		}

		if !bytes.Contains(raw, []byte("WARC-Target-URI: "+v.URL+"\r\n")) {
			t.Fatal("CDX offset targets wrong record")
		}
	}

	r, err := gzip.NewReader(bytes.NewReader(files["archive/data.warc.gz"]))
	if err != nil {
		t.Fatal(err)
	}

	raw, err := io.ReadAll(r)
	r.Close()
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Contains(raw, []byte("POST /asset HTTP/1.1")) {
		t.Fatal("POST method lost")
	}

	if bytes.Contains(raw, []byte("content-encoding: gzip")) {
		t.Fatal("decoded body retains encoding header")
	}
}

func TestContentIdentity(t *testing.T) {
	a := fixture()
	b := fixture()
	b.Main.Time = time.Now()
	b.PageID = "different"

	if !bytes.Equal(ContentHash(a), ContentHash(b)) {
		t.Fatal("timestamps or IDs changed the content hash")
	}

	b.Resources[0].Method = "GET"

	if bytes.Equal(ContentHash(a), ContentHash(b)) {
		t.Fatal("resource method missing from hash")
	}
}
