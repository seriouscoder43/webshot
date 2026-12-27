package isolation

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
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

func testController(t *testing.T, nodes []node, installed map[string]bool) (*controller, func() bool) {
	t.Helper()
	s := Config{Generation: strings.Repeat("a", 40), SeccompProfile: "profile", PrepareImage: "prepare"}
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
		case strings.HasSuffix(r.URL.Path, "/proxy/configz"):
			// Fail the PID check before the verifier needs cluster DNS.
			w.Write([]byte(`{"kubeletconfig":{"podPidsLimit":257}}`))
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
	nodes := []node{captureNode("intel", "amd64"), captureNode("arm", "arm64")}
	installed := map[string]bool{"intel": true, "arm": true}
	v, step := testController(t, nodes, installed)
	s := v.settings
	// Supply probe results directly while testing label changes.
	v.busy = &node{}
	nodes[0].Metadata.Labels[eligibility] = "old-generation"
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

func TestRenewal(t *testing.T) {
	nodes := []node{captureNode("intel", "amd64")}
	n := &nodes[0]
	v, step := testController(t, nodes, map[string]bool{"intel": true})
	v.started, v.initial = true, false
	n.Metadata.Labels[eligibility] = v.settings.Generation
	v.passed["intel"] = verified{n.identity(), time.Now().Add(-7 * time.Minute)}
	if !step() || v.busy != nil {
		t.Fatal("renewal started early")
	}
	old := verified{n.identity(), time.Now().Add(-8 * time.Minute)}
	v.passed["intel"] = old
	if !step() || v.busy == nil || n.Metadata.Labels[eligibility] != v.settings.Generation || v.passed["intel"] != old {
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
	if step() || n.Metadata.Labels[eligibility] != "" || v.busy != nil {
		t.Fatal("failed renewal should revoke eligibility before retrying")
	}
}

func TestPendingRenewal(t *testing.T) {
	for _, tc := range []struct {
		name     string
		age      time.Duration
		ready    string
		eligible bool
	}{
		{"valid pass", 9 * time.Minute, "True", true},
		{"expired pass", 10 * time.Minute, "True", false},
		{"readiness lost", 9 * time.Minute, "False", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nodes := []node{captureNode("intel", "amd64")}
			n := &nodes[0]
			v, step := testController(t, nodes, map[string]bool{"intel": true})
			v.started, v.initial = true, false
			n.Metadata.Labels[eligibility] = v.settings.Generation
			v.passed["intel"] = verified{n.identity(), time.Now().Add(-tc.age)}
			v.busy, v.cancel = n, func() {}
			n.Status.Conditions[0].Status = tc.ready
			healthy := step()
			labeled := n.Metadata.Labels[eligibility] == v.settings.Generation
			if healthy != tc.eligible || labeled != tc.eligible {
				t.Fatal("incorrect eligibility while renewal was in progress")
			}
			n.Status.Conditions[0].Status = "True"
			before := time.Now()
			v.finish(outcome{node: *n})
			if tc.ready == "False" {
				if _, ok := v.passed["intel"]; ok {
					t.Fatal("a cancelled renewal restored a stale pass")
				}
				return
			}
			if !step() || n.Metadata.Labels[eligibility] != v.settings.Generation || v.passed["intel"].at.Before(before) || v.busy != nil {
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
