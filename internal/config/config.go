// Package config loads the service's explicit YAML configuration.
package config

import (
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// Config holds runtime settings with typed durations and byte limits.
type Config struct {
	CaptureConfig string        `yaml:"capture_config"`
	Listen        string        `yaml:"listen"`
	AdminListen   string        `yaml:"admin_listen"`
	StateDir      string        `yaml:"state_dir"`
	AssetsDir     string        `yaml:"assets_dir"`
	SecdistPath   string        `yaml:"secdist_path"`
	MaxRequests   int           `yaml:"max_requests"`
	URLBytesMax   int           `yaml:"url_bytes_max"`
	AllowlistOnly bool          `yaml:"allowlist_only"`
	HTTPSOnly     bool          `yaml:"https_only"`
	LinkRatelimit time.Duration `yaml:"-"`

	Tracing  Tracing  `yaml:"tracing"`
	PG       PG       `yaml:"pg"`
	S3       S3       `yaml:"s3"`
	Captures Captures `yaml:"captures"`
	CrawlJob CrawlJob `yaml:"-"`
	Purge    Purge    `yaml:"-"`
	Crawler  Crawler  `yaml:"-"`
}

type Tracing struct {
	Enabled     bool    `yaml:"enabled"`
	Endpoint    string  `yaml:"endpoint"`
	SampleRatio float64 `yaml:"sample_ratio"`
}

type PG struct {
	MaxConnections int32  `yaml:"max_connections"`
	CaptureDSN     string `yaml:"-"`
	CaptureDSNFile string `yaml:"capture_meta_db_dsn_file"`
	SharedDSN      string `yaml:"-"`
	SharedDSNFile  string `yaml:"shared_state_db_dsn_file"`
}

// S3 contains the endpoint for signed requests and the public base URL for
// replay and archive downloads.
type S3 struct {
	Bucket              string `yaml:"bucket"`
	Endpoint            string `yaml:"endpoint"`
	Region              string `yaml:"region"`
	PublicBaseURL       string `yaml:"public_base_url"`
	UseSTS              bool   `yaml:"use_sts"`
	CredentialsEndpoint string `yaml:"credentials_endpoint"`
}

type Captures struct {
	PageMax         int `yaml:"page_max"`
	PerLinkMax      int `yaml:"per_link_max"`
	LinksPerPageMax int `yaml:"links_per_page_max"`
}

type CrawlJob struct {
	Retention       time.Duration `yaml:"-"`
	CleanupInterval time.Duration `yaml:"-"`
}

type Purge struct {
	Timeout         time.Duration `yaml:"-"`
	DeleteBatchSize int           `yaml:"delete_batch_size"`
}

// Crawler holds browser limits and timings in runtime units. NetworkRatio is
// the number of traffic bytes allowed per byte of compressed archive.
type Crawler struct {
	Concurrency     int           `yaml:"concurrency"`
	RunTimeout      time.Duration `yaml:"-"`
	Overhead        time.Duration `yaml:"-"`
	Settle          time.Duration `yaml:"-"`
	DevtoolsStartup time.Duration `yaml:"-"`
	SizeLimitBytes  int64         `yaml:"-"`
	NetworkRatio    int64         `yaml:"network_down_bytes_ratio_max"`
	AssertTextPage  bool          `yaml:"assert_url_is_text_page"`
}

// fileConfig keeps human-readable units at the YAML boundary.
type fileConfig struct {
	Config           `yaml:",inline"`
	LinkRatelimitSec int64        `yaml:"link_ratelimit_sec"`
	CrawlJob         fileCrawlJob `yaml:"crawl_job"`
	Purge            filePurge    `yaml:"purge"`
	Crawler          fileCrawler  `yaml:"crawler"`
}

type fileCrawlJob struct {
	CrawlJob           `yaml:",inline"`
	RetentionSec       int64 `yaml:"retention_sec"`
	CleanupIntervalSec int64 `yaml:"cleanup_interval_sec"`
}

type filePurge struct {
	Purge         `yaml:",inline"`
	JobTimeoutSec int64 `yaml:"job_timeout_sec"`
}

type fileCrawler struct {
	Crawler            `yaml:",inline"`
	RunTimeoutSec      int64 `yaml:"run_timeout_sec"`
	OverheadSec        int64 `yaml:"job_overhead_timeout_sec"`
	SettleSec          int64 `yaml:"settle_sec"`
	DevtoolsStartupSec int64 `yaml:"devtools_startup_timeout_sec"`
	SizeLimitMiB       int64 `yaml:"size_limit_mib"`
}

type durationSetting struct {
	name  string
	raw   *int64
	value *time.Duration
}

// durationSettings pairs the file seconds with their runtime durations.
func (f *fileConfig) durationSettings() []durationSetting {
	return []durationSetting{
		{
			"link_ratelimit_sec",
			&f.LinkRatelimitSec,
			&f.Config.LinkRatelimit,
		},
		{
			"crawl_job.retention_sec",
			&f.CrawlJob.RetentionSec,
			&f.CrawlJob.Retention,
		},
		{
			"crawl_job.cleanup_interval_sec",
			&f.CrawlJob.CleanupIntervalSec,
			&f.CrawlJob.CleanupInterval,
		},
		{
			"purge.job_timeout_sec",
			&f.Purge.JobTimeoutSec,
			&f.Purge.Timeout,
		},
		{
			"crawler.run_timeout_sec",
			&f.Crawler.RunTimeoutSec,
			&f.Crawler.RunTimeout,
		},
		{
			"crawler.job_overhead_timeout_sec",
			&f.Crawler.OverheadSec,
			&f.Crawler.Overhead,
		},
		{
			"crawler.settle_sec",
			&f.Crawler.SettleSec,
			&f.Crawler.Settle,
		},
		{
			"crawler.devtools_startup_timeout_sec",
			&f.Crawler.DevtoolsStartupSec,
			&f.Crawler.DevtoolsStartup,
		},
	}
}

func Defaults() Config {
	return Config{
		Listen:      "127.0.0.1:8080",
		AdminListen: "127.0.0.1:8081",
		StateDir:    "/tmp/webshot/dev/webshotd",
		AssetsDir:   ".",
		SecdistPath: "secret/test_secdist.json",
		MaxRequests: 200,
		URLBytesMax: 32768,
		Tracing: Tracing{
			Endpoint:    "http://127.0.0.1:4318/v1/traces",
			SampleRatio: 1,
		},
		PG: PG{
			MaxConnections: 8,
		},
		S3: S3{
			Bucket:        "webshot",
			Endpoint:      "http://127.0.0.1:8333",
			Region:        "us-east-1",
			PublicBaseURL: "http://127.0.0.1:8333/webshot",
		},
		Captures: Captures{
			PageMax:         2,
			PerLinkMax:      2,
			LinksPerPageMax: 10,
		},
		CrawlJob: CrawlJob{
			Retention:       7 * 24 * time.Hour,
			CleanupInterval: time.Hour,
		},
		Purge: Purge{
			Timeout:         10 * time.Second,
			DeleteBatchSize: 1000,
		},
		Crawler: Crawler{
			Concurrency:     2,
			RunTimeout:      30 * time.Second,
			Overhead:        45 * time.Second,
			Settle:          3 * time.Second,
			DevtoolsStartup: 30 * time.Second,
			SizeLimitBytes:  50 << 20,
			NetworkRatio:    10,
			AssertTextPage:  true,
		},
	}
}

// Load overlays strict YAML on Defaults, converts seconds and MiB to runtime
// units, and reads the mounted database credentials before validation.
func Load(path string) (Config, error) {
	c := Defaults()
	f := fileConfig{
		Config:   c,
		CrawlJob: fileCrawlJob{CrawlJob: c.CrawlJob},
		Purge:    filePurge{Purge: c.Purge},
		Crawler: fileCrawler{
			Crawler:      c.Crawler,
			SizeLimitMiB: c.Crawler.SizeLimitBytes >> 20,
		},
	}

	for _, setting := range f.durationSettings() {
		*setting.raw = int64(*setting.value / time.Second)
	}

	err := DecodeFile(path, &f)
	if err != nil {
		return c, err
	}

	if f.Crawler.SizeLimitMiB <= 0 || f.Crawler.SizeLimitMiB > math.MaxInt64>>20 {
		return c, fmt.Errorf("crawler.size_limit_mib is outside the supported byte range")
	}

	for _, setting := range f.durationSettings() {
		if *setting.raw > math.MaxInt64/int64(time.Second) ||
			*setting.raw < math.MinInt64/int64(time.Second) {
			return c, fmt.Errorf(
				"%s is outside the supported duration range",
				setting.name,
			)
		}

		*setting.value = time.Duration(*setting.raw) * time.Second
	}

	c = f.Config
	c.CrawlJob = f.CrawlJob.CrawlJob
	c.Purge = f.Purge.Purge
	c.Crawler = f.Crawler.Crawler
	c.Crawler.SizeLimitBytes = f.Crawler.SizeLimitMiB << 20

	c.PG.CaptureDSN, err = ReadCredential(c.PG.CaptureDSNFile)
	if err != nil {
		return c, err
	}

	c.PG.SharedDSN, err = ReadCredential(c.PG.SharedDSNFile)
	if err != nil {
		return c, err
	}

	return c, c.Validate()
}

func (t Tracing) Validate() error {
	if math.IsNaN(t.SampleRatio) || t.SampleRatio < 0 || t.SampleRatio > 1 {
		return fmt.Errorf("tracing.sample_ratio must be between 0 and 1")
	}

	u, err := url.Parse(t.Endpoint)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Path == "" {
		return fmt.Errorf("tracing.endpoint must be an HTTP(S) URL with a path and without credentials, query or fragment")
	}

	return nil
}

func (c Config) Validate() error {
	if err := c.Tracing.Validate(); err != nil {
		return err
	}

	for name, value := range map[string]int64{
		"url_bytes_max":                        int64(c.URLBytesMax),
		"max_requests":                         int64(c.MaxRequests),
		"pg.max_connections":                   int64(c.PG.MaxConnections),
		"captures.page_max":                    int64(c.Captures.PageMax),
		"captures.per_link_max":                int64(c.Captures.PerLinkMax),
		"captures.links_per_page_max":          int64(c.Captures.LinksPerPageMax),
		"purge.delete_batch_size":              int64(c.Purge.DeleteBatchSize),
		"crawler.concurrency":                  int64(c.Crawler.Concurrency),
		"crawler.size_limit_mib":               c.Crawler.SizeLimitBytes,
		"crawler.network_down_bytes_ratio_max": c.Crawler.NetworkRatio,
	} {
		if value <= 0 {
			return fmt.Errorf("%s must be positive", name)
		}
	}

	for name, value := range map[string]time.Duration{
		"crawl_job.retention_sec":              c.CrawlJob.Retention,
		"crawl_job.cleanup_interval_sec":       c.CrawlJob.CleanupInterval,
		"purge.job_timeout_sec":                c.Purge.Timeout,
		"crawler.run_timeout_sec":              c.Crawler.RunTimeout,
		"crawler.job_overhead_timeout_sec":     c.Crawler.Overhead,
		"crawler.devtools_startup_timeout_sec": c.Crawler.DevtoolsStartup,
	} {
		if value <= 0 {
			return fmt.Errorf("%s is outside the supported duration range", name)
		}
	}

	for name, value := range map[string]time.Duration{
		"link_ratelimit_sec": c.LinkRatelimit,
		"crawler.settle_sec": c.Crawler.Settle,
	} {
		if value < 0 {
			return fmt.Errorf("%s is outside the supported duration range", name)
		}
	}

	// Result and CDP readers expand the body limit for framing. The gateway
	// multiplies that limit by NetworkRatio to bound traffic during capture.
	if c.Crawler.SizeLimitBytes > (math.MaxInt64-(2<<20))/2 ||
		c.Crawler.NetworkRatio > math.MaxInt64/c.Crawler.SizeLimitBytes {
		return fmt.Errorf("browser resource limits are too large")
	}

	if c.Crawler.RunTimeout > time.Duration(math.MaxInt64)-c.Crawler.Overhead {
		return fmt.Errorf("combined crawl deadline is too large")
	}

	if c.PG.CaptureDSN == "" || c.PG.SharedDSN == "" {
		return fmt.Errorf("both PostgreSQL DSNs are required")
	}

	for name, value := range map[string]string{
		"s3.endpoint":        c.S3.Endpoint,
		"s3.public_base_url": c.S3.PublicBaseURL,
	} {
		u, err := url.Parse(value)
		if err != nil || u.Host == "" ||
			(u.Scheme != "http" && u.Scheme != "https") ||
			u.User != nil {
			return fmt.Errorf(
				"%s must be an absolute HTTP(S) URL without credentials",
				name,
			)
		}
	}

	if c.S3.UseSTS {
		u, err := url.Parse(c.S3.CredentialsEndpoint)
		if err != nil || u.Scheme != "https" || u.Host == "" {
			return fmt.Errorf("s3.credentials_endpoint must be HTTPS")
		}
	}

	if c.S3.Bucket == "" || strings.ContainsAny(c.S3.Bucket, "/\\") {
		return fmt.Errorf("invalid s3.bucket")
	}

	if !filepath.IsAbs(c.StateDir) {
		return fmt.Errorf("state_dir must be absolute")
	}

	return nil
}

// DecodeFile decodes a single YAML document and rejects unknown keys.
func DecodeFile(path string, v any) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("read YAML configuration: %w", err)
	}

	defer f.Close()
	d := yaml.NewDecoder(f)
	d.KnownFields(true)

	if err = d.Decode(v); err != nil {
		return fmt.Errorf("read YAML configuration %q: %w", path, err)
	}

	var extra yaml.Node

	if err = d.Decode(&extra); !errors.Is(err, io.EOF) {
		return fmt.Errorf("YAML configuration %q must contain one document", path)
	}

	return nil
}

// ReadCredential reads a mounted credential without placing its contents in errors.
func ReadCredential(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read credential file %q: %w", path, err)
	}

	value := strings.TrimSpace(string(b))
	if value == "" {
		return "", fmt.Errorf("empty credential file %q", path)
	}

	return value, nil
}
