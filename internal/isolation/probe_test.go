package isolation

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/seriouscoder43/webshot/internal/kube"
)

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
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("token"), 0600); err != nil {
		t.Fatal(err)
	}
	c := client{http: server.Client(), api: server.URL, tokenFile: token}
	for range 2 {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		err := c.probe(ctx, Config{MemoryGiB: 1}, captureNode("node", "arm64"), []string{"--probe"}, false)
		cancel()
		if err == nil {
			t.Fatal("unconfirmed probe counted as successful")
		}
	}
	if mutations != 0 {
		t.Fatal("restart removed or replaced an unconfirmed probe")
	}
}
