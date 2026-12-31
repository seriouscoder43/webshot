//go:build integration

package integration

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/seriouscoder43/webshot/internal/store"
	"github.com/seriouscoder43/webshot/internal/store/sharedstate"
)

// Set up an attempt independently of queue order for tests that exercise
// expiry, uploads or egress directly.
func reserveTestAttempt(t *testing.T, db *store.Store, id uuid.UUID) {
	t.Helper()
	token := make([]byte, 32)
	if _, err := rand.Read(token); err != nil {
		t.Fatal(err)
	}
	_, err := sharedstate.New(db.Shared).InsertAttempt(t.Context(), sharedstate.InsertAttemptParams{
		JobID:     id,
		AttemptID: uuid.New(),
		Token:     hex.EncodeToString(token),
	})
	if err != nil {
		t.Fatal(err)
	}
}

func startTestAttempt(ctx context.Context, db *store.Store, id uuid.UUID, deadline time.Time) error {
	attempt, err := db.Attempt(ctx, id)
	if err != nil {
		return err
	}
	attempt.PodUID = "test-pod"
	_, err = sharedstate.New(db.Shared).SetCapturePodUID(ctx, sharedstate.SetCapturePodUIDParams{
		AttemptID: attempt.AttemptID,
		PodUID:    attempt.PodUID,
	})
	if err != nil {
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

func TestAttemptAndReservationFields(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, _ := database(t)
	job, _, err := db.CreateJob(ctx, mustLink(t, "example.com/attempt"), 0, 2*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	staged, err := db.Stage(ctx)
	if err != nil || staged == nil || staged.JobID != job.ID {
		t.Fatalf("stage: %+v %v", staged, err)
	}
	pending, err := db.Attempt(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if pending.AttemptID != staged.AttemptID || pending.PodUID != "" || !pending.Reserved || pending.Revoked {
		t.Fatalf("unexpected pending attempt %s for reservation %+v", pending.AttemptID, staged)
	}
	if !pending.JobDeadline.Equal(job.Deadline) || !pending.Deadline.IsZero() {
		t.Fatalf("pending deadlines: job %v, attempt %v", pending.JobDeadline, pending.Deadline)
	}

	// Choose a Pod deadline distinct from the job deadline and save a binary result.
	deadline := job.Deadline.Add(-time.Minute)
	if err := startTestAttempt(ctx, db, job.ID, deadline); err != nil {
		t.Fatal(err)
	}
	payload := []byte{0, 1, 255}
	n, err := sharedstate.New(db.Shared).SubmitCaptureResult(ctx, sharedstate.SubmitCaptureResultParams{
		AttemptID: staged.AttemptID,
		Result:    payload,
	})
	if err != nil || n != 1 {
		t.Fatalf("saved %d results: %v", n, err)
	}

	saved, err := db.AttemptWithResult(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if saved.JobID != job.ID || saved.AttemptID != staged.AttemptID || saved.Token != pending.Token ||
		saved.Status != "running" || saved.Link != job.Link || saved.PodUID != "test-pod" {
		t.Errorf("unexpected attempt %s for job %s and Pod %q", saved.AttemptID, saved.JobID, saved.PodUID)
	}
	if !saved.JobDeadline.Equal(job.Deadline) || !saved.Deadline.Equal(deadline) {
		t.Errorf("running deadlines: job %v, attempt %v", saved.JobDeadline, saved.Deadline)
	}
	if !bytes.Equal(saved.Result, payload) || !saved.Revoked || !saved.Reserved ||
		saved.Terminated || saved.CreationRequested || saved.Replacing {
		t.Errorf("result %x, revoked=%t reserved=%t terminated=%t requested=%t replacing=%t",
			saved.Result, saved.Revoked, saved.Reserved, saved.Terminated, saved.CreationRequested, saved.Replacing)
	}
	active, err := db.Active(ctx)
	if err != nil || len(active) != 1 {
		t.Fatalf("active reservations: %+v %v", active, err)
	}
	r := active[0]
	if r.JobID != job.ID || r.AttemptID != staged.AttemptID || r.PodUID != saved.PodUID ||
		r.Deadline == nil || !r.Deadline.Equal(deadline) || r.Status != "running" ||
		!r.HasResult || r.CreationRequested || r.Replacing {
		t.Errorf("saved reservation: %+v", r)
	}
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
	_, err = sharedstate.New(db.Shared).SetCapturePodUID(t.Context(), sharedstate.SetCapturePodUIDParams{
		AttemptID: a.AttemptID,
		PodUID:    a.PodUID,
	})
	if err != nil {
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
	n, err := sharedstate.New(db.Shared).SetCaptureCreationIntent(ctx, sharedstate.SetCaptureCreationIntentParams{
		AttemptID:         unrequested.AttemptID,
		CreationRequested: true,
	})
	if err != nil || n != 0 {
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
