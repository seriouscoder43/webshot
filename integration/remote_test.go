//go:build integration

package integration

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/seriouscoder43/webshot/internal/archive"
	"github.com/seriouscoder43/webshot/internal/capture"
	"github.com/seriouscoder43/webshot/internal/kube"
	"github.com/seriouscoder43/webshot/internal/link"
	"github.com/seriouscoder43/webshot/internal/remote"
)

func TestPersistedCaptureResultRecovery(t *testing.T) {
	db, c := database(t)
	a := gatewayAttempt(t, db)
	l, err := link.Parse(a.Link, c.URLBytesMax)
	if err != nil {
		t.Fatal(err)
	}

	result := capture.Result{
		Exchange: archive.Exchange{
			SeedURL: l.URL(true),
			PageID:  uuid.New().String(),
			Title:   "recovered",
			Main: archive.Response{
				URL:        l.URL(true),
				Method:     "GET",
				Status:     200,
				StatusText: "OK",
				Headers:    map[string]string{"content-type": "text/html"},
				Body:       []byte("<p>recovered</p>"),
				Time:       time.Now(),
			},
		},
	}
	b, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}

	if _, err = db.Shared.Exec(
		t.Context(),
		"update capture_attempt set result=$2,revoked=true where job_id=$1",
		a.ID,
		b,
	); err != nil {
		t.Fatal(err)
	}

	// A result accepted before restart must not need a live worker or a valid token.
	r := &remote.Runner{
		Config: c,
		DB:     db,
	}
	got, err := r.Capture(capture.WithJob(t.Context(), a.ID), l)
	if err != nil || len(got.WACZ) == 0 {
		t.Fatalf("recovered result: %v", err)
	}

	for _, tc := range []struct {
		code, detail, message string
	}{
		{"timeout", "private endpoint", "capture timed out"},
		{"memory_limit", "private container ID", "capture exceeded RAM limit"},
		{"size_limit", "private path", "capture exceeded archive size limit"},
		{"browser_disconnected", "private websocket", "browser disconnected during capture"},
		{"navigation_failed", "navigation: net::ERR_NAME_NOT_RESOLVED", "navigation: net::ERR_NAME_NOT_RESOLVED"},
		{"navigation_failed", "navigation: seed returned HTTP 503", "navigation: seed returned HTTP 503"},
		{"navigation_failed", "navigation: https://user:password@private.internal/?token=secret", "page navigation failed"},
		{"crawler_failed", "private diagnostic", "capture failed"},
	} {
		b, err := json.Marshal(capture.Result{ErrorCode: tc.code, Error: tc.detail})
		if err != nil {
			t.Fatal(err)
		}

		if _, err := db.Shared.Exec(
			t.Context(),
			"update capture_attempt set result=$2 where job_id=$1",
			a.ID,
			b,
		); err != nil {
			t.Fatal(err)
		}

		_, err = r.Capture(capture.WithJob(t.Context(), a.ID), l)
		code, message := capture.PublicFailure(err)
		if err == nil || code != tc.code || message != tc.message {
			t.Fatalf("recovered failure %q: %q %q, %v", tc.code, code, message, err)
		}
	}
}

func TestReservationWaitsForTerminationEvidence(t *testing.T) {
	db, c := database(t)
	a := gatewayAttempt(t, db)

	if _, err := db.Shared.Exec(
		t.Context(),
		"update capture_attempt set pod_uid='original' where job_id=$1",
		a.ID,
	); err != nil {
		t.Fatal(err)
	}

	var phase atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(
		w http.ResponseWriter,
		r *http.Request,
	) {
		if r.Method == "GET" {
			switch phase.Load() {
			case 0:
				http.NotFound(w, r)
			case 1:
				_, _ = w.Write(
					[]byte(
						`{"metadata":{"uid":"replacement"},"status":{"phase":"Succeeded","containerStatuses":[{"state":{"terminated":{"exitCode":0,"containerID":"containerd://original","finishedAt":"2026-01-01T00:00:00Z","reason":"Completed"}}}]}}`,
					),
				)
			case 2:
				_, _ = w.Write([]byte(`{"metadata":{"uid":"original"},"status":{"phase":"Running"}}`))
			case 4:
				_, _ = w.Write([]byte(`{"metadata":{"uid":"original"},"status":{"phase":"Failed","containerStatuses":[{"state":{"terminated":{"exitCode":137,"containerID":"containerd://original","finishedAt":"2026-01-01T00:00:00Z","reason":"ContainerStatusUnknown"}}}]}}`))
			case 3:
				_, _ = w.Write(
					[]byte(
						`{"metadata":{"uid":"original"},"status":{"phase":"Succeeded","containerStatuses":[{"state":{"terminated":{"exitCode":0,"containerID":"containerd://original","finishedAt":"2026-01-01T00:00:00Z","reason":"Completed"}}}]}}`,
					),
				)
			case 5, 6, 7, 8:
				reasons := map[int32][2]string{
					5: {"", "OOMKilled"},
					6: {"DeadlineExceeded", "Error"},
					7: {"Evicted", "Error"},
					8: {"", "Error"},
				}
				reason := reasons[phase.Load()]
				_, _ = fmt.Fprintf(w,
					`{"metadata":{"uid":"original"},"status":{"phase":"Failed","reason":%q,"message":"private node details","containerStatuses":[{"state":{"terminated":{"exitCode":137,"containerID":"containerd://private","finishedAt":"2026-01-01T00:00:00Z","reason":%q,"message":"private runtime details"}}}]}}`,
					reason[0], reason[1],
				)
			}

			return
		}

		if r.Method == "PATCH" {
			_, _ = w.Write([]byte(`{}`))
			return
		}

		w.WriteHeader(200)
	}))
	defer api.Close()

	token := filepath.Join(t.TempDir(), "token")

	if err := os.WriteFile(token, []byte("controller-test"), 0600); err != nil {
		t.Fatal(err)
	}

	r := &remote.Runner{
		Config: c,
		DB:     db,
		Kube: &kube.Client{
			HTTP: api.Client(),
			Config: capture.Config{
				API:       api.URL,
				Namespace: "captures",
				TokenFile: token,
			},
		},
	}

	if stopped, err := r.Cleanup(t.Context(), a.ID); err != nil || stopped {
		t.Fatalf(
			"missing object released reservation: %v %v",
			stopped,
			err,
		)
	}

	// Even without an observed UID, an ambiguous create must retain capacity.
	if _, err := db.Shared.Exec(
		t.Context(),
		"update capture_attempt set pod_uid=null,creation_requested=true where job_id=$1",
		a.ID,
	); err != nil {
		t.Fatal(err)
	}

	if stopped, err := r.Cleanup(t.Context(), a.ID); err != nil || stopped {
		t.Fatalf(
			"ambiguous creation released reservation: %v %v",
			stopped,
			err,
		)
	}

	if _, err := db.Shared.Exec(
		t.Context(),
		"update capture_attempt set pod_uid='original' where job_id=$1",
		a.ID,
	); err != nil {
		t.Fatal(err)
	}

	phase.Store(1)

	if _, err := r.Cleanup(t.Context(), a.ID); err == nil {
		t.Fatal("replacement pod accepted as termination evidence")
	}

	phase.Store(2)

	if stopped, err := r.Cleanup(t.Context(), a.ID); err != nil || stopped {
		t.Fatalf(
			"delete request released running pod: %v %v",
			stopped,
			err,
		)
	}

	phase.Store(4)

	if stopped, err := r.Cleanup(t.Context(), a.ID); err != nil || stopped {
		t.Fatalf(
			"unknown runtime status released reservation: %v %v",
			stopped,
			err,
		)
	}

	l, err := link.Parse(a.Link, c.URLBytesMax)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		phase   int32
		message string
	}{
		{5, "capture exceeded RAM limit"},
		{6, "capture timed out"},
		{7, "capture worker was evicted"},
		{8, "capture worker exited without a result"},
	} {
		phase.Store(tc.phase)
		_, err := r.Capture(capture.WithJob(t.Context(), a.ID), l)
		_, message := capture.PublicFailure(err)
		if err == nil || message != tc.message {
			t.Fatalf("terminated capture phase %d: %q, %v", tc.phase, message, err)
		}
	}

	phase.Store(3)

	if stopped, err := r.Cleanup(t.Context(), a.ID); err != nil || !stopped {
		t.Fatalf("confirmed termination: %v %v", stopped, err)
	}

	phase.Store(0)

	if stopped, err := r.Cleanup(context.Background(), a.ID); err != nil || !stopped {
		t.Fatalf("lost durable termination evidence: %v %v", stopped, err)
	}
}
