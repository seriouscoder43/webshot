package kube

import (
	"io"
	"net/http"
	"slices"
	"testing"
	"time"
	"uuid"

	"github.com/seriouscoder43/webshot/internal/capture"
	"github.com/seriouscoder43/webshot/internal/store"
	corev1 "k8s.io/api/core/v1"
)

func checkPodRestrictions(t *testing.T, p *corev1.Pod) {
	t.Helper()
	s := &p.Spec
	if p.Kind != "Pod" || p.APIVersion != "v1" || p.Labels["program"] != "captured" ||
		!slices.Equal(p.Finalizers, []string{"webshot.io/termination"}) {
		t.Fatalf("incorrect metadata for %s", p.Name)
	}
	if s.RuntimeClassName == nil || *s.RuntimeClassName != "webshot-capture-ipv4" || s.RestartPolicy != corev1.RestartPolicyNever ||
		*s.TerminationGracePeriodSeconds != 2 ||
		s.AutomountServiceAccountToken == nil || *s.AutomountServiceAccountToken ||
		s.EnableServiceLinks == nil || *s.EnableServiceLinks ||
		s.HostNetwork || s.HostPID || s.HostIPC {
		t.Fatalf("unexpected runtime settings for %s", p.Name)
	}
	if s.NodeName != "" || s.NodeSelector[corev1.LabelOSStable] != "linux" || s.NodeSelector[CaptureNodeLabel] != "true" {
		t.Fatalf("%s can escape the designated Linux pool or bypass scheduling", p.Name)
	}
	terms := s.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	if len(terms) != 1 || len(terms[0].MatchExpressions) != 1 {
		t.Fatalf("%s requires one architecture constraint", p.Name)
	}
	arch := terms[0].MatchExpressions[0]
	if arch.Key != corev1.LabelArchStable || arch.Operator != corev1.NodeSelectorOpIn || !slices.Equal(arch.Values, []string{"amd64", "arm64"}) {
		t.Fatalf("unexpected architecture constraint for %s: %v", p.Name, arch)
	}
	sc := s.SecurityContext
	if !*sc.RunAsNonRoot || *sc.RunAsUser != 1000 || *sc.RunAsGroup != 1000 || *sc.FSGroup != 1000 ||
		sc.SeccompProfile.Type != corev1.SeccompProfileTypeLocalhost || *sc.SeccompProfile.LocalhostProfile != "profile" {
		t.Fatalf("unexpected Pod security context for %s", p.Name)
	}
	if len(s.Containers) != 1 || s.Containers[0].Image != "captured" {
		t.Fatalf("unexpected containers for %s", p.Name)
	}
	container := &s.Containers[0]
	security := container.SecurityContext
	if security.AllowPrivilegeEscalation == nil || *security.AllowPrivilegeEscalation || !*security.ReadOnlyRootFilesystem ||
		!slices.Equal(security.Capabilities.Drop, []corev1.Capability{"ALL"}) {
		t.Fatalf("unexpected container security context for %s", p.Name)
	}
	for _, resources := range []corev1.ResourceList{container.Resources.Requests, container.Resources.Limits} {
		if len(resources) != 1 || resources.StorageEphemeral().Value() != 64<<20 {
			t.Fatalf("%s resources = %v, want only scratch storage", p.Name, resources)
		}
	}
}

func TestCapturePod(t *testing.T) {
	// Echo the actual create request to check which fields reach the API server.
	c := testClient(t, func(r *http.Request) (int, string) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		if r.Method != "POST" || r.URL.Path != "/api/v1/namespaces/captures/pods" {
			t.Fatalf("unexpected create request: %s %s", r.Method, r.URL)
		}
		return 201, string(data)
	})
	c.Config.Image, c.Config.SeccompProfile, c.Config.Generation = "captured", "profile", "generation"
	a := store.Attempt{JobID: uuid.New(), AttemptID: uuid.New()}
	pod, err := c.Create(t.Context(), a, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	checkPodRestrictions(t, pod)
	if pod.Name != Name(a.AttemptID) || len(pod.Labels) != 2 || pod.Labels["webshot-job"] != a.JobID.String() ||
		len(pod.Spec.NodeSelector) != 3 || pod.Spec.NodeSelector[IsolationLabel] != c.Config.Generation ||
		len(pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0].MatchFields) != 0 ||
		*pod.Spec.ActiveDeadlineSeconds != 60 {
		t.Fatal("incorrect capture identity or scheduling")
	}
	if len(pod.Spec.Volumes) != 2 || len(pod.Spec.Containers[0].VolumeMounts) != 3 {
		t.Fatal("expected capture scratch space and the attempt Secret")
	}
	server, err := capture.ResolveServiceURL(t.Context(), c.Config.ProtocolURL)
	if err != nil {
		t.Fatal(err)
	}
	work, secret := pod.Spec.Volumes[0].EmptyDir, pod.Spec.Volumes[1].Secret
	container := &pod.Spec.Containers[0]
	if work.Medium != corev1.StorageMediumMemory || work.SizeLimit.Value() != 64<<20 ||
		secret.SecretName != pod.Name || *secret.DefaultMode != 0o440 || !container.VolumeMounts[2].ReadOnly ||
		!slices.Equal(container.Args, []string{"--server", server, "--token-file", "/attempt/token", "--browser-ca", "/attempt/egress-ca.crt"}) {
		t.Fatal("incorrect capture scratch space or credentials")
	}
}

func TestProbePod(t *testing.T) {
	cfg := PodConfig{Image: "captured", SeccompProfile: "profile", ScratchMiB: 64}
	args := []string{"--probe", "--hold-probe"}
	probe := cfg.ProbePod("probe", "node-1", args, 5*time.Second)
	checkPodRestrictions(t, probe)
	fields := probe.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0].MatchFields
	if len(fields) != 1 || fields[0].Key != "metadata.name" || fields[0].Operator != corev1.NodeSelectorOpIn ||
		!slices.Equal(fields[0].Values, []string{"node-1"}) || len(probe.Spec.NodeSelector) != 2 || *probe.Spec.ActiveDeadlineSeconds != 5 {
		t.Fatal("probe must select its target without requiring prior verification")
	}
	if len(probe.Labels) != 2 || probe.Labels["webshot-probe"] != "true" || len(probe.Spec.Volumes) != 0 ||
		len(probe.Spec.Containers[0].VolumeMounts) != 0 || !slices.Equal(probe.Spec.Containers[0].Args, args) {
		t.Fatal("probe must run without capture identity or credentials")
	}
}

func TestMatchesRequiresDeadline(t *testing.T) {
	c := Client{Config: capture.Config{Generation: "generation"}}
	p := capturePod(c.Config, store.Attempt{}, time.Millisecond)
	if !c.Matches(p, time.Millisecond) || *p.Spec.ActiveDeadlineSeconds != 1 {
		t.Fatal("short captures need a one-second Pod deadline")
	}
	p.Spec.ActiveDeadlineSeconds = nil
	if c.Matches(p, time.Millisecond) {
		t.Fatal("accepted a Pod with no deadline")
	}
}
