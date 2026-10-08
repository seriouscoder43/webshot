// Package config loads the service's explicit TOML configuration.
package config

import (
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// Config holds runtime settings with typed durations and byte limits.
type Config struct {
	CaptureConfig      string  `toml:"capture_config"`
	TracingEnabled     bool    `toml:"tracing_enabled"`
	TracingEndpoint    string  `toml:"tracing_endpoint"`
	TracingSampleRatio float64 `toml:"tracing_sample_ratio"`

	Listen                  string        `toml:"listen"`
	AdminListen             string        `toml:"admin_listen"`
	StateDir                string        `toml:"state_dir"`
	AssetsDir               string        `toml:"assets_dir"`
	SecdistPath             string        `toml:"secdist_path"`
	CaptureDSN              string        `toml:"-"`
	CaptureDSNFile          string        `toml:"pg_capture_meta_db_dsn_file"`
	SharedDSN               string        `toml:"-"`
	SharedDSNFile           string        `toml:"pg_shared_state_db_dsn_file"`
	PGMaxConnections        int32         `toml:"pg_max_connections"`
	S3Bucket                string        `toml:"s3_bucket"`
	S3Endpoint              string        `toml:"s3_endpoint"`
	S3Region                string        `toml:"s3_region"`
	PublicBaseURL           string        `toml:"public_base_url"`
	S3Timeout               time.Duration `toml:"-"`
	S3UseSTS                bool          `toml:"s3_use_sts"`
	STSEndpoint             string        `toml:"s3_credentials_endpoint"`
	STSDuration             time.Duration `toml:"-"`
	STSRefreshMargin        time.Duration `toml:"-"`
	STSRefreshRetry         time.Duration `toml:"-"`
	AllowlistOnly           bool          `toml:"allowlist_only"`
	HTTPSOnly               bool          `toml:"https_only"`
	URLBytesMax             int           `toml:"url_bytes_max"`
	CapturesPageMax         int           `toml:"captures_page_max"`
	CapturesPerLinkMax      int           `toml:"captures_per_link_max"`
	CapturesLinksPerPageMax int           `toml:"captures_links_per_page_max"`
	LinkRatelimit           time.Duration `toml:"-"`
	JobRetention            time.Duration `toml:"-"`
	JobCleanupInterval      time.Duration `toml:"-"`
	PurgeTimeout            time.Duration `toml:"-"`
	PurgeBatchSize          int           `toml:"purge_delete_batch_size"`
	MaxRequests             int           `toml:"max_requests"`
	CrawlConcurrency        int           `toml:"crawler_concurrency"`
	CrawlTimeout            time.Duration `toml:"-"`
	CrawlCPUCores           int64         `toml:"crawler_cpu_cores"`
	CrawlMemoryBytes        int64         `toml:"-"`
	CrawlOverhead           time.Duration `toml:"-"`
	PostLoadDelay           time.Duration `toml:"-"`
	NetIdleWait             time.Duration `toml:"-"`
	PageExtraDelay          time.Duration `toml:"-"`
	BehaviorTimeout         time.Duration `toml:"-"`
	DevtoolsStartup         time.Duration `toml:"-"`
	CDPHandshake            time.Duration `toml:"-"`
	CDPCommand              time.Duration `toml:"-"`
	SizeLimitBytes          int64         `toml:"-"`
	NetworkRatio            int64         `toml:"crawler_network_down_bytes_ratio_max"`
	AssertTextPage          bool          `toml:"crawler_assert_url_is_text_page"`
	BrowserBinary           string        `toml:"browser_binary"`
}

// fileConfig keeps human-readable units at the TOML boundary.
type fileConfig struct {
	Config
	S3TimeoutMS           int64 `toml:"s3_timeout_ms"`
	STSDurationSec        int64 `toml:"s3_credentials_duration_sec"`
	STSRefreshMarginSec   int64 `toml:"s3_credentials_refresh_margin_sec"`
	STSRefreshRetrySec    int64 `toml:"s3_credentials_refresh_retry_sec"`
	LinkRatelimitSec      int64 `toml:"link_ratelimit_sec"`
	JobRetentionSec       int64 `toml:"crawl_job_retention_sec"`
	JobCleanupIntervalSec int64 `toml:"crawl_job_cleanup_interval_sec"`
	PurgeTimeoutSec       int64 `toml:"purge_job_timeout_sec"`
	CrawlTimeoutSec       int64 `toml:"crawler_run_timeout_sec"`
	CrawlOverheadSec      int64 `toml:"crawler_job_overhead_timeout_sec"`
	PostLoadDelaySec      int64 `toml:"crawler_post_load_delay_sec"`
	NetIdleWaitSec        int64 `toml:"crawler_net_idle_wait_sec"`
	PageExtraDelaySec     int64 `toml:"crawler_page_extra_delay_sec"`
	BehaviorTimeoutSec    int64 `toml:"crawler_behavior_timeout_sec"`
	DevtoolsStartupSec    int64 `toml:"crawler_devtools_startup_timeout_sec"`
	CDPHandshakeSec       int64 `toml:"crawler_cdp_handshake_timeout_sec"`
	CDPCommandSec         int64 `toml:"crawler_cdp_command_timeout_sec"`
	CrawlMemoryGiB        int64 `toml:"crawler_memory_gib"`
	SizeLimitMiB          int64 `toml:"crawler_size_limit_mib"`
}

type durationSetting struct {
	name  string
	raw   *int64
	value *time.Duration
	unit  time.Duration
}

// durationSettings pairs the file units with their runtime durations.
func (f *fileConfig) durationSettings() []durationSetting {
	return []durationSetting{
		{
			"s3_timeout_ms",
			&f.S3TimeoutMS,
			&f.Config.S3Timeout,
			time.Millisecond,
		},
		{
			"s3_credentials_duration_sec",
			&f.STSDurationSec,
			&f.Config.STSDuration,
			time.Second,
		},
		{
			"s3_credentials_refresh_margin_sec",
			&f.STSRefreshMarginSec,
			&f.Config.STSRefreshMargin,
			time.Second,
		},
		{
			"s3_credentials_refresh_retry_sec",
			&f.STSRefreshRetrySec,
			&f.Config.STSRefreshRetry,
			time.Second,
		},
		{
			"link_ratelimit_sec",
			&f.LinkRatelimitSec,
			&f.Config.LinkRatelimit,
			time.Second,
		},
		{
			"crawl_job_retention_sec",
			&f.JobRetentionSec,
			&f.Config.JobRetention,
			time.Second,
		},
		{
			"crawl_job_cleanup_interval_sec",
			&f.JobCleanupIntervalSec,
			&f.Config.JobCleanupInterval,
			time.Second,
		},
		{
			"purge_job_timeout_sec",
			&f.PurgeTimeoutSec,
			&f.Config.PurgeTimeout,
			time.Second,
		},
		{
			"crawler_run_timeout_sec",
			&f.CrawlTimeoutSec,
			&f.Config.CrawlTimeout,
			time.Second,
		},
		{
			"crawler_job_overhead_timeout_sec",
			&f.CrawlOverheadSec,
			&f.Config.CrawlOverhead,
			time.Second,
		},
		{
			"crawler_post_load_delay_sec",
			&f.PostLoadDelaySec,
			&f.Config.PostLoadDelay,
			time.Second,
		},
		{
			"crawler_net_idle_wait_sec",
			&f.NetIdleWaitSec,
			&f.Config.NetIdleWait,
			time.Second,
		},
		{
			"crawler_page_extra_delay_sec",
			&f.PageExtraDelaySec,
			&f.Config.PageExtraDelay,
			time.Second,
		},
		{
			"crawler_behavior_timeout_sec",
			&f.BehaviorTimeoutSec,
			&f.Config.BehaviorTimeout,
			time.Second,
		},
		{
			"crawler_devtools_startup_timeout_sec",
			&f.DevtoolsStartupSec,
			&f.Config.DevtoolsStartup,
			time.Second,
		},
		{
			"crawler_cdp_handshake_timeout_sec",
			&f.CDPHandshakeSec,
			&f.Config.CDPHandshake,
			time.Second,
		},
		{
			"crawler_cdp_command_timeout_sec",
			&f.CDPCommandSec,
			&f.Config.CDPCommand,
			time.Second,
		},
	}
}

func fileSettings(c Config) (fileConfig, error) {
	f := fileConfig{
		Config:         c,
		CrawlMemoryGiB: c.CrawlMemoryBytes >> 30,
		SizeLimitMiB:   c.SizeLimitBytes >> 20,
	}

	for _, setting := range f.durationSettings() {
		if *setting.value%setting.unit != 0 {
			return f, fmt.Errorf(
				"%s requires a whole number of %s",
				setting.name,
				setting.unit,
			)
		}

		*setting.raw = int64(*setting.value / setting.unit)
	}

	return f, nil
}

func Defaults() Config {
	return Config{
		TracingEndpoint:         "http://127.0.0.1:4318/v1/traces",
		TracingSampleRatio:      1,
		Listen:                  "127.0.0.1:8080",
		AdminListen:             "127.0.0.1:8081",
		StateDir:                "/tmp/webshot/dev/webshotd",
		AssetsDir:               ".",
		SecdistPath:             "secret/test_secdist.json",
		PGMaxConnections:        8,
		S3Bucket:                "webshot",
		S3Endpoint:              "http://127.0.0.1:8333",
		S3Region:                "us-east-1",
		PublicBaseURL:           "http://127.0.0.1:8333/webshot",
		S3Timeout:               3 * time.Second,
		STSDuration:             time.Hour,
		STSRefreshMargin:        5 * time.Minute,
		STSRefreshRetry:         time.Minute,
		URLBytesMax:             32768,
		CapturesPageMax:         2,
		CapturesPerLinkMax:      2,
		CapturesLinksPerPageMax: 10,
		JobRetention:            7 * 24 * time.Hour,
		JobCleanupInterval:      time.Hour,
		PurgeTimeout:            10 * time.Second,
		PurgeBatchSize:          1000,
		MaxRequests:             200,
		CrawlConcurrency:        2,
		CrawlTimeout:            30 * time.Second,
		CrawlCPUCores:           1,
		CrawlMemoryBytes:        1 << 30,
		CrawlOverhead:           45 * time.Second,
		PostLoadDelay:           1 * time.Second,
		PageExtraDelay:          1 * time.Second,
		BehaviorTimeout:         1 * time.Second,
		DevtoolsStartup:         30 * time.Second,
		CDPHandshake:            10 * time.Second,
		CDPCommand:              10 * time.Second,
		SizeLimitBytes:          50 << 20,
		NetworkRatio:            10,
		AssertTextPage:          true,
		BrowserBinary:           "chromium",
	}
}

func Load(path string) (Config, error) {
	c := Defaults()
	f, err := fileSettings(c)
	if err != nil {
		return c, err
	}

	md, err := toml.DecodeFile(path, &f)
	if err != nil {
		return f.Config, fmt.Errorf("read TOML configuration: %w", err)
	}

	if unknown := md.Undecoded(); len(unknown) != 0 {
		return f.Config, fmt.Errorf("unknown configuration keys: %v", unknown)
	}

	if f.CrawlMemoryGiB <= 0 || f.CrawlMemoryGiB > math.MaxInt64>>30 {
		return f.Config, fmt.Errorf("crawler_memory_gib is outside the supported byte range")
	}

	if f.SizeLimitMiB <= 0 || f.SizeLimitMiB > math.MaxInt64>>20 {
		return f.Config, fmt.Errorf("crawler_size_limit_mib is outside the supported byte range")
	}

	for _, setting := range f.durationSettings() {
		if *setting.raw > math.MaxInt64/int64(setting.unit) ||
			*setting.raw < math.MinInt64/int64(setting.unit) {
			return f.Config, fmt.Errorf(
				"%s is outside the supported duration range",
				setting.name,
			)
		}

		*setting.value = time.Duration(*setting.raw) * setting.unit
	}

	c = f.Config
	c.CrawlMemoryBytes = f.CrawlMemoryGiB << 30
	c.SizeLimitBytes = f.SizeLimitMiB << 20

	c.CaptureDSN, err = ReadCredential(c.CaptureDSNFile)
	if err != nil {
		return c, err
	}

	c.SharedDSN, err = ReadCredential(c.SharedDSNFile)
	if err != nil {
		return c, err
	}

	return c, c.Validate()
}

func (c Config) ValidateTracing() error {
	if math.IsNaN(c.TracingSampleRatio) || c.TracingSampleRatio < 0 || c.TracingSampleRatio > 1 {
		return fmt.Errorf("tracing_sample_ratio must be between 0 and 1")
	}

	u, err := url.Parse(c.TracingEndpoint)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Path == "" {
		return fmt.Errorf("tracing_endpoint must be an HTTP(S) URL with a path and without credentials, query or fragment")
	}

	return nil
}

func (c Config) Validate() error {
	if err := c.ValidateTracing(); err != nil {
		return err
	}

	for name, value := range map[string]int64{
		"url_bytes_max":                        int64(c.URLBytesMax),
		"captures_page_max":                    int64(c.CapturesPageMax),
		"captures_per_link_max":                int64(c.CapturesPerLinkMax),
		"captures_links_per_page_max":          int64(c.CapturesLinksPerPageMax),
		"pg_max_connections":                   int64(c.PGMaxConnections),
		"max_requests":                         int64(c.MaxRequests),
		"crawler_concurrency":                  int64(c.CrawlConcurrency),
		"crawler_cpu_cores":                    c.CrawlCPUCores,
		"crawler_memory_gib":                   c.CrawlMemoryBytes,
		"crawler_size_limit_mib":               c.SizeLimitBytes,
		"crawler_network_down_bytes_ratio_max": c.NetworkRatio,
		"purge_delete_batch_size":              int64(c.PurgeBatchSize),
	} {
		if value <= 0 {
			return fmt.Errorf("%s must be positive", name)
		}
	}

	for name, value := range map[string]time.Duration{
		"crawler_run_timeout_sec":              c.CrawlTimeout,
		"crawler_job_overhead_timeout_sec":     c.CrawlOverhead,
		"crawler_devtools_startup_timeout_sec": c.DevtoolsStartup,
		"crawler_cdp_handshake_timeout_sec":    c.CDPHandshake,
		"crawler_cdp_command_timeout_sec":      c.CDPCommand,
		"crawl_job_retention_sec":              c.JobRetention,
		"crawl_job_cleanup_interval_sec":       c.JobCleanupInterval,
		"purge_job_timeout_sec":                c.PurgeTimeout,
		"s3_credentials_duration_sec":          c.STSDuration,
		"s3_credentials_refresh_retry_sec":     c.STSRefreshRetry,
		"s3_timeout_ms":                        c.S3Timeout,
	} {
		if value <= 0 {
			return fmt.Errorf("%s is outside the supported duration range", name)
		}
	}

	for name, value := range map[string]time.Duration{
		"link_ratelimit_sec":                c.LinkRatelimit,
		"crawler_post_load_delay_sec":       c.PostLoadDelay,
		"crawler_net_idle_wait_sec":         c.NetIdleWait,
		"crawler_page_extra_delay_sec":      c.PageExtraDelay,
		"crawler_behavior_timeout_sec":      c.BehaviorTimeout,
		"s3_credentials_refresh_margin_sec": c.STSRefreshMargin,
	} {
		if value < 0 {
			return fmt.Errorf("%s is outside the supported duration range", name)
		}
	}

	// Result and CDP readers allow twice the body limit plus framing overhead.
	if c.SizeLimitBytes > (math.MaxInt64-(2<<20))/2 ||
		c.CrawlCPUCores > math.MaxInt64/100000 ||
		c.NetworkRatio > math.MaxInt64/c.SizeLimitBytes {
		return fmt.Errorf("browser resource limits are too large")
	}

	if c.CrawlTimeout > time.Duration(math.MaxInt64)-c.CrawlOverhead {
		return fmt.Errorf("combined crawl deadline is too large")
	}

	if c.PostLoadDelay > time.Duration(math.MaxInt64)-c.PageExtraDelay ||
		c.BehaviorTimeout > time.Duration(math.MaxInt64)-c.PostLoadDelay-c.PageExtraDelay {
		return fmt.Errorf("combined page wait is too large")
	}

	if c.CaptureDSN == "" || c.SharedDSN == "" {
		return fmt.Errorf("both PostgreSQL DSNs are required")
	}

	for name, value := range map[string]string{
		"s3_endpoint":     c.S3Endpoint,
		"public_base_url": c.PublicBaseURL,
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

	if c.S3UseSTS {
		if c.STSDuration > time.Duration(math.MaxInt32)*time.Second || c.STSRefreshMargin >= c.STSDuration {
			return fmt.Errorf("invalid STS duration or refresh margin")
		}

		u, err := url.Parse(c.STSEndpoint)
		if err != nil || u.Scheme != "https" || u.Host == "" {
			return fmt.Errorf("s3_credentials_endpoint must be HTTPS")
		}
	}

	if c.S3Bucket == "" || strings.ContainsAny(c.S3Bucket, "/\\") {
		return fmt.Errorf("invalid s3_bucket")
	}

	if !filepath.IsAbs(c.StateDir) {
		return fmt.Errorf("state_dir must be absolute")
	}

	return nil
}

func Write(path string, c Config) error {
	if c.CrawlMemoryBytes <= 0 || c.CrawlMemoryBytes%(1<<30) != 0 {
		return fmt.Errorf("crawler_memory_gib requires a positive whole number of GiB")
	}

	if c.SizeLimitBytes <= 0 || c.SizeLimitBytes%(1<<20) != 0 {
		return fmt.Errorf("crawler_size_limit_mib requires a positive whole number of MiB")
	}

	settings, err := fileSettings(c)
	if err != nil {
		return err
	}

	f, err := os.OpenFile(
		path,
		os.O_CREATE|os.O_TRUNC|os.O_WRONLY,
		0600,
	)
	if err != nil {
		return err
	}

	err = toml.NewEncoder(f).Encode(settings)
	closeErr := f.Close()
	if err != nil {
		return err
	}

	return closeErr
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
