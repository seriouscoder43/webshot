package isolation

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/seriouscoder43/webshot/internal/kube"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func captureNode(name, arch string) *corev1.Node {
	n := new(corev1.Node)
	n.Name = name
	n.UID = types.UID(name + "-uid")
	n.ResourceVersion = "1"
	n.Labels = map[string]string{
		"kubernetes.io/os": "linux", "kubernetes.io/arch": arch,
		"webshot.io/capture-node": "true",
	}
	n.Status.NodeInfo.OperatingSystem = "linux"
	n.Status.NodeInfo.Architecture = arch
	n.Status.NodeInfo.BootID = "boot-1"
	n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	return n
}

func testController(t *testing.T, nodes []*corev1.Node, installed map[string]bool) (*controller, func() bool) {
	t.Helper()
	s := Config{Generation: strings.Repeat("a", 40), SeccompProfile: "profile", PrepareImage: "prepare"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "PATCH":
			var patch struct {
				Metadata struct {
					UID             types.UID          `json:"uid"`
					ResourceVersion string             `json:"resourceVersion"`
					Labels          map[string]*string `json:"labels"`
				} `json:"metadata"`
			}
			if err := json.UnmarshalRead(r.Body, &patch); err != nil {
				t.Error(err)
			}
			name := strings.TrimPrefix(r.URL.Path, "/api/v1/nodes/")
			for _, n := range nodes {
				if n.Name == name {
					value, present := patch.Metadata.Labels[kube.IsolationLabel]
					if patch.Metadata.UID != n.UID || patch.Metadata.ResourceVersion != n.ResourceVersion ||
						!present || len(patch.Metadata.Labels) != 1 || r.Header.Get("Content-Type") != string(types.MergePatchType) {
						t.Errorf("unexpected label patch: %+v", patch)
					}
					delete(n.Labels, kube.IsolationLabel)
					if value != nil {
						n.Labels[kube.IsolationLabel] = *value
					}
				}
			}
		case r.URL.Path == "/api/v1/nodes":
			var list corev1.NodeList
			for _, n := range nodes {
				list.Items = append(list.Items, *n)
			}
			json.MarshalWrite(w, &list)
		case strings.HasSuffix(r.URL.Path, "/proxy/configz"):
			// Fail the PID check before the verifier needs cluster DNS.
			w.Write([]byte(`{"kubeletconfig":{"podPidsLimit":257}}`))
		case r.URL.Path == "/api/v1/namespaces/webshot-node-preparation/pods":
			var pods corev1.PodList
			for name, ok := range installed {
				if ok {
					var p corev1.Pod
					p.Annotations = map[string]string{"webshot.io/seccomp-profile": s.SeccompProfile}
					p.OwnerReferences = []metav1.OwnerReference{{Kind: "DaemonSet", Name: "webshot-profile"}}
					p.Spec.NodeName = name
					p.Spec.Containers = []corev1.Container{{Image: s.PrepareImage}}
					p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
					pods.Items = append(pods.Items, p)
				}
			}
			json.MarshalWrite(w, &pods)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			http.Error(w, "unexpected request", 500)
		}
	}))
	t.Cleanup(server.Close)
	v := controller{
		client:   testClient(t, server.Client(), server.URL),
		settings: s, passed: map[string]verified{}, initial: true, results: make(chan outcome, 1),
	}
	t.Cleanup(v.cancelProbe)
	return &v, func() bool {
		t.Helper()
		ok, err := v.step(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
}

func TestNodeLifecycle(t *testing.T) {
	nodes := []*corev1.Node{captureNode("intel", "amd64"), captureNode("arm", "arm64")}
	installed := map[string]bool{"intel": true, "arm": true}
	v, step := testController(t, nodes, installed)
	s := v.settings
	// Supply probe results directly while testing label changes.
	v.busy = &corev1.Node{}
	nodes[0].Labels[kube.IsolationLabel] = "old-generation"
	if step() || nodes[0].Labels[kube.IsolationLabel] != "" {
		t.Fatal("startup did not revoke prior eligibility")
	}
	v.passed["intel"] = verified{nodeIdentity(nodes[0]), time.Now()}
	if step() || nodes[0].Labels[kube.IsolationLabel] != "" {
		t.Fatal("nodes became eligible before both architectures passed verification")
	}
	v.passed["arm"] = verified{nodeIdentity(nodes[1]), time.Now()}
	if !step() || nodes[0].Labels[kube.IsolationLabel] != s.Generation || nodes[1].Labels[kube.IsolationLabel] != s.Generation {
		t.Fatal("verified nodes of both architectures should be eligible")
	}
	nodes[1].Status.NodeInfo.BootID = "boot-2"
	if step() || nodes[1].Labels[kube.IsolationLabel] != "" || nodes[0].Labels[kube.IsolationLabel] != s.Generation {
		t.Fatal("reboot did not revoke only the changed node")
	}
	v.passed["arm"] = verified{nodeIdentity(nodes[1]), time.Now()}
	if !step() || nodes[1].Labels[kube.IsolationLabel] != s.Generation {
		t.Fatal("rebooted node did not regain eligibility after verification")
	}
	installed["arm"] = false
	if step() || nodes[1].Labels[kube.IsolationLabel] != "" {
		t.Fatal("prepare-node failure did not revoke eligibility")
	}
	installed["arm"] = true
	v.passed["arm"] = verified{nodeIdentity(nodes[1]), time.Now().Add(-11 * time.Minute)}
	nodes[1].Labels[kube.IsolationLabel] = s.Generation
	if step() || nodes[1].Labels[kube.IsolationLabel] != "" {
		t.Fatal("expired verification retained eligibility")
	}
	nodes[1].Status.Conditions[0].Status = "False"
	v.passed["arm"] = verified{nodeIdentity(nodes[1]), time.Now()}
	nodes[1].Labels[kube.IsolationLabel] = s.Generation
	if step() || nodes[1].Labels[kube.IsolationLabel] != "" {
		t.Fatal("unready node retained eligibility")
	}
	nodes[0].Labels["webshot.io/capture-node"] = "false"
	if step() || nodes[0].Labels[kube.IsolationLabel] != "" {
		t.Fatal("removed capture designation retained eligibility")
	}
}

func TestRenewal(t *testing.T) {
	nodes := []*corev1.Node{captureNode("intel", "amd64")}
	n := nodes[0]
	v, step := testController(t, nodes, map[string]bool{"intel": true})
	v.started, v.initial = true, false
	n.Labels[kube.IsolationLabel] = v.settings.Generation
	v.passed["intel"] = verified{nodeIdentity(n), time.Now().Add(-7 * time.Minute)}
	if !step() || v.busy != nil {
		t.Fatal("renewal started early")
	}
	old := verified{nodeIdentity(n), time.Now().Add(-8 * time.Minute)}
	v.passed["intel"] = old
	if !step() || v.busy == nil || n.Labels[kube.IsolationLabel] != v.settings.Generation || v.passed["intel"] != old {
		t.Fatal("renewal should start with the previous pass and label intact")
	}
	select {
	case result := <-v.results:
		if result.err == nil || !strings.Contains(result.err.Error(), "podPidsLimit") {
			t.Fatalf("expected a PID check failure, got %v", result.err)
		}
		v.finish(result)
	case <-time.After(3 * time.Second):
		t.Fatal("renewal did not finish")
	}
	if step() || n.Labels[kube.IsolationLabel] != "" || v.busy != nil {
		t.Fatal("failed renewal should revoke eligibility before retrying")
	}
}

func TestPendingRenewal(t *testing.T) {
	for _, tc := range []struct {
		name     string
		age      time.Duration
		ready    corev1.ConditionStatus
		eligible bool
	}{
		{"valid pass", 9 * time.Minute, "True", true},
		{"expired pass", 10 * time.Minute, "True", false},
		{"readiness lost", 9 * time.Minute, "False", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nodes := []*corev1.Node{captureNode("intel", "amd64")}
			n := nodes[0]
			v, step := testController(t, nodes, map[string]bool{"intel": true})
			v.started, v.initial = true, false
			n.Labels[kube.IsolationLabel] = v.settings.Generation
			v.passed["intel"] = verified{nodeIdentity(n), time.Now().Add(-tc.age)}
			v.busy, v.cancel = n, func() {}
			n.Status.Conditions[0].Status = tc.ready
			healthy := step()
			labeled := n.Labels[kube.IsolationLabel] == v.settings.Generation
			if healthy != tc.eligible || labeled != tc.eligible {
				t.Fatal("incorrect eligibility while renewal was in progress")
			}
			n.Status.Conditions[0].Status = "True"
			before := time.Now()
			v.finish(outcome{node: n})
			if tc.ready == "False" {
				if _, ok := v.passed["intel"]; ok {
					t.Fatal("a cancelled renewal restored a stale pass")
				}
				return
			}
			if !step() || n.Labels[kube.IsolationLabel] != v.settings.Generation || v.passed["intel"].at.Before(before) || v.busy != nil {
				t.Fatal("successful renewal did not grant a fresh pass")
			}
		})
	}
}

func TestNextCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := controller{passed: map[string]verified{"node": {at: time.Now()}}}
		time.Sleep(8*time.Minute - time.Second)
		if got := v.nextCheck(); got != time.Second {
			t.Fatalf("renewal check in %s, want 1s", got)
		}
		time.Sleep(2 * time.Minute)
		if got := v.nextCheck(); got != time.Second {
			t.Fatalf("expiry check in %s, want 1s", got)
		}
	})
}

func TestUnsupportedNodes(t *testing.T) {
	for _, arch := range []string{"amd64", "arm64", "386", "arm", "riscv64", ""} {
		n := captureNode("node", arch)
		if supported(n) != (arch == "amd64" || arch == "arm64") {
			t.Fatalf("incorrect supported architecture: %s", arch)
		}
	}
	n := captureNode("node", "amd64")
	n.Labels["kubernetes.io/arch"] = "arm64"
	if supported(n) {
		t.Fatal("mismatched architecture was accepted")
	}
}
