//go:build integration

package integration

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/seriouscoder43/webshot/internal/store"
	"github.com/seriouscoder43/webshot/sql"
)

// Set up an attempt independently of queue order for tests that exercise
// expiry, uploads or egress directly.
func reserveTestAttempt(t *testing.T, db *store.Store, id uuid.UUID) {
	t.Helper()
	token := make([]byte, 32)
	if _, err := rand.Read(token); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Shared.Exec(t.Context(), sql.Query("insert_attempt"), id, uuid.New(), hex.EncodeToString(token)); err != nil {
		t.Fatal(err)
	}
}

func startTestAttempt(ctx context.Context, db *store.Store, id uuid.UUID, deadline time.Time) error {
	attempt, err := db.Attempt(ctx, id)
	if err != nil {
		return err
	}
	attempt.PodUID = "test-pod"
	if _, err := db.Shared.Exec(ctx, sql.Query("set_capture_pod_uid"), attempt.AttemptID, attempt.PodUID); err != nil {
		return err
	}
	issued, err := db.StartAttempt(ctx, attempt, deadline)
	if err != nil {
		return err
	}
	if issued.IsZero() {
		return fmt.Errorf("test attempt %s did not start", id)
	}
	return nil
}

func TestOnePendingCaptureAcrossReplicas(t *testing.T) {
	ctx := t.Context()
	db, c := database(t)
	replicas := []*store.Store{db, openTestStore(t, c)}
	const count = 12
	var jobs []uuid.UUID
	for range count {
		job, _, err := db.CreateJob(ctx, mustLink(t, "example.com"), 0, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		jobs = append(jobs, job.ID)
	}
	for i, id := range jobs {
		// Both replicas saw room for a Pod before either tried to reserve it.
		var wg sync.WaitGroup
		staged := make(chan *store.Reservation, len(replicas))
		for _, replica := range replicas {
			wg.Go(func() {
				a, err := replica.Stage(ctx)
				if err != nil {
					t.Error(err)
				} else if a != nil {
					staged <- a
				}
			})
		}
		wg.Wait()
		if len(staged) != 1 {
			t.Fatalf("reserved %d jobs in one pass", len(staged))
		}
		a := <-staged
		if a.JobID != id || a.Deadline != nil || a.Status != "pending" {
			t.Fatalf("expected pending job %s, got %+v", id, a)
		}
		active, err := db.Active(ctx)
		if err != nil || len(active) != i+1 || active[i] != *a {
			t.Fatalf("expected %d running and one pending: %v %v", i, active, err)
		}
		if err := startTestAttempt(ctx, db, id, time.Now().Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		job, err := db.Job(ctx, id)
		if err != nil || job.Status != "running" || job.StartedAt == nil {
			t.Fatalf("start capture: %+v %v", job, err)
		}
	}
	if staged, err := db.Stage(ctx); err != nil || staged != nil {
		t.Fatalf("staging reserved jobs: %v %v", staged, err)
	}
}

func TestRevokedAttemptCannotStart(t *testing.T) {
	db, _ := database(t)
	job, _, err := db.CreateJob(t.Context(), mustLink(t, "example.com"), 0, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	staged, err := db.Stage(t.Context())
	if err != nil || staged == nil || staged.JobID != job.ID {
		t.Fatalf("stage: %v %v", staged, err)
	}
	if err := db.Revoke(t.Context(), job.ID); err != nil {
		t.Fatal(err)
	}
	a := store.Attempt{JobID: job.ID, AttemptID: staged.AttemptID, PodUID: "test-pod"}
	if _, err := db.Shared.Exec(t.Context(), sql.Query("set_capture_pod_uid"), a.AttemptID, a.PodUID); err != nil {
		t.Fatal(err)
	}
	issued, err := db.StartAttempt(t.Context(), a, time.Now().Add(time.Minute))
	if err != nil || !issued.IsZero() {
		t.Fatalf("revoked attempt started: %v %v", issued, err)
	}
}

func TestPendingDeadline(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, _ := database(t)
	create := func() uuid.UUID {
		t.Helper()
		job, _, err := db.CreateJob(ctx, mustLink(t, "example.com"), 0, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		return job.ID
	}
	queued, replacing, creating := create(), create(), create()
	for _, id := range []uuid.UUID{queued, replacing, creating} {
		reserveTestAttempt(t, db, id)
	}
	unstaged := create()
	if _, err := db.Shared.Exec(ctx, "update capture_attempt set pod_uid = 'pod' where job_id <> $1", creating); err != nil {
		t.Fatal(err)
	}
	old, err := db.Attempt(ctx, replacing)
	if err != nil {
		t.Fatal(err)
	}
	lock := acquireAttemptLock(t, db, replacing)
	requested, err := lock.RequestReplacement(ctx, old)
	lock.Unlock()
	if err != nil || !requested {
		t.Fatalf("request replacement: %v", err)
	}

	// A scheduler has read its Pod, but time runs out before it can start.
	waiting, err := db.Attempt(ctx, queued)
	if err != nil {
		t.Fatal(err)
	}
	lock = acquireAttemptLock(t, db, queued)
	defer lock.Unlock()
	if _, err := db.Shared.Exec(ctx, "update crawl_job set deadline = now()"); err != nil {
		t.Fatal(err)
	}
	unrequested, err := db.Attempt(ctx, creating)
	if err != nil {
		t.Fatal(err)
	}
	tag, err := db.Shared.Exec(ctx, sql.Query("set_capture_creation_intent"), unrequested.AttemptID, true)
	if err != nil || tag.RowsAffected() != 0 {
		t.Fatalf("requested a Pod after its deadline: %v", err)
	}
	if err := db.ExpirePending(ctx); err != nil {
		t.Fatal(err)
	}
	if job, err := db.Job(ctx, queued); err != nil || job.Status != "pending" {
		t.Fatalf("expiry ignored the scheduling lock: %+v %v", job, err)
	}
	if issued, err := db.StartAttempt(ctx, waiting, waiting.JobDeadline); err != nil || !issued.IsZero() {
		t.Fatalf("expired attempt started: %v %v", issued, err)
	}
	for _, id := range []uuid.UUID{unstaged, replacing, creating} {
		job, err := db.Job(ctx, id)
		if err != nil || job.Status != "failed" || job.StartedAt != nil ||
			job.Error == nil || job.Error.Error.Message != "capture timed out" {
			t.Fatalf("expired job: %+v %v", job, err)
		}
	}
	if _, err := db.Stage(ctx); err != nil {
		t.Fatal(err)
	}
	active, err := db.Active(ctx)
	if err != nil || len(active) != 3 || !active[1].Replacing || active[1].Status != "failed" {
		t.Fatalf("expected the original reservations to remain until cleanup: %+v %v", active, err)
	}
}
