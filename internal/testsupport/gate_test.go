package testsupport

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestGatesAreIsolated(t *testing.T) {
	for _, fault := range []string{
		"pass",
		"refuse",
		"delay",
	} {
		t.Run(
			fault,
			func(t *testing.T) {
				t.Parallel()
				upstream := httptest.NewServer(
					http.HandlerFunc(
						func(w http.ResponseWriter, r *http.Request) {
							w.WriteHeader(204)
						},
					),
				)
				defer upstream.Close()

				gate, err := NewGate(t.Context(), strings.TrimPrefix(upstream.URL, "http://"))
				if err != nil {
					t.Fatal(err)
				}

				defer gate.Close()

				if fault == "refuse" {
					gate.Refuse(true)
				}

				if fault == "delay" {
					gate.Delay(0, time.Second)
				}

				client := &http.Client{Timeout: 200 * time.Millisecond}
				response, err := client.Get("http://" + gate.Address())
				if response != nil {
					response.Body.Close()
				}

				if (err == nil) != (fault == "pass") {
					t.Fatalf(
						"fault %s returned %v",
						fault,
						err,
					)
				}

				gate.Refuse(false)
				gate.Delay(0, 0)
				gate.Disconnect()
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()

				request, _ := http.NewRequestWithContext(
					ctx,
					"GET",
					"http://"+gate.Address(),
					nil,
				)
				response, err = client.Do(request)
				if err != nil {
					t.Fatal(err)
				}

				response.Body.Close()

				if response.StatusCode != 204 {
					t.Fatal(response.Status)
				}
			},
		)
	}
}
