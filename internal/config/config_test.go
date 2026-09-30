package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTOML(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"capture", "shared"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("postgresql://localhost/"+name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	valid := `pg_capture_meta_db_dsn_file = "` + filepath.Join(dir, "capture") + `"
pg_shared_state_db_dsn_file = "` + filepath.Join(dir, "shared") + `"
allowlist_only = true
crawler_size_limit_mib = 8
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
		{"plaintext rejected", valid + "pg_capture_meta_db_dsn = \"secret\"\n", false},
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
			valid + "crawler_memory_gib = 9223372036854775807\n",
			false,
		},
		{
			"negative wait",
			valid + "crawler_net_idle_wait_sec = -1\n",
			false,
		},
		{"tracing", valid + "tracing_enabled = true\ntracing_endpoint = \"https://collector:4318/v1/traces\"\ntracing_sample_ratio = 0.5\n", true},
		{"tracing URL", valid + "tracing_endpoint = \"collector:4318\"\n", false},
		{"tracing path", valid + "tracing_endpoint = \"https://collector:4318\"\n", false},
		{"tracing credentials", valid + "tracing_endpoint = \"https://user:secret@collector/v1/traces\"\n", false},
		{"tracing ratio", valid + "tracing_sample_ratio = 1.1\n", false},
		{"tracing NaN", valid + "tracing_sample_ratio = nan\n", false},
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

				if tc.ok && (!c.AllowlistOnly || c.SizeLimitMiB != 8) {
					t.Fatal(c)
				}
			},
		)
	}
}

func TestWriteRoundTrip(t *testing.T) {
	c := Defaults()
	c.CaptureDSN = "postgresql://localhost/capture"
	c.SharedDSN = "postgresql://localhost/shared"
	dir := t.TempDir()
	c.CaptureDSNFile = filepath.Join(dir, "capture")
	c.SharedDSNFile = filepath.Join(dir, "shared")
	for path, value := range map[string]string{c.CaptureDSNFile: c.CaptureDSN, c.SharedDSNFile: c.SharedDSN} {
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
}
