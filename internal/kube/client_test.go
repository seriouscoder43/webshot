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

func TestManifestSupportedNodes(t *testing.T) {
	pod := Manifest(capture.Config{Generation: "generation"}, store.Attempt{}, config.Defaults())
	spec := pod["spec"].(map[string]any)
	selector := spec["nodeSelector"].(map[string]string)
	if selector["kubernetes.io/os"] != "linux" || selector["webshot.io/capture-node"] != "true" || selector["webshot.io/capture-isolation"] != "generation" {
		t.Fatal("capture can escape the designated verified Linux pool")
	}
	if _, exists := selector["kubernetes.io/arch"]; exists {
		t.Fatal("capture still selects one architecture")
	}
	affinity := spec["affinity"].(map[string]any)["nodeAffinity"].(map[string]any)
	terms := affinity["requiredDuringSchedulingIgnoredDuringExecution"].(map[string]any)["nodeSelectorTerms"].([]any)
	expression := terms[0].(map[string]any)["matchExpressions"].([]any)[0].(map[string]any)
	architectures := expression["values"].([]string)
	if len(architectures) != 2 || architectures[0] != "amd64" || architectures[1] != "arm64" {
		t.Fatal("capture architecture gate is incorrect")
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
