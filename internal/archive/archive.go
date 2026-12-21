// Package archive creates replayable WACZ files with independently compressed WARC records.
package archive

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"uuid"

	"github.com/seriouscoder43/webshot/internal/link"
)

// Response holds one captured response for replay. The crawler normalizes
// header names to lowercase and stores decoded body bytes.
type Response struct {
	URL          string
	Method       string
	Status       int64
	StatusText   string
	Headers      map[string]string
	Body         []byte
	Time         time.Time
	ResourceType string
}

// Exchange keeps the initial URL, final document, and redirect responses
// together with the page's subresources.
type Exchange struct {
	SeedURL   string
	PageID    string
	Title     string
	Main      Response
	Redirects []Response
	Resources []Response
}

type Result struct {
	WACZ      []byte
	Hash      []byte
	ReplayURL string
}

func digest(b []byte) []byte {
	v := sha256.Sum256(b)

	return v[:]
}

func hexDigest(b []byte) string {
	return hex.EncodeToString(digest(b))
}

// ContentHash computes the database deduplication key from selected response
// fields. The main document contributes URL, status, content type, and body.
// Redirects use URL, status, and Location. Subresources contribute the same
// fields as the main document plus method and resource type.
func ContentHash(e Exchange) []byte {
	item := func(kind string, parts ...string) []byte {
		var b bytes.Buffer
		b.WriteString("webshot.capture_hash.item")
		b.WriteString(kind)

		// Hash each field to give the item fixed-width field boundaries.
		for _, part := range parts {
			b.Write(digest([]byte(part)))
		}

		return digest(b.Bytes())
	}
	items := [][]byte{
		item(
			"main",
			e.Main.URL,
			strconv.FormatInt(e.Main.Status, 10),
			e.Main.Headers["content-type"],
			string(e.Main.Body),
		),
	}

	for _, r := range e.Redirects {
		items = append(
			items,
			item(
				"redirect",
				r.URL,
				strconv.FormatInt(r.Status, 10),
				r.Headers["location"],
			),
		)
	}

	for _, r := range e.Resources {
		m := r.Method
		if m == "" {
			m = "GET"
		}

		items = append(
			items,
			item(
				"resource",
				r.URL,
				m,
				strconv.FormatInt(r.Status, 10),
				r.ResourceType,
				r.Headers["content-type"],
				string(r.Body),
			),
		)
	}

	// Sort item digests so event ordering has no effect on the key. Repeated
	// responses still contribute one item each.
	slices.SortFunc(items, bytes.Compare)
	var b bytes.Buffer
	b.WriteString("webshot.capture_hash")

	for _, i := range items {
		b.Write(i)
	}

	return digest(b.Bytes())
}

func jsonBytes(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}

	return b
}

func mime(r Response) string {
	if m := r.Headers["content-type"]; m != "" {
		return m
	}

	return "application/octet-stream"
}

func timestamp(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

func surt(hostname, port, target string) string {
	h := strings.Split(hostname, ".")
	slices.Reverse(h)
	host := strings.Join(h, ",")

	if port != "" {
		host += ":" + port
	}

	return host + ")" + target
}

func record(
	kind, target, date, id, pageID, resourceType, contentType string,
	payload []byte,
	concurrent string,
) []byte {
	var b bytes.Buffer
	fmt.Fprintf(
		&b,
		"WARC/1.1\r\nWARC-Type: %s\r\nWARC-Target-URI: %s\r\nWARC-Date: %s\r\nWARC-Record-ID: <%s>\r\n",
		kind,
		target,
		date,
		id,
	)

	if concurrent != "" {
		fmt.Fprintf(
			&b,
			"WARC-Concurrent-To: <%s>\r\n",
			concurrent,
		)
	}

	fmt.Fprintf(
		&b,
		"WARC-Page-ID: %s\r\n",
		pageID,
	)

	if resourceType != "" {
		fmt.Fprintf(
			&b,
			"WARC-Resource-Type: %s\r\n",
			resourceType,
		)
	}

	fmt.Fprintf(
		&b,
		"Content-Type: %s\r\nContent-Length: %d\r\n\r\n",
		contentType,
		len(payload),
	)
	b.Write(payload)
	b.WriteString("\r\n\r\n")

	return b.Bytes()
}

// A single response can contain the entire capture. Check the job deadline
// during compression and ZIP output as well as between records.
func writeChunks(ctx context.Context, w io.Writer, b []byte) error {
	for len(b) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		size := min(len(b), 64<<10)
		if _, err := w.Write(b[:size]); err != nil {
			return err
		}
		b = b[size:]
	}
	return nil
}

func gzipMember(ctx context.Context, b []byte) ([]byte, error) {
	var out bytes.Buffer
	w := gzip.NewWriter(&out)

	if err := writeChunks(ctx, w, b); err != nil {
		return nil, err
	}

	if err := w.Close(); err != nil {
		return nil, err
	}

	return out.Bytes(), nil
}

// Build packages an exchange as a range-readable WACZ. Replay starts at the
// final document URL, and page metadata retains the initial URL.
func Build(ctx context.Context, e Exchange, stdout, stderr string) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if e.PageID == "" {
		e.PageID = uuid.New().String()
	}

	// The page timestamp follows the first hop even when the initial URL redirects.
	first := e.Main.Time

	if len(e.Redirects) > 0 {
		first = e.Redirects[0].Time
	}

	// Keep the replay URL, content hash and record targets in sync without
	// changing the caller's exchange. Body bytes and headers stay shared.
	e.Redirects = slices.Clone(e.Redirects)
	e.Resources = slices.Clone(e.Resources)
	responses := make([]*Response, 0, len(e.Redirects)+1+len(e.Resources))
	for i := range e.Redirects {
		responses = append(responses, &e.Redirects[i])
	}
	responses = append(responses, &e.Main)
	for i := range e.Resources {
		responses = append(responses, &e.Resources[i])
	}
	sort.SliceStable(
		responses,
		func(i, j int) bool {
			return responses[i].Time.Before(responses[j].Time)
		},
	)
	var warc bytes.Buffer
	var lines []string
	appendRecord := func(r Response, key string, raw []byte) error {
		compressed, err := gzipMember(ctx, raw)
		if err != nil {
			return err
		}

		// CDX offsets, lengths, and record digests describe the gzip member
		// as stored in data.warc.gz. The payload digest covers the decoded body.
		index := map[string]any{
			"url":          r.URL,
			"digest":       "sha-256:" + hexDigest(r.Body),
			"mime":         mime(r),
			"filename":     "data.warc.gz",
			"offset":       warc.Len(),
			"length":       len(compressed),
			"status":       r.Status,
			"recordDigest": "sha256:" + hexDigest(compressed),
		}
		lines = append(
			lines,
			key+" "+r.Time.UTC().Format("20060102150405")+" "+
				string(jsonBytes(index)),
		)
		warc.Write(compressed)

		return nil
	}
	urls := map[string]any{}

	for _, response := range responses {
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		u, err := link.ParseRequest(response.URL)
		if err != nil {
			return Result{}, err
		}
		response.URL = u.Href()
		r := *response
		target := u.RequestURI()
		statusText := r.StatusText
		if statusText == "" {
			statusText = http.StatusText(int(r.Status))
		}

		var payload bytes.Buffer
		fmt.Fprintf(
			&payload,
			"HTTP/1.1 %d %s\r\n",
			r.Status,
			statusText,
		)
		names := make(
			[]string,
			0,
			len(r.Headers),
		)

		for n := range r.Headers {
			names = append(names, n)
		}

		slices.Sort(names)

		// The CDP body is already decoded. Drop the upstream encoding and
		// framing headers so replay can read the stored payload correctly.
		for _, n := range names {
			if n == "content-encoding" || n == "content-length" ||
				n == "transfer-encoding" {
				continue
			}

			fmt.Fprintf(
				&payload,
				"%s: %s\r\n",
				n,
				r.Headers[n],
			)
		}

		payload.WriteString("\r\n")
		payload.Write(r.Body)
		id := "urn:uuid:" + uuid.New().String()

		if err := appendRecord(
			r,
			surt(u.Host, u.Port, target),
			record(
				"response",
				r.URL,
				timestamp(r.Time),
				id,
				e.PageID,
				r.ResourceType,
				"application/http; msgtype=response",
				payload.Bytes(),
				"",
			),
		); err != nil {
			return Result{}, err
		}

		method := r.Method
		if method == "" {
			method = "GET"
		}

		// Synthesize the request from the URL and method. Its WARC-Concurrent-To
		// field links it back to the response just written.
		request := fmt.Appendf(
			nil,
			"%s %s HTTP/1.1\r\nHost: %s\r\nUser-Agent: webshotd\r\n\r\n",
			method,
			target,
			u.Authority(),
		)
		requestGZ, err := gzipMember(
			ctx,
			record(
				"request",
				r.URL,
				timestamp(r.Time),
				"urn:uuid:"+uuid.New().String(),
				e.PageID,
				r.ResourceType,
				"application/http; msgtype=request",
				request,
				id,
			),
		)
		if err != nil {
			return Result{}, err
		}

		warc.Write(requestGZ)
		info := map[string]any{
			"status": r.Status,
			"mime":   mime(r),
		}

		if r.ResourceType != "" {
			info["type"] = r.ResourceType
		}

		urls[r.URL] = info
	}

	seed := e.Main.URL
	if e.SeedURL != "" {
		u, err := link.ParseRequest(e.SeedURL)
		if err != nil {
			return Result{}, err
		}
		seed = u.Href()
	}

	pageinfo := jsonBytes(
		map[string]any{
			"pageid": e.PageID,
			"url":    seed,
			"ts":     timestamp(first),
			"urls":   urls,
			"counts": map[string]int{"jsErrors": 0},
		},
	)
	info := Response{
		URL:     "urn:pageinfo:" + seed,
		Status:  200,
		Time:    first,
		Headers: map[string]string{"content-type": "application/json"},
		Body:    pageinfo,
	}

	if err := appendRecord(
		info,
		info.URL,
		record(
			"resource",
			info.URL,
			timestamp(first),
			"urn:uuid:"+uuid.New().String(),
			e.PageID,
			"pageinfo",
			"application/json",
			pageinfo,
			"",
		),
	); err != nil {
		return Result{}, err
	}

	// CDX lookup order is SURT key then timestamp, independent of WARC order.
	slices.Sort(lines)
	cdx := []byte(strings.Join(lines, "\n") + "\n")
	loadState := 0

	if e.Main.Status >= 200 && e.Main.Status < 400 {
		loadState = 2
	}

	page := map[string]any{
		"id":        e.PageID,
		"url":       e.Main.URL,
		"title":     e.Title,
		"ts":        timestamp(first),
		"loadState": loadState,
		"mime":      mime(e.Main),
		"seed":      true,
		"status":    e.Main.Status,
		"depth":     0,
	}
	pages := append(
		jsonBytes(
			map[string]any{
				"format":  "json-pages-1.0",
				"id":      "pages",
				"title":   "All Pages",
				"hasText": false,
			},
		),
		'\n',
	)
	pages = append(pages, jsonBytes(page)...)
	pages = append(pages, '\n')
	files := []struct {
		name string
		body []byte
	}{
		{
			"pages/pages.jsonl",
			pages,
		},
		{
			"archive/data.warc.gz",
			warc.Bytes(),
		},
		{
			"indexes/index.cdx",
			cdx,
		},
	}
	resources := make(
		[]map[string]any,
		0,
		len(files),
	)

	for _, f := range files {
		parts := strings.Split(f.name, "/")
		resources = append(
			resources,
			map[string]any{
				"name":  parts[len(parts)-1],
				"path":  f.name,
				"hash":  "sha256:" + hexDigest(f.body),
				"bytes": len(f.body),
			},
		)
	}

	now := timestamp(time.Now())
	metadata := jsonBytes(
		map[string]any{
			"profile":      "data-package",
			"resources":    resources,
			"wacz_version": "1.1.1",
			"title":        seed,
			"software":     "webshotd",
			"created":      now,
			"modified":     now,
		},
	)
	files = append(
		files,
		struct {
			name string
			body []byte
		}{
			"datapackage.json",
			metadata,
		},
		struct {
			name string
			body []byte
		}{
			"logs/stdout.log",
			[]byte(stdout),
		},
		struct {
			name string
			body []byte
		}{
			"logs/stderr.log",
			[]byte(stderr),
		},
	)
	var out bytes.Buffer
	z := zip.NewWriter(&out)

	// Store ZIP entries uncompressed so replay can fetch indexed WARC members
	// by byte range without inflating the entire archive entry.
	for _, f := range files {
		w, err := z.CreateHeader(
			&zip.FileHeader{
				Name:   f.name,
				Method: zip.Store,
			},
		)
		if err != nil {
			return Result{}, err
		}

		if err = writeChunks(ctx, w, f.body); err != nil {
			return Result{}, err
		}
	}

	if err := z.Close(); err != nil {
		return Result{}, err
	}

	hash := ContentHash(e)
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	return Result{
		WACZ:      out.Bytes(),
		Hash:      hash,
		ReplayURL: e.Main.URL,
	}, nil
}
