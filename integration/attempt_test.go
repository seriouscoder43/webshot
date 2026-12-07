//go:build integration

package integration

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/seriouscoder43/webshot/internal/store"
	"github.com/seriouscoder43/webshot/sql"
)

func startTestAttempt(ctx context.Context, db *store.Store, id uuid.UUID, deadline time.Time) error {
	attempt := store.Attempt{ID: id, PodUID: "test-worker"}
	if _, err := db.Shared.Exec(ctx, sql.Query("set_capture_pod_uid"), id, attempt.PodUID); err != nil {
		return err
	}
	started, err := db.StartAttempt(ctx, attempt, deadline)
	if err != nil {
		return err
	}
	if !started {
		return fmt.Errorf("test attempt %s did not start", id)
	}
	return nil
}

func TestCaptureAttemptsWaitWithoutCountLimit(t *testing.T) {
	db, _ := database(t)
	const count = 12
	for range count {
		if _, _, err := db.CreateJob(t.Context(), "example.com", 0); err != nil {
			t.Fatal(err)
		}
	}

	var wg sync.WaitGroup
	for range count * 2 {
		wg.Go(func() {
			if _, err := db.Stage(t.Context()); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()

	reservations, err := db.Active(t.Context())
	if err != nil || len(reservations) != count {
		t.Fatalf("stage %d jobs: %v %v", count, reservations, err)
	}

	for _, pending := range reservations {
		if pending.Deadline != nil || pending.Status != "pending" {
			t.Fatalf("staging started the capture clock: %+v", pending)
		}
	}
	if id, err := db.Stage(t.Context()); err != nil || id != uuid.Nil() {
		t.Fatalf("staged the same job twice: %v %v", id, err)
	}

	id := reservations[0].ID
	if err := startTestAttempt(t.Context(), db, id, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	job, err := db.Job(t.Context(), id)
	if err != nil || job.Status != "running" || job.StartedAt == nil {
		t.Fatalf("start capture: %+v %v", job, err)
	}

	id = reservations[1].ID
	if err := db.Revoke(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	a := store.Attempt{ID: id, PodUID: "test-worker"}
	if _, err := db.Shared.Exec(t.Context(), sql.Query("set_capture_pod_uid"), id, a.PodUID); err != nil {
		t.Fatal(err)
	}
	started, err := db.StartAttempt(t.Context(), a, time.Now().Add(time.Minute))
	if err != nil || started {
		t.Fatalf("revoked attempt started: %v %v", started, err)
	}
}
