package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// NVD throttles its own feed downloads to a few KB/s. FKIE republishes the
// same NVD records daily as GitHub releases.
const nvdFeedReleases = "https://github.com/fkie-cad/nvd-json-data-feeds/releases"

// The release asset with the records of every year.
const nvdFeedName = "CVE-all"

var nvdFeedTag = regexp.MustCompile(`^v[0-9][0-9.-]*$`)

var downloadClient = &http.Client{Timeout: 10 * time.Minute}

// nvdFeed downloads and verifies the latest release's feed once, removes the
// feeds of earlier releases and returns the path of the compressed feed.
func nvdFeed(ctx context.Context, root string) (string, error) {
	tag, err := latestNVDFeedRelease(ctx)
	if err != nil {
		return "", err
	}
	cache := filepath.Join(root, "build/cache/nvd")
	dir := filepath.Join(cache, tag)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}

	target := filepath.Join(dir, nvdFeedName+".json.xz")
	if _, err := os.Stat(target); errors.Is(err, os.ErrNotExist) {
		fmt.Printf("Fetching NVD records from %s\n", tag)
		if err := fetchNVDFeed(ctx, nvdFeedReleases+"/download/"+tag+"/"+nvdFeedName, target); err != nil {
			return "", fmt.Errorf("NVD feed %s: %w", tag, err)
		}
	} else if err != nil {
		return "", err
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
	return target, nil
}

// latestNVDFeedRelease reads the tag from GitHub's redirect for the latest
// release.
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

// fetchNVDFeed downloads the compressed feed and keeps it only when its
// uncompressed content matches the published metadata.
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

	file, err := os.CreateTemp(filepath.Dir(target), ".nvd-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, copyErr := io.Copy(file, resp.Body)
	closeErr := file.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		return err
	}

	if err := withDecompressedFeed(ctx, file.Name(), func(feed io.Reader) error {
		return verifyNVDFeed(feed, meta)
	}); err != nil {
		return err
	}
	return os.Rename(file.Name(), target)
}

func verifyNVDFeed(feed io.Reader, meta nvdFeedMeta) error {
	digest := sha256.New()
	size, err := io.Copy(digest, feed)
	if err != nil {
		return err
	}
	if size != meta.Size {
		return fmt.Errorf("feed has %d bytes, metadata declares %d", size, meta.Size)
	}
	if sum := hex.EncodeToString(digest.Sum(nil)); sum != meta.SHA256 {
		return fmt.Errorf("feed sha256 %s, metadata declares %s", sum, meta.SHA256)
	}
	return nil
}

// withDecompressedFeed passes the feed decompressed by the Nix-pinned xz to
// read, which must consume all of it.
func withDecompressedFeed(ctx context.Context, path string, read func(io.Reader) error) error {
	xz := exec.CommandContext(
		ctx,
		"xz",
		"--decompress",
		"--stdout",
		path,
	)
	xz.Stderr = os.Stderr
	decompressed, err := xz.StdoutPipe()
	if err != nil {
		return err
	}
	if err := xz.Start(); err != nil {
		return fmt.Errorf("xz: %w", err)
	}
	readErr := read(decompressed)
	_, drainErr := io.Copy(io.Discard, decompressed)
	if err := xz.Wait(); err != nil {
		return errors.Join(readErr, drainErr, fmt.Errorf("xz: %w", err))
	}
	return errors.Join(readErr, drainErr)
}

type nvdCVE struct {
	ID             string             `json:"id"`
	VulnStatus     string             `json:"vulnStatus"`
	CVETags        []nvdCVETags       `json:"cveTags"`
	Metrics        nvdMetrics         `json:"metrics"`
	Configurations []nvdConfiguration `json:"configurations"`
}

type nvdCVETags struct {
	Tags []string `json:"tags"`
}

type nvdMetrics struct {
	V40 []nvdMetric `json:"cvssMetricV40"`
	V31 []nvdMetric `json:"cvssMetricV31"`
	V30 []nvdMetric `json:"cvssMetricV30"`
	V2  []nvdMetric `json:"cvssMetricV2"`
}

type nvdMetric struct {
	Type     string `json:"type"`
	CVSSData struct {
		BaseScore float64 `json:"baseScore"`
	} `json:"cvssData"`
}

// score returns the highest CVSS v3 base score, or of the newest other CVSS
// version when there is no v3 score.
func (m nvdMetrics) score() (float64, bool) {
	for _, metrics := range [][]nvdMetric{
		slices.Concat(m.V31, m.V30),
		m.V40,
		m.V2,
	} {
		if len(metrics) == 0 {
			continue
		}
		best := 0.0
		for _, metric := range metrics {
			best = max(best, metric.CVSSData.BaseScore)
		}
		return best, true
	}
	return 0, false
}

type nvdConfiguration struct {
	Nodes []nvdNode `json:"nodes"`
}

type nvdNode struct {
	Negate   bool          `json:"negate"`
	CPEMatch []nvdCPEMatch `json:"cpeMatch"`
}

type nvdCPEMatch struct {
	Vulnerable            bool   `json:"vulnerable"`
	Criteria              string `json:"criteria"`
	VersionStartIncluding string `json:"versionStartIncluding"`
	VersionStartExcluding string `json:"versionStartExcluding"`
	VersionEndIncluding   string `json:"versionEndIncluding"`
	VersionEndExcluding   string `json:"versionEndExcluding"`
}

// decodeNVDFeed calls visit for every record of FKIE's {"cve_items": [...]}.
func decodeNVDFeed(in io.Reader, visit func(nvdCVE) error) error {
	dec := jsontext.NewDecoder(in)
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
		for i := 0; dec.PeekKind() != ']'; i++ {
			var record nvdCVE
			if err := json.UnmarshalDecode(dec, &record); err != nil {
				return fmt.Errorf("CVE item %d: %w", i, err)
			}
			if record.ID == "" {
				return fmt.Errorf("CVE item %d has no id", i)
			}
			if err := visit(record); err != nil {
				return err
			}
		}
		if _, err := dec.ReadToken(); err != nil {
			return err
		}
	}
	if _, err := dec.ReadToken(); err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("feed has no cve_items")
	}
	return nil
}
