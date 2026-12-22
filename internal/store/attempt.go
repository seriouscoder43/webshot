package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/seriouscoder43/webshot/internal/capture"
	sql "github.com/seriouscoder43/webshot/sql"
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
	a := Attempt{JobID: id}
	var deadline *time.Time
	err := s.Shared.QueryRow(ctx, sql.Query("select_attempt"), id, withResult).Scan(
		&a.AttemptID,
		&a.Status,
		&a.JobDeadline,
		&a.Link,
		&a.Token,
		&deadline,
		&a.PodUID,
		&a.Revoked,
		&a.Reserved,
		&a.Result,
		&a.Downloaded,
		&a.Terminated,
		&a.CreationRequested,
		&a.Replacing,
	)
	if deadline != nil {
		a.Deadline = *deadline
	}

	return a, err
}

// ExpirePending ends the wait even if Kubernetes cannot list Pods. Existing
// reservations remain visible for cleanup.
func (s *Store) ExpirePending(ctx context.Context) error {
	_, message := capture.PublicFailure(context.DeadlineExceeded)
	tag, err := s.Shared.Exec(ctx, sql.Query("expire_pending_capture_jobs"), message)
	if err != nil {
		return err
	}
	if n := tag.RowsAffected(); n > 0 {
		s.finished.failed.Add(uint64(n))
		s.finished.timedOutPending.Add(uint64(n))
	}
	return nil
}

// Stage reserves the oldest pending jobs without an attempt. Return only
// the new reservations so dispatch can use them without rereading all attempts.
func (s *Store) Stage(ctx context.Context, limit int) ([]Reservation, error) {
	tx, err := s.Shared.Begin(ctx)
	if err != nil {
		return nil, err
	}

	defer tx.Rollback(ctx)

	rows, err := tx.Query(ctx, sql.Query("select_pending_capture_job"), limit)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil || len(ids) == 0 {
		return nil, err
	}

	var batch pgx.Batch
	staged := make([]Reservation, 0, len(ids))
	for _, id := range ids {
		token := make([]byte, 32)
		if _, err := rand.Read(token); err != nil {
			return nil, err
		}
		a := Reservation{JobID: id, AttemptID: uuid.New(), Status: "pending"}
		q := batch.Queue(sql.Query("insert_attempt"), id, a.AttemptID, hex.EncodeToString(token))
		q.Exec(func(tag pgconn.CommandTag) error {
			if tag.RowsAffected() == 1 {
				staged = append(staged, a)
			}
			return nil
		})
	}
	if err := tx.SendBatch(ctx, &batch).Close(); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return staged, nil
}

// StartAttempt commits the earlier of the job and Pod deadlines together
// with the running status. A zero return means the Pod must not get a Secret.
func (s *Store) StartAttempt(ctx context.Context, a Attempt, podDeadline time.Time) (time.Time, error) {
	tx, err := s.Shared.Begin(ctx)
	if err != nil {
		return time.Time{}, err
	}

	defer tx.Rollback(ctx)

	var deadline time.Time
	err = tx.QueryRow(
		ctx,
		sql.Query("start_capture_attempt"),
		a.JobID,
		a.AttemptID,
		a.PodUID,
		podDeadline,
	).Scan(&deadline)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}

	tag, err := tx.Exec(ctx, sql.Query("update_crawl_job_running"), a.JobID)
	if err != nil || tag.RowsAffected() == 0 {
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
	tag, err := l.conn.Exec(
		ctx,
		sql.Query("request_capture_replacement"),
		l.id,
		a.AttemptID,
		a.PodUID,
	)
	return tag.RowsAffected() == 1, err
}

// Retire removes a cleaned-up attempt so Stage can reserve the same job again.
func (l *AttemptLock) Retire(ctx context.Context, a Attempt) error {
	_, err := l.conn.Exec(ctx, sql.Query("retire_capture_attempt"), l.id, a.AttemptID, a.PodUID)
	return err
}

// AttemptLock keeps terminal writes on the PostgreSQL session that owns the
// advisory lock. If that session drops, another replica can resume the attempt.
type AttemptLock struct {
	id       uuid.UUID
	conn     *pgxpool.Conn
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

	var ok bool
	err = c.QueryRow(ctx, sql.Query("lock_capture_attempt"), id.String()).Scan(&ok)
	if err != nil || !ok {
		c.Release()
		return nil, err
	}

	return &AttemptLock{id: id, conn: c, finished: &s.finished}, nil
}

// Unlock uses its own deadline so a canceled capture can release the lock.
// If unlocking fails, closing the session keeps a held lock out of the pool.
func (l *AttemptLock) Unlock() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := l.conn.Exec(ctx, sql.Query("unlock_capture_attempt"), l.id.String()); err != nil {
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
type Reservation struct {
	JobID, AttemptID             uuid.UUID
	Status, PodUID               string
	Deadline                     *time.Time
	CreationRequested, Replacing bool
	HasResult                    bool
}

// Active lists reserved attempts, including finished jobs awaiting Pod cleanup.
func (s *Store) Active(ctx context.Context) ([]Reservation, error) {
	rows, err := s.Shared.Query(ctx, sql.Query("select_reserved_attempts"))
	if err != nil {
		return nil, err
	}

	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Reservation, error) {
		var r Reservation
		err := row.Scan(
			&r.JobID,
			&r.AttemptID,
			&r.Status,
			&r.Deadline,
			&r.PodUID,
			&r.CreationRequested,
			&r.Replacing,
			&r.HasResult,
		)
		return r, err
	})
}

func (s *Store) Revoke(ctx context.Context, id uuid.UUID) error {
	_, err := s.Shared.Exec(ctx, sql.Query("revoke_capture_attempt"), id)
	return err
}

// Revoke disables the attempt token using the session that holds the lock.
func (l *AttemptLock) Revoke(ctx context.Context) error {
	_, err := l.conn.Exec(ctx, sql.Query("revoke_capture_attempt"), l.id)
	return err
}

// Release clears the reservation and discards the saved attempt result.
// Call it only after confirming Pod cleanup.
func (l *AttemptLock) Release(ctx context.Context) error {
	_, err := l.conn.Exec(ctx, sql.Query("release_capture_attempt"), l.id)
	return err
}
