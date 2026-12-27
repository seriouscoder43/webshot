package kube

import (
	"testing"
	"time"

	"github.com/seriouscoder43/webshot/internal/capture"
	"github.com/seriouscoder43/webshot/internal/store"
)

func TestManifestResources(t *testing.T) {
	pod := Manifest(
		capture.Config{ScratchMiB: 64},
		store.Attempt{},
		time.Minute,
	)
	spec := pod["spec"].(map[string]any)
	if spec["activeDeadlineSeconds"] != int64(60) {
		t.Fatalf("pod lifetime = %v, want 60 seconds from kubelet start", spec["activeDeadlineSeconds"])
	}
	container := spec["containers"].([]any)[0].(map[string]any)
	resources := container["resources"].(map[string]any)

	for _, name := range []string{"requests", "limits"} {
		got := resources[name].(map[string]string)
		if len(got) != 1 || got["ephemeral-storage"] != "64Mi" {
			t.Fatalf("%s = %v, want only scratch storage; CPU and memory come from the LimitRange", name, got)
		}
	}
}

func TestManifestSupportedNodes(t *testing.T) {
	pod := Manifest(capture.Config{Generation: "generation"}, store.Attempt{}, time.Minute)
	spec := pod["spec"].(map[string]any)
	if spec["runtimeClassName"] != "webshot-capture-ipv4" {
		t.Fatal("capture and isolation probes must use the IPv4 runtime")
	}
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
	// webshotd rejects an invalid capture protocol address before contacting Kubernetes.
	client := Client{Config: capture.Config{
		ProtocolURL: "://",
	}}
	_, err := client.Create(t.Context(), store.Attempt{}, time.Minute)
	if err == nil || !CreationRejected(err) {
		t.Fatalf(
			"preparation failure retained ambiguous creation: %v",
			err,
		)
	}
}
