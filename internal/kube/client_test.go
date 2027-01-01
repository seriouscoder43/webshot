package kube

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/seriouscoder43/webshot/internal/capture"
	"github.com/seriouscoder43/webshot/internal/store"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

type testTransport func(*http.Request) (int, string)

func (f testTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		defer r.Body.Close()
	}
	status, body := f(r)
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func testClient(t testing.TB, transport testTransport) *Client {
	t.Helper()
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("first"), 0600); err != nil {
		t.Fatal(err)
	}
	return &Client{
		HTTP: &http.Client{Transport: transport},
		Config: capture.Config{
			API: "https://kubernetes.test", TokenFile: token, Namespace: "captures",
			ProtocolURL: "http://10.0.0.1:8082", ScratchMiB: 64,
		},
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

func TestCreateRejection(t *testing.T) {
	for _, tc := range []struct {
		status   int
		rejected bool
	}{
		{403, true}, {404, false}, {408, false}, {409, false}, {422, true}, {429, true}, {503, false},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			calls := 0
			c := testClient(t, func(r *http.Request) (int, string) {
				calls++
				return tc.status, "private diagnostics"
			})
			_, err := c.Create(t.Context(), store.Attempt{}, time.Minute)
			if calls != 1 || err == nil || strings.Contains(err.Error(), "private") ||
				CreationRejected(err) != tc.rejected || errors.Is(err, ErrNotFound) != (tc.status == 404) {
				t.Fatalf("unexpected creation outcome after %d requests: %v", calls, err)
			}
		})
	}
}

func TestPodsPagination(t *testing.T) {
	var c *Client
	c = testClient(t, func(r *http.Request) (int, string) {
		q := r.URL.Query()
		if r.Method != "GET" || q.Get("limit") != "100" || q.Get("labelSelector") != "program=captured" {
			t.Fatalf("unexpected list: %s %s", r.Method, r.URL)
		}
		switch r.Header.Get("Authorization") {
		case "Bearer first":
			if err := os.WriteFile(c.Config.TokenFile, []byte("second\n"), 0600); err != nil {
				t.Fatal(err)
			}
			return 200, `{"metadata":{"continue":"next+/="},"items":[{"metadata":{"name":"one","uid":"1"}}]}`
		case "Bearer second":
			if q.Get("continue") != "next+/=" {
				t.Fatalf("lost continuation token: %s", r.URL)
			}
			return 200, `{"items":[{"metadata":{"name":"two","uid":"2"}}]}`
		}
		t.Fatal("unexpected bearer token")
		return 0, ""
	})
	pods, err := c.Pods(t.Context())
	if err != nil || len(pods) != 2 || pods["one"].UID != "1" || pods["two"].UID != "2" {
		t.Fatalf("incorrect Pod snapshot: %v %v", pods, err)
	}
}

func TestFinalize(t *testing.T) {
	for _, remaining := range [][]string{{}, {"other.example/keep"}} {
		p := corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			UID: "uid", ResourceVersion: "42", Finalizers: append(slices.Clone(remaining), terminationFinalizer),
		}}
		data, err := json.Marshal(&p)
		if err != nil {
			t.Fatal(err)
		}
		patched := false
		c := testClient(t, func(r *http.Request) (int, string) {
			if r.Method == "GET" {
				return 200, string(data)
			}
			if r.Method != "PATCH" || r.Header.Get("Content-Type") != string(types.MergePatchType) {
				t.Fatalf("unexpected request: %s %s", r.Method, r.URL)
			}
			var patch metav1.PartialObjectMetadata
			if err := json.UnmarshalRead(r.Body, &patch, json.RejectUnknownMembers(true)); err != nil {
				t.Fatal(err)
			}
			if patch.UID != p.UID || patch.ResourceVersion != p.ResourceVersion ||
				patch.Finalizers == nil || !slices.Equal(patch.Finalizers, remaining) {
				t.Fatalf("unexpected finalizer patch: %+v", patch)
			}
			patched = true
			return 200, ""
		})
		if err := c.Finalize(t.Context(), store.Attempt{PodUID: string(p.UID)}); err != nil || !patched {
			t.Fatalf("finalization failed: %v", err)
		}
	}
}

// BenchmarkPods measures dispatch's list and decode work without API server latency.
func BenchmarkPods(b *testing.B) {
	for _, count := range []int{1, 100} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			cfg := capture.Config{Image: "captured", SeccompProfile: "profile", Generation: "generation", ScratchMiB: 64}
			var page corev1.PodList
			for range count {
				a := store.Attempt{JobID: uuid.New(), AttemptID: uuid.New()}
				p := capturePod(cfg, a, time.Minute)
				p.UID = types.UID(uuid.New().String())
				p.Status.Phase = corev1.PodPending
				page.Items = append(page.Items, *p)
			}
			data, err := json.Marshal(&page, json.OmitZeroStructFields(true))
			if err != nil {
				b.Fatal(err)
			}
			body := string(data)
			c := testClient(b, func(*http.Request) (int, string) { return 200, body })
			b.ReportAllocs()
			b.SetBytes(int64(len(data)))
			for b.Loop() {
				if pods, err := c.Pods(b.Context()); err != nil || len(pods) != count {
					b.Fatalf("got %d Pods: %v", len(pods), err)
				}
			}
		})
	}
}
