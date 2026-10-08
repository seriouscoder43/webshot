package config

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTOML(t *testing.T) {
	dir := t.TempDir()

	for _, name := range []string{"capture", "shared"} {
		if err := os.WriteFile(
			filepath.Join(dir, name),
			[]byte("postgresql://localhost/"+name),
			0600,
		); err != nil {
			t.Fatal(err)
		}
	}

	valid := `pg_capture_meta_db_dsn_file = "` + filepath.Join(dir, "capture") + `"
pg_shared_state_db_dsn_file = "` + filepath.Join(dir, "shared") + `"
allowlist_only = true
crawler_size_limit_mib = 8
crawler_memory_gib = 2
`

	for _, tc := range []struct {
		name, body string
		ok         bool
	}{
		{
			"valid",
			valid,
			true,
		},
		{
			"plaintext rejected",
			valid + "pg_capture_meta_db_dsn = \"secret\"\n",
			false,
		},
		{
			"unknown",
			valid + "misspelled_setting = 1\n",
			false,
		},
		{
			"yaml",
			"allowlist_only: true\n",
			false,
		},
		{
			"zero limit",
			valid + "crawler_cpu_cores = 0\n",
			false,
		},
		{
			"overflow",
			strings.ReplaceAll(
				valid,
				"crawler_memory_gib = 2",
				"crawler_memory_gib = 9223372036854775807",
			),
			false,
		},
		{
			"zero memory",
			strings.ReplaceAll(
				valid,
				"crawler_memory_gib = 2",
				"crawler_memory_gib = 0",
			),
			false,
		},
		{
			"negative memory",
			strings.ReplaceAll(
				valid,
				"crawler_memory_gib = 2",
				"crawler_memory_gib = -1",
			),
			false,
		},
		{
			"zero size",
			strings.ReplaceAll(
				valid,
				"crawler_size_limit_mib = 8",
				"crawler_size_limit_mib = 0",
			),
			false,
		},
		{
			"negative size",
			strings.ReplaceAll(
				valid,
				"crawler_size_limit_mib = 8",
				"crawler_size_limit_mib = -1",
			),
			false,
		},
		{
			"size conversion overflow",
			strings.ReplaceAll(
				valid,
				"crawler_size_limit_mib = 8",
				"crawler_size_limit_mib = 8796093022208",
			),
			false,
		},
		{
			"result reader overflow",
			strings.ReplaceAll(
				valid,
				"crawler_size_limit_mib = 8",
				"crawler_size_limit_mib = 4398046511103",
			) +
				"crawler_network_down_bytes_ratio_max = 1\n",
			false,
		},
		{
			"network limit overflow",
			valid + "crawler_network_down_bytes_ratio_max = 9223372036854775807\n",
			false,
		},
		{
			"negative wait",
			valid + "crawler_net_idle_wait_sec = -1\n",
			false,
		},
		{
			"tracing",
			valid + "tracing_enabled = true\ntracing_endpoint = \"https://collector:4318/v1/traces\"\ntracing_sample_ratio = 0.5\n",
			true,
		},
		{
			"tracing URL",
			valid + "tracing_endpoint = \"collector:4318\"\n",
			false,
		},
		{
			"tracing path",
			valid + "tracing_endpoint = \"https://collector:4318\"\n",
			false,
		},
		{
			"tracing credentials",
			valid + "tracing_endpoint = \"https://user:secret@collector/v1/traces\"\n",
			false,
		},
		{
			"tracing ratio",
			valid + "tracing_sample_ratio = 1.1\n",
			false,
		},
		{
			"tracing NaN",
			valid + "tracing_sample_ratio = nan\n",
			false,
		},
	} {
		t.Run(
			tc.name,
			func(t *testing.T) {
				t.Parallel()
				path := filepath.Join(t.TempDir(), "config.toml")

				if err := os.WriteFile(
					path,
					[]byte(tc.body),
					0600,
				); err != nil {
					t.Fatal(err)
				}

				c, err := Load(path)
				if (err == nil) != tc.ok {
					t.Fatalf("load: %v", err)
				}

				if tc.ok && (!c.AllowlistOnly || c.SizeLimitBytes != 8<<20 || c.CrawlMemoryBytes != 2<<30) {
					t.Fatal(c)
				}
			},
		)
	}
}

func TestValidateByteLimits(t *testing.T) {
	for _, tc := range []struct {
		name   string
		size   int64
		ratio  int64
		wantOK bool
	}{
		{
			"single byte",
			1,
			1,
			true,
		},
		{
			"zero size",
			0,
			1,
			false,
		},
		{
			"negative size",
			-1,
			1,
			false,
		},
		{
			"maximum reader size",
			(math.MaxInt64 - (2 << 20)) / 2,
			1,
			true,
		},
		{
			"reader overflow",
			(math.MaxInt64-(2<<20))/2 + 1,
			1,
			false,
		},
		{
			"maximum network size",
			3,
			math.MaxInt64 / 3,
			true,
		},
		{
			"network overflow",
			3,
			math.MaxInt64/3 + 1,
			false,
		},
	} {
		t.Run(
			tc.name,
			func(t *testing.T) {
				c := Defaults()
				c.CaptureDSN = "postgresql://localhost/capture"
				c.SharedDSN = "postgresql://localhost/shared"
				c.CrawlMemoryBytes = 1
				c.SizeLimitBytes = tc.size
				c.NetworkRatio = tc.ratio

				if err := c.Validate(); (err == nil) != tc.wantOK {
					t.Fatalf("validate: %v", err)
				}
			},
		)
	}
}

func TestWriteRoundTrip(t *testing.T) {
	c := Defaults()
	c.CrawlMemoryBytes = 3 << 30
	c.SizeLimitBytes = 7 << 20
	c.CaptureDSN = "postgresql://localhost/capture"
	c.SharedDSN = "postgresql://localhost/shared"
	dir := t.TempDir()
	c.CaptureDSNFile = filepath.Join(dir, "capture")
	c.SharedDSNFile = filepath.Join(dir, "shared")

	for path, value := range map[string]string{
		c.CaptureDSNFile: c.CaptureDSN,
		c.SharedDSNFile:  c.SharedDSN,
	} {
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}

	path := filepath.Join(dir, "config.toml")

	if err := Write(path, c); err != nil {
		t.Fatal(err)
	}

	got, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}

	if got != c {
		t.Fatal("configuration changed on round trip")
	}

	b, _ := os.ReadFile(path)
	if strings.Contains(string(b), "components_manager") {
		t.Fatal("userver configuration leaked")
	}

	for _, setting := range []string{
		"crawler_memory_gib = 3",
		"crawler_size_limit_mib = 7",
	} {
		if !strings.Contains(string(b), setting) {
			t.Fatalf("missing human-readable setting %q", setting)
		}
	}
}

func TestWriteRejectsInexactUnits(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*Config)
	}{
		{
			"memory",
			func(c *Config) {
				c.CrawlMemoryBytes++
			},
		},
		{
			"size",
			func(c *Config) {
				c.SizeLimitBytes++
			},
		},
	} {
		t.Run(
			tc.name,
			func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "config.toml")
				const original = "existing configuration"

				if err := os.WriteFile(path, []byte(original), 0600); err != nil {
					t.Fatal(err)
				}

				c := Defaults()
				tc.mutate(&c)

				if err := Write(path, c); err == nil {
					t.Fatal("accepted a size that cannot be written exactly")
				}

				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}

				if string(data) != original {
					t.Fatal("invalid write modified the existing file")
				}
			},
		)
	}
}
