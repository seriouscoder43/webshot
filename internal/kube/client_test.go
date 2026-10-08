package kube

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/seriouscoder43/webshot/internal/capture"
	"github.com/seriouscoder43/webshot/internal/config"
	"github.com/seriouscoder43/webshot/internal/store"
)

func TestManifestMemoryBytes(t *testing.T) {
	c := config.Defaults()
	c.CrawlMemoryBytes = 123456789
	pod := Manifest(
		capture.Config{},
		store.Attempt{Deadline: time.Now().Add(time.Minute)},
		c,
	)
	container := pod["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any)
	resources := container["resources"].(map[string]any)

	for _, name := range []string{"requests", "limits"} {
		if got := resources[name].(map[string]string)["memory"]; got != "123456789" {
			t.Fatalf("%s memory = %q, want byte quantity", name, got)
		}
	}
}

func TestPreparationFailureIsDefinitive(t *testing.T) {
	// No API client: missing trust must fail before any Pod creation can be attempted.
	client := Client{Config: capture.Config{
		ProtocolURL: "https://127.0.0.1:8443",
		ProtocolCA:  filepath.Join(t.TempDir(), "missing-ca"),
	}}
	_, err := client.Create(t.Context(), store.Attempt{}, config.Defaults())
	if err == nil || !CreationRejected(err) {
		t.Fatalf(
			"preparation failure retained ambiguous creation: %v",
			err,
		)
	}
}
