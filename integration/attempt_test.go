//go:build integration

package integration

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/seriouscoder43/webshot/internal/store"
	"github.com/seriouscoder43/webshot/sql"
)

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

func TestCaptureAttemptsWaitWithoutCountLimit(t *testing.T) {
	db, _ := database(t)
	const count = 12
	var jobs []uuid.UUID
	for range count {
		job, _, err := db.CreateJob(t.Context(), mustLink(t, "example.com"), 0, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		jobs = append(jobs, job.ID)
	}
	staged, err := db.Stage(t.Context(), 10)
	if err != nil {
		t.Fatal(err)
	}
	first, err := db.Active(t.Context())
	if err != nil || len(first) != 10 || !slices.Equal(first, staged) {
		t.Fatalf("first batch: %v %v", first, err)
	}
	for i, a := range first {
		if a.JobID != jobs[i] {
			t.Fatalf("position %d: staged %s instead of %s", i, a.JobID, jobs[i])
		}
	}

	var wg sync.WaitGroup
	for range count * 2 {
		wg.Go(func() {
			if _, err := db.Stage(t.Context(), 1); err != nil {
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
			t.Fatalf("staging started the attempt: %+v", pending)
		}
	}
	if staged, err := db.Stage(t.Context(), 1); err != nil || len(staged) != 0 {
		t.Fatalf("staging reserved jobs: %v %v", staged, err)
	}

	id := reservations[0].JobID
	if err := startTestAttempt(t.Context(), db, id, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	job, err := db.Job(t.Context(), id)
	if err != nil || job.Status != "running" || job.StartedAt == nil {
		t.Fatalf("start capture: %+v %v", job, err)
	}

	id = reservations[1].JobID
	if err := db.Revoke(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	a := store.Attempt{JobID: id, AttemptID: reservations[1].AttemptID, PodUID: "test-pod"}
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
	if _, err := db.Stage(ctx, 3); err != nil {
		t.Fatal(err)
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
	if _, err := db.Stage(ctx, 1); err != nil {
		t.Fatal(err)
	}
	active, err := db.Active(ctx)
	if err != nil || len(active) != 3 || !active[1].Replacing || active[1].Status != "failed" {
		t.Fatalf("expected the original reservations to remain until cleanup: %+v %v", active, err)
	}
}
