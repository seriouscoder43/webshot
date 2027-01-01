package isolation

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type probeTransport func(*http.Request) (*http.Response, error)

func (f probeTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func testClient(t *testing.T, h *http.Client, api string) client {
	t.Helper()
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("token"), 0600); err != nil {
		t.Fatal(err)
	}
	return client{http: h, api: api, tokenFile: token}
}

func TestCreateProbe(t *testing.T) {
	const exceeded = `{"reason":"Forbidden","message":"pods \"isolation-test\" is forbidden: exceeded quota: probe-budget, requested: count/pods=1, used: count/pods=1, limited: count/pods=1"}`
	type response struct {
		code int
		body string
	}
	quota := response{403, exceeded}
	denied := response{403, `{"reason":"Forbidden","message":"cannot create resource pods"}`}
	for _, tc := range []struct {
		name      string
		replies   []response
		timeout   time.Duration
		wantCalls int
		wantTime  time.Duration
	}{
		{"quota released", []response{quota, quota, {201, ""}}, 0, 3, 300 * time.Millisecond},
		{"quota exhausted", []response{quota}, 0, 6, 5 * time.Second},
		{"caller timeout", []response{quota}, 50 * time.Millisecond, 1, 50 * time.Millisecond},
		{"permission denied", []response{denied}, 0, 1, 0},
		{"permission changed", []response{quota, denied}, 0, 2, 100 * time.Millisecond},
		{"other quota", []response{{403, strings.Replace(exceeded, "probe-budget", "probe-budget-other", 1)}}, 0, 1, 0},
		{"wrong reason", []response{{403, strings.Replace(exceeded, "Forbidden", "Invalid", 1)}}, 0, 1, 0},
		{"malformed", []response{{403, "exceeded quota: probe-budget,"}}, 0, 1, 0},
		{"conflict", []response{{409, ""}}, 0, 1, 0},
		{"rate limit", []response{{429, exceeded}}, 0, 1, 0},
		{"server error", []response{{500, exceeded}}, 0, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				transport := probeTransport(func(r *http.Request) (*http.Response, error) {
					defer r.Body.Close()
					data, err := io.ReadAll(r.Body)
					if err != nil || r.Method != "POST" || r.URL.Path != probePath || string(data) != `{"metadata":{"name":"isolation-test"}}` {
						t.Fatalf("unexpected probe creation: %s %s %s (%v)", r.Method, r.URL, data, err)
					}
					reply := tc.replies[min(calls, len(tc.replies)-1)]
					calls++
					return &http.Response{StatusCode: reply.code, Body: io.NopCloser(strings.NewReader(reply.body))}, nil
				})
				c := testClient(t, &http.Client{Transport: transport}, "https://kubernetes.test")
				ctx := t.Context()
				if tc.timeout > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tc.timeout)
					defer cancel()
				}
				start := time.Now()
				err := c.createProbe(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "isolation-test"}})
				last := tc.replies[len(tc.replies)-1]
				if last.code == 201 {
					if err != nil {
						t.Fatal(err)
					}
				} else if rejection, ok := errors.AsType[*httpError](err); !ok || rejection.status != last.code {
					t.Fatalf("expected HTTP %d, got %v", last.code, err)
				}
				if errors.Is(err, context.DeadlineExceeded) != (last == quota) {
					t.Fatalf("unexpected retry timeout result: %v", err)
				}
				if elapsed := time.Since(start); elapsed != tc.wantTime || calls != tc.wantCalls {
					t.Fatalf("got %d calls in %s, want %d in %s", calls, elapsed, tc.wantCalls, tc.wantTime)
				}
			})
		})
	}
}

func TestProbeRetainsUnconfirmedTermination(t *testing.T) {
	var pod corev1.Pod
	pod.UID = "retained-probe"
	pod.Status.Phase = "Failed"
	mutations := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			mutations++
			http.Error(w, "unexpected mutation", 500)
			return
		}
		json.MarshalWrite(w, pod)
	}))
	defer server.Close()
	c := testClient(t, server.Client(), server.URL)
	for range 2 {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		err := c.probe(ctx, Config{}, captureNode("node", "arm64"), []string{"--probe"}, false)
		cancel()
		if err == nil {
			t.Fatal("unconfirmed probe counted as successful")
		}
	}
	if mutations != 0 {
		t.Fatal("restart removed or replaced an unconfirmed probe")
	}
}

func TestProbeLifecycle(t *testing.T) {
	for _, tc := range []struct {
		stage    string
		deadline bool
		seconds  int64
		args     []string
	}{
		{"restrictions", false, 60, []string{"--probe"}},
		{"termination", true, 5, []string{"--probe", "--hold-probe"}},
	} {
		t.Run(tc.stage, func(t *testing.T) {
			var path, result string
			var patched, deleted bool
			transport := probeTransport(func(r *http.Request) (*http.Response, error) {
				if r.Body != nil {
					defer r.Body.Close()
				}
				code, body := 200, ""
				switch {
				case r.Method == "GET" && r.URL.Path == probePath:
					body = `{"items":[]}`
				case r.Method == "GET" && path == "":
					path, code = r.URL.Path, 404
				case r.Method == "POST" && r.URL.Path == probePath:
					var p corev1.Pod
					if err := json.UnmarshalRead(r.Body, &p, json.RejectUnknownMembers(true)); err != nil {
						t.Fatal(err)
					}
					if probePath+"/"+p.Name != path || *p.Spec.ActiveDeadlineSeconds != tc.seconds ||
						len(p.Spec.Volumes) != 0 || len(p.Spec.Containers[0].VolumeMounts) != 0 {
						t.Fatal("incorrect probe name, deadline or volumes")
					}
					p.UID, p.ResourceVersion = "probe-uid", "17"
					term := &corev1.ContainerStateTerminated{ContainerID: "containerd://test", FinishedAt: metav1.Now()}
					p.Status.Phase = corev1.PodSucceeded
					if tc.deadline {
						p.Status.Phase, p.Status.Reason, term.ExitCode = corev1.PodFailed, "DeadlineExceeded", 137
					}
					p.Status.ContainerStatuses = []corev1.ContainerStatus{{State: corev1.ContainerState{Terminated: term}}}
					data, err := json.Marshal(&p)
					if err != nil {
						t.Fatal(err)
					}
					code, result = 201, string(data)
				case r.Method == "GET" && r.URL.Path == path:
					body = result
				case r.Method == "PATCH" && r.URL.Path == path:
					var patch metav1.PartialObjectMetadata
					if err := json.UnmarshalRead(r.Body, &patch); err != nil || patch.UID != "probe-uid" ||
						patch.ResourceVersion != "17" || patch.Finalizers == nil || len(patch.Finalizers) != 0 {
						t.Fatalf("incorrect finalizer removal: %+v %v", patch, err)
					}
					patched = true
				case r.Method == "DELETE" && r.URL.Path == path && patched:
					var options metav1.DeleteOptions
					if err := json.UnmarshalRead(r.Body, &options); err != nil || options.Preconditions == nil ||
						options.Preconditions.UID == nil || *options.Preconditions.UID != "probe-uid" {
						t.Fatalf("incorrect deletion precondition: %+v %v", options, err)
					}
					deleted = true
				default:
					t.Fatalf("unexpected request: %s %s", r.Method, r.URL)
				}
				return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			c := testClient(t, &http.Client{Transport: transport}, "https://kubernetes.test")
			cfg := Config{Generation: "generation", Image: "captured", ScratchMiB: 64, SeccompProfile: "profile"}
			if err := c.probe(t.Context(), cfg, captureNode("node", "arm64"), tc.args, tc.deadline); err != nil || !deleted {
				t.Fatalf("probe did not complete cleanup: %v", err)
			}
		})
	}
}
