package config

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoad(t *testing.T) {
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

	// The crawler block comes last, so appended indented keys extend it.
	s3 := `s3:
  credentials_file: "` + filepath.Join(dir, "credentials.json") + `"
`
	valid := "allowlist_only: true\n" + s3 + `
pg:
  capture_meta_db_dsn_file: "` + filepath.Join(dir, "capture") + `"
  shared_state_db_dsn_file: "` + filepath.Join(dir, "shared") + `"
crawler:
  size_limit_mib: 8
  settle_sec: 2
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
			strings.Replace(
				valid,
				"pg:\n",
				"pg:\n  capture_meta_db_dsn: secret\n",
				1,
			),
			false,
		},
		{
			"unknown",
			"misspelled_setting: 1\n" + valid,
			false,
		},
		{
			"legacy S3 credentials",
			strings.Replace(valid, "s3:\n", "s3:\n  use_sts: true\n", 1),
			false,
		},
		{
			"missing S3 credential file",
			strings.Replace(valid, s3, "", 1),
			false,
		},
		{
			"unknown table",
			valid + "misspelled:\n  setting: 1\n",
			false,
		},
		{
			"flat crawler key",
			"crawler_size_limit_mib: 8\n" + valid,
			false,
		},
		{
			"duplicate key",
			valid + "allowlist_only: false\n",
			false,
		},
		{
			"second document",
			valid + "---\nallowlist_only: false\n",
			false,
		},
		{
			"empty",
			"",
			false,
		},
		{
			"removed concurrency",
			valid + "  concurrency: 0\n",
			false,
		},
		{
			"zero size",
			strings.ReplaceAll(
				valid,
				"size_limit_mib: 8",
				"size_limit_mib: 0",
			),
			false,
		},
		{
			"negative size",
			strings.ReplaceAll(
				valid,
				"size_limit_mib: 8",
				"size_limit_mib: -1",
			),
			false,
		},
		{
			"size conversion overflow",
			strings.ReplaceAll(
				valid,
				"size_limit_mib: 8",
				"size_limit_mib: 8796093022208",
			),
			false,
		},
		{
			"result reader overflow",
			strings.ReplaceAll(
				valid,
				"size_limit_mib: 8",
				"size_limit_mib: 4398046511103",
			) +
				"  network_down_bytes_ratio_max: 1\n",
			false,
		},
		{
			"network limit overflow",
			valid + "  network_down_bytes_ratio_max: 9223372036854775807\n",
			false,
		},
		{
			"negative settle",
			strings.ReplaceAll(
				valid,
				"settle_sec: 2",
				"settle_sec: -1",
			),
			false,
		},
		{
			"tracing",
			valid + "tracing:\n  enabled: true\n  endpoint: https://collector:4318/v1/traces\n  sample_ratio: 0.5\n",
			true,
		},
		{
			"tracing URL",
			valid + "tracing:\n  endpoint: collector:4318\n",
			false,
		},
		{
			"tracing path",
			valid + "tracing:\n  endpoint: https://collector:4318\n",
			false,
		},
		{
			"tracing credentials",
			valid + "tracing:\n  endpoint: https://user:secret@collector/v1/traces\n",
			false,
		},
		{
			"tracing ratio",
			valid + "tracing:\n  sample_ratio: 1.1\n",
			false,
		},
		{
			"tracing NaN",
			valid + "tracing:\n  sample_ratio: .nan\n",
			false,
		},
	} {
		t.Run(
			tc.name,
			func(t *testing.T) {
				t.Parallel()
				path := filepath.Join(t.TempDir(), "config.yaml")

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

				if tc.ok && (!c.AllowlistOnly || c.Crawler.SizeLimitBytes != 8<<20 || c.Crawler.Settle != 2*time.Second) {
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
				c.PG.CaptureDSN = "postgresql://localhost/capture"
				c.PG.SharedDSN = "postgresql://localhost/shared"
				c.S3.CredentialsFile = "/s3-credentials/credentials.json"
				c.Crawler.SizeLimitBytes = tc.size
				c.Crawler.NetworkRatio = tc.ratio

				if err := c.Validate(); (err == nil) != tc.wantOK {
					t.Fatalf("validate: %v", err)
				}
			},
		)
	}
}
