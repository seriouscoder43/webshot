package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/seriouscoder43/webshot/internal/capture"
	"github.com/seriouscoder43/webshot/internal/store/sharedstate"
)

var ErrQueueFull = errors.New("capture queue is full")

// AttemptID names the Pod and Secret. JobID stays fixed across replacements.
// A zero Deadline means webshotd has not issued the Secret needed to start captured.
// JobDeadline runs from submission, even before a Pod exists.
// Reserved keeps the attempt visible to webshotd until cleanup completes.
type Attempt struct {
	JobID, AttemptID              uuid.UUID
	Status                        string
	Link, Token, PodUID           string
	JobDeadline, Deadline         time.Time
	Revoked, Reserved, Terminated bool
	CreationRequested, Replacing  bool
	Result                        []byte
	Downloaded                    int64
}

// Attempt returns metadata for scheduling and cleanup without copying a
// potentially large saved result out of PostgreSQL.
func (s *Store) Attempt(ctx context.Context, id uuid.UUID) (Attempt, error) {
	return s.attempt(ctx, id, false)
}

// AttemptWithResult reads the payload and its attempt metadata together.
func (s *Store) AttemptWithResult(ctx context.Context, id uuid.UUID) (Attempt, error) {
	return s.attempt(ctx, id, true)
}

func (s *Store) attempt(ctx context.Context, id uuid.UUID, withResult bool) (Attempt, error) {
	row, err := sharedstate.New(s.Shared).SelectAttempt(ctx, sharedstate.SelectAttemptParams{
		JobID:      id,
		WithResult: withResult,
	})
	if err != nil {
		return Attempt{JobID: id}, err
	}

	a := Attempt{
		JobID:             id,
		AttemptID:         row.AttemptID,
		Status:            row.Status,
		Link:              row.Link,
		Token:             row.Token,
		PodUID:            row.PodUID,
		JobDeadline:       row.JobDeadline,
		Revoked:           row.Revoked,
		Reserved:          row.Reserved,
		Terminated:        row.Terminated,
		CreationRequested: row.CreationRequested,
		Replacing:         row.Replacing,
		Result:            row.Result,
		Downloaded:        row.Downloaded,
	}
	if row.Deadline != nil {
		a.Deadline = *row.Deadline
	}
	return a, nil
}

// ExpirePending ends the wait even if Kubernetes cannot list Pods. Existing
// reservations remain visible for cleanup.
func (s *Store) ExpirePending(ctx context.Context) error {
	_, message := capture.PublicFailure(context.DeadlineExceeded)
	n, err := sharedstate.New(s.Shared).ExpirePendingCaptureJobs(ctx, message)
	if err != nil {
		return err
	}
	if n > 0 {
		s.finished.failed.Add(uint64(n))
		s.finished.timedOutPending.Add(uint64(n))
	}
	return nil
}

// Stage reserves the oldest pending job if no other job is waiting for its
// Pod to start. The next replica must see this reservation before it chooses.
func (s *Store) Stage(ctx context.Context) (*Reservation, error) {
	tx, err := s.Shared.Begin(ctx)
	if err != nil {
		return nil, err
	}

	defer tx.Rollback(ctx)

	q := sharedstate.New(tx)
	if err := q.CaptureQueueLock(ctx); err != nil {
		return nil, err
	}
	id, err := q.SelectPendingCaptureJob(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	token := make([]byte, 32)
	if _, err := rand.Read(token); err != nil {
		return nil, err
	}
	a := &Reservation{JobID: id, AttemptID: uuid.New(), Status: "pending"}
	n, err := q.InsertAttempt(ctx, sharedstate.InsertAttemptParams{
		JobID:     id,
		AttemptID: a.AttemptID,
		Token:     hex.EncodeToString(token),
	})
	if err != nil || n == 0 {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return a, nil
}

// StartAttempt commits the earlier of the job and Pod deadlines together
// with the running status. A zero return means the Pod must not get a Secret.
func (s *Store) StartAttempt(ctx context.Context, a Attempt, podDeadline time.Time) (time.Time, error) {
	tx, err := s.Shared.Begin(ctx)
	if err != nil {
		return time.Time{}, err
	}

	defer tx.Rollback(ctx)

	q := sharedstate.New(tx)
	deadline, err := q.StartCaptureAttempt(ctx, sharedstate.StartCaptureAttemptParams{
		JobID:       a.JobID,
		AttemptID:   a.AttemptID,
		PodUID:      a.PodUID,
		PodDeadline: podDeadline,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}

	n, err := q.UpdateCrawlJobRunning(ctx, a.JobID)
	if err != nil || n == 0 {
		return time.Time{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return time.Time{}, err
	}
	return deadline, nil
}

// RequestReplacement revokes the token before any cleanup. The saved intent
// lets another replica finish retiring exactly this Pod after a disconnect.
func (l *AttemptLock) RequestReplacement(ctx context.Context, a Attempt) (bool, error) {
	n, err := l.queries.RequestCaptureReplacement(ctx, sharedstate.RequestCaptureReplacementParams{
		JobID:     l.id,
		AttemptID: a.AttemptID,
		PodUID:    a.PodUID,
	})
	return n == 1, err
}

// Retire removes a cleaned-up attempt so Stage can reserve the same job again.
func (l *AttemptLock) Retire(ctx context.Context, a Attempt) error {
	return l.queries.RetireCaptureAttempt(ctx, sharedstate.RetireCaptureAttemptParams{
		JobID:     l.id,
		AttemptID: a.AttemptID,
		PodUID:    a.PodUID,
	})
}

// AttemptLock keeps terminal writes on the PostgreSQL session that owns the
// advisory lock. If that session drops, another replica can resume the attempt.
type AttemptLock struct {
	id       uuid.UUID
	conn     *pgxpool.Conn
	queries  *sharedstate.Queries
	finished *jobCompletions
}

// LockAttempt returns nil without error if another session holds the lock.
// The caller must call Unlock after a successful acquisition.
func (s *Store) LockAttempt(
	ctx context.Context,
	id uuid.UUID,
) (*AttemptLock, error) {
	c, err := s.Shared.Acquire(ctx)
	if err != nil {
		return nil, err
	}

	q := sharedstate.New(c)
	ok, err := q.LockCaptureAttempt(ctx, id)
	if err != nil || !ok {
		c.Release()
		return nil, err
	}

	return &AttemptLock{id: id, conn: c, queries: q, finished: &s.finished}, nil
}

// Unlock uses its own deadline so a canceled capture can release the lock.
// If unlocking fails, closing the session keeps a held lock out of the pool.
func (l *AttemptLock) Unlock() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := l.queries.UnlockCaptureAttempt(ctx, l.id); err != nil {
		_ = l.conn.Conn().Close(ctx)
	}

	l.conn.Release()
}

// Monitor cancels work if the session drops during capture processing.
// Stop the monitor before using the connection for any other operation.
func (l *AttemptLock) Monitor(ctx context.Context) (context.Context, func() error) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	var err error
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				// Canceling an in-flight ping can close a healthy session
				// just before we need it to record the outcome.
				ping, stop := context.WithTimeout(context.Background(), time.Second)
				err = l.conn.Ping(ping)
				stop()
				if err != nil {
					cancel()
					return
				}
			}
		}
	}()

	return ctx, func() error {
		cancel()
		<-done
		return err
	}
}

// Reservation holds the fields webshotd needs to schedule or clean up a capture Pod.
type Reservation = sharedstate.SelectReservedAttemptsRow

// Active lists reserved attempts, including finished jobs awaiting Pod cleanup.
func (s *Store) Active(ctx context.Context) ([]Reservation, error) {
	return sharedstate.New(s.Shared).SelectReservedAttempts(ctx)
}

func (s *Store) Revoke(ctx context.Context, id uuid.UUID) error {
	return sharedstate.New(s.Shared).RevokeCaptureAttempt(ctx, id)
}

// Revoke disables the attempt token using the session that holds the lock.
func (l *AttemptLock) Revoke(ctx context.Context) error {
	return l.queries.RevokeCaptureAttempt(ctx, l.id)
}

// Release clears the reservation and discards the saved attempt result.
// Call it only after confirming Pod cleanup.
func (l *AttemptLock) Release(ctx context.Context) error {
	return l.queries.ReleaseCaptureAttempt(ctx, l.id)
}
