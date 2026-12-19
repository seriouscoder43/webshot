package isolation

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func captureNode(name, arch string) node {
	var n node
	n.Metadata.Name = name
	n.Metadata.UID = name + "-uid"
	n.Metadata.ResourceVersion = "1"
	n.Metadata.Labels = map[string]string{
		"kubernetes.io/os": "linux", "kubernetes.io/arch": arch,
		"webshot.io/capture-node": "true",
	}
	n.Status.NodeInfo.OS = "linux"
	n.Status.NodeInfo.Architecture = arch
	n.Status.NodeInfo.BootID = "boot-1"
	n.Status.Conditions = []condition{{Type: "Ready", Status: "True"}}
	return n
}

func TestNodeLifecycle(t *testing.T) {
	nodes := []node{captureNode("intel", "amd64"), captureNode("arm", "arm64")}
	s := Config{Generation: strings.Repeat("a", 40), SeccompProfile: "profile", PrepareImage: "prepare"}
	installed := map[string]bool{"intel": true, "arm": true}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "PATCH":
			var patch struct {
				Metadata struct {
					Labels map[string]*string `json:"labels"`
				} `json:"metadata"`
			}
			if err := json.UnmarshalRead(r.Body, &patch); err != nil {
				t.Error(err)
			}
			name := strings.TrimPrefix(r.URL.Path, "/api/v1/nodes/")
			for i := range nodes {
				if nodes[i].Metadata.Name == name {
					value := patch.Metadata.Labels[eligibility]
					delete(nodes[i].Metadata.Labels, eligibility)
					if value != nil {
						nodes[i].Metadata.Labels[eligibility] = *value
					}
				}
			}
		case r.URL.Path == "/api/v1/nodes":
			json.MarshalWrite(w, map[string]any{"items": nodes})
		case r.URL.Path == "/api/v1/namespaces/webshot-node-preparation/pods":
			var pods []any
			for name, ok := range installed {
				if ok {
					pods = append(pods, map[string]any{
						"metadata": map[string]any{
							"annotations":     map[string]string{"webshot.io/seccomp-profile": s.SeccompProfile},
							"ownerReferences": []any{map[string]string{"kind": "DaemonSet", "name": "webshot-profile"}},
						},
						"spec":   map[string]any{"nodeName": name, "containers": []any{map[string]string{"image": s.PrepareImage}}},
						"status": map[string]any{"conditions": []condition{{Type: "Ready", Status: "True"}}},
					})
				}
			}
			json.MarshalWrite(w, map[string]any{"items": pods})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			http.Error(w, "unexpected request", 500)
		}
	}))
	defer server.Close()
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("test-token"), 0600); err != nil {
		t.Fatal(err)
	}
	v := controller{
		client:   client{http: server.Client(), api: server.URL, tokenFile: token},
		settings: s, passed: map[string]verified{}, initial: true,
		// Probe completion is supplied below; this test exercises API reconciliation.
		busy: &node{}, cancel: func() {},
	}
	nodes[0].Metadata.Labels[eligibility] = "old-generation"
	step := func() bool {
		t.Helper()
		ok, err := v.step(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if step() || nodes[0].Metadata.Labels[eligibility] != "" {
		t.Fatal("startup did not revoke prior eligibility")
	}
	v.passed["intel"] = verified{nodes[0].identity(), time.Now()}
	if step() || nodes[0].Metadata.Labels[eligibility] != "" {
		t.Fatal("nodes became eligible before both architectures passed verification")
	}
	v.passed["arm"] = verified{nodes[1].identity(), time.Now()}
	if !step() || nodes[0].Metadata.Labels[eligibility] != s.Generation || nodes[1].Metadata.Labels[eligibility] != s.Generation {
		t.Fatal("verified nodes of both architectures should be eligible")
	}
	nodes[1].Status.NodeInfo.BootID = "boot-2"
	if step() || nodes[1].Metadata.Labels[eligibility] != "" || nodes[0].Metadata.Labels[eligibility] != s.Generation {
		t.Fatal("reboot did not revoke only the changed node")
	}
	v.passed["arm"] = verified{nodes[1].identity(), time.Now()}
	if !step() || nodes[1].Metadata.Labels[eligibility] != s.Generation {
		t.Fatal("rebooted node did not regain eligibility after verification")
	}
	installed["arm"] = false
	if step() || nodes[1].Metadata.Labels[eligibility] != "" {
		t.Fatal("prepare-node failure did not revoke eligibility")
	}
	installed["arm"] = true
	v.passed["arm"] = verified{nodes[1].identity(), time.Now().Add(-11 * time.Minute)}
	nodes[1].Metadata.Labels[eligibility] = s.Generation
	if step() || nodes[1].Metadata.Labels[eligibility] != "" {
		t.Fatal("expired verification retained eligibility")
	}
	nodes[1].Status.Conditions[0].Status = "False"
	v.passed["arm"] = verified{nodes[1].identity(), time.Now()}
	nodes[1].Metadata.Labels[eligibility] = s.Generation
	if step() || nodes[1].Metadata.Labels[eligibility] != "" {
		t.Fatal("unready node retained eligibility")
	}
	nodes[0].Metadata.Labels["webshot.io/capture-node"] = "false"
	if step() || nodes[0].Metadata.Labels[eligibility] != "" {
		t.Fatal("removed capture designation retained eligibility")
	}
}

func TestUnsupportedNodes(t *testing.T) {
	for _, arch := range []string{"amd64", "arm64", "386", "arm", "riscv64", ""} {
		n := captureNode("node", arch)
		if n.supported() != (arch == "amd64" || arch == "arm64") {
			t.Fatalf("incorrect supported architecture: %s", arch)
		}
	}
	n := captureNode("node", "amd64")
	n.Metadata.Labels["kubernetes.io/arch"] = "arm64"
	if n.supported() {
		t.Fatal("mismatched architecture was accepted")
	}
}
