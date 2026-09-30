package kube

import (
	"path/filepath"
	"testing"

	"github.com/seriouscoder43/webshot/internal/capture"
	"github.com/seriouscoder43/webshot/internal/config"
	"github.com/seriouscoder43/webshot/internal/store"
)

func TestPreparationFailureIsDefinitive(t *testing.T) {
	// No API client: missing trust must fail before any Pod creation can be attempted.
	client := Client{Settings: capture.Settings{
		ProtocolURL: "https://127.0.0.1:8443",
		ProtocolCA:  filepath.Join(t.TempDir(), "missing-ca"),
	}}
	_, err := client.Create(t.Context(), store.Attempt{}, config.Defaults())
	if err == nil || !CreationRejected(err) {
		t.Fatalf("preparation failure retained ambiguous creation: %v", err)
	}
}
