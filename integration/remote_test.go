//go:build integration

package integration

import (
	"context"
	"encoding/json/v2"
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

	phase.Store(3)

	if stopped, err := r.Cleanup(t.Context(), a.ID); err != nil || !stopped {
		t.Fatalf("confirmed termination: %v %v", stopped, err)
	}

	phase.Store(0)

	if stopped, err := r.Cleanup(context.Background(), a.ID); err != nil || !stopped {
		t.Fatalf("lost durable termination evidence: %v %v", stopped, err)
	}
}
