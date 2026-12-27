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

	"github.com/seriouscoder43/webshot/internal/kube"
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
		{"server error", []response{{500, exceeded}}, 0, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				transport := probeTransport(func(r *http.Request) (*http.Response, error) {
					defer r.Body.Close()
					data, err := io.ReadAll(r.Body)
					if err != nil || r.Method != "POST" || r.URL.Path != probePath || string(data) != `{"name":"isolation-test"}` {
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
				err := c.createProbe(ctx, map[string]any{"name": "isolation-test"})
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
	var pod kube.Pod
	pod.Metadata.UID = "retained-probe"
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
