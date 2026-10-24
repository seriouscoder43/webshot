package main

import (
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"hash"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// NVD throttles its feed downloads below what vulnix's fixed request timeout
// tolerates. FKIE republishes the same NVD records daily as GitHub releases.
const nvdFeedReleases = "https://github.com/fkie-cad/nvd-json-data-feeds/releases"

var nvdFeedTag = regexp.MustCompile(`^v[0-9][0-9.-]*$`)

var downloadClient = &http.Client{Timeout: 10 * time.Minute}

// nvdFeedNames lists the feeds vulnix requests: the last five years, the
// current year and recent modifications.
func nvdFeedNames(year int) []string {
	var names []string
	for y := year - 5; y <= year; y++ {
		names = append(names, strconv.Itoa(y))
	}
	return append(names, "modified")
}

// withNVDMirror serves the current feeds in NVD's layout on loopback while run
// uses the mirror address.
func withNVDMirror(ctx context.Context, root string, run func(mirror string) error) error {
	dir, err := prepareNVDFeeds(ctx, root)
	if err != nil {
		return err
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	server := &http.Server{
		Handler:           http.FileServer(http.Dir(dir)),
		ReadHeaderTimeout: 10 * time.Second,
	}
	served := make(chan error, 1)
	go func() {
		served <- server.Serve(listener)
	}()

	runErr := run("http://" + listener.Addr().String() + "/")
	closeErr := server.Close()
	if err := <-served; !errors.Is(err, http.ErrServerClosed) {
		closeErr = errors.Join(closeErr, err)
	}
	return errors.Join(runErr, closeErr)
}

// prepareNVDFeeds converts the latest release's feeds once and removes the
// feeds of earlier releases.
func prepareNVDFeeds(ctx context.Context, root string) (string, error) {
	tag, err := latestNVDFeedRelease(ctx)
	if err != nil {
		return "", err
	}
	cache := filepath.Join(root, "build/cache/nvd")
	dir := filepath.Join(cache, tag)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}

	for _, name := range nvdFeedNames(time.Now().Year()) {
		target := filepath.Join(dir, "nvdcve-2.0-"+name+".json.gz")
		if _, err := os.Stat(target); err == nil {
			continue
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		fmt.Printf("Fetching NVD feed %s from %s\n", name, tag)
		if err := fetchNVDFeed(ctx, nvdFeedReleases+"/download/"+tag+"/CVE-"+name, target); err != nil {
			return "", fmt.Errorf("NVD feed %s: %w", name, err)
		}
	}

	entries, err := os.ReadDir(cache)
	if err != nil {
		return "", err
	}
	for _, entry := range entries {
		if entry.Name() != tag {
			if err := os.RemoveAll(filepath.Join(cache, entry.Name())); err != nil {
				return "", err
			}
		}
	}
	return dir, nil
}

// latestNVDFeedRelease reads the tag from GitHub's redirect for the latest
// release, so every feed comes from the same release.
func latestNVDFeedRelease(ctx context.Context) (string, error) {
	client := &http.Client{
		Timeout: httpClient.Timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodHead, nvdFeedReleases+"/latest", nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(r)
	if err != nil {
		return "", err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		return "", fmt.Errorf("latest NVD feed release returned HTTP %d", resp.StatusCode)
	}

	location := resp.Header.Get("Location")
	tag, ok := strings.CutPrefix(location, nvdFeedReleases+"/tag/")
	if !ok || !nvdFeedTag.MatchString(tag) {
		return "", fmt.Errorf("unexpected latest NVD feed release %q", location)
	}
	return tag, nil
}

type nvdFeedMeta struct {
	Size   int64
	SHA256 string
}

// parseNVDFeedMeta reads the size and digest of the uncompressed feed.
func parseNVDFeedMeta(data []byte) (nvdFeedMeta, error) {
	var meta nvdFeedMeta
	for line := range strings.Lines(string(data)) {
		key, value, _ := strings.Cut(strings.TrimSpace(line), ":")
		switch key {
		case "size":
			size, err := strconv.ParseInt(value, 10, 64)
			if err != nil {
				return meta, fmt.Errorf("feed size: %w", err)
			}
			meta.Size = size
		case "sha256":
			meta.SHA256 = strings.ToLower(value)
		}
	}
	if meta.Size <= 0 || len(meta.SHA256) != sha256.Size*2 {
		return meta, fmt.Errorf("incomplete feed metadata: %q", data)
	}
	return meta, nil
}

func fetchNVDFeed(ctx context.Context, address, target string) error {
	data, status, err := httpGet(ctx, address+".meta", nil)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("metadata returned HTTP %d", status)
	}
	meta, err := parseNVDFeedMeta(data)
	if err != nil {
		return err
	}

	r, err := http.NewRequestWithContext(ctx, http.MethodGet, address+".json.xz", nil)
	if err != nil {
		return err
	}
	resp, err := downloadClient.Do(r)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("feed returned HTTP %d", resp.StatusCode)
	}

	xz := exec.CommandContext(ctx, "xz", "--decompress", "--stdout")
	xz.Stdin = resp.Body
	xz.Stderr = os.Stderr
	decompressed, err := xz.StdoutPipe()
	if err != nil {
		return err
	}
	if err := xz.Start(); err != nil {
		return fmt.Errorf("xz: %w", err)
	}
	writeErr := writeNVDFeed(decompressed, meta, target)
	if err := xz.Wait(); err != nil {
		return errors.Join(writeErr, fmt.Errorf("xz: %w", err))
	}
	return writeErr
}

// writeNVDFeed verifies the uncompressed feed and atomically writes it as a
// gzip-compressed NVD feed.
func writeNVDFeed(feed io.Reader, meta nvdFeedMeta, target string) error {
	file, err := os.CreateTemp(filepath.Dir(target), ".nvd-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())

	digest := sha256.New()
	counted := &countingReader{
		reader: io.TeeReader(feed, digest),
	}
	compressed := gzip.NewWriter(file)
	convertErr := convertNVDFeed(counted, compressed)
	_, drainErr := io.Copy(io.Discard, counted)
	gzipErr := compressed.Close()
	closeErr := file.Close()
	if err := errors.Join(convertErr, drainErr, gzipErr, closeErr); err != nil {
		return err
	}

	if err := verifyNVDFeed(digest, counted.n, meta); err != nil {
		return err
	}
	return os.Rename(file.Name(), target)
}

func verifyNVDFeed(digest hash.Hash, size int64, meta nvdFeedMeta) error {
	if size != meta.Size {
		return fmt.Errorf("feed has %d bytes, metadata declares %d", size, meta.Size)
	}
	if sum := hex.EncodeToString(digest.Sum(nil)); sum != meta.SHA256 {
		return fmt.Errorf("feed sha256 %s, metadata declares %s", sum, meta.SHA256)
	}
	return nil
}

type countingReader struct {
	reader io.Reader
	n      int64
}

func (r *countingReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	r.n += int64(n)
	return n, err
}

// convertNVDFeed rewrites FKIE's {"cve_items": [CVE...]} as NVD's
// {"vulnerabilities": [{"cve": CVE}...]}.
func convertNVDFeed(in io.Reader, out io.Writer) error {
	dec := jsontext.NewDecoder(in)
	w := bufio.NewWriter(out)

	if tok, err := dec.ReadToken(); err != nil {
		return err
	} else if tok.Kind() != '{' {
		return fmt.Errorf("feed is not a JSON object")
	}
	found := false
	for dec.PeekKind() != '}' {
		name, err := dec.ReadToken()
		if err != nil {
			return err
		}
		if name.String() != "cve_items" {
			if err := dec.SkipValue(); err != nil {
				return err
			}
			continue
		}

		found = true
		if tok, err := dec.ReadToken(); err != nil {
			return err
		} else if tok.Kind() != '[' {
			return fmt.Errorf("cve_items is not an array")
		}
		w.WriteString(`{"vulnerabilities":[`)
		for i := 0; dec.PeekKind() != ']'; i++ {
			item, err := dec.ReadValue()
			if err != nil {
				return err
			}
			if item.Kind() != '{' {
				return fmt.Errorf("CVE item %d is not an object", i)
			}
			if i > 0 {
				w.WriteByte(',')
			}
			w.WriteString(`{"cve":`)
			w.Write(item)
			w.WriteByte('}')
		}
		if _, err := dec.ReadToken(); err != nil {
			return err
		}
		w.WriteString(`]}`)
	}
	if _, err := dec.ReadToken(); err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("feed has no cve_items")
	}
	return w.Flush()
}
