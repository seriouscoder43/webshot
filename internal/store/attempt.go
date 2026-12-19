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
	sql "github.com/seriouscoder43/webshot/sql"
)

var ErrQueueFull = errors.New("capture queue is full")

// Attempt records the token, Pod and result for one capture job. A zero
// deadline means webshotd has not issued the Secret needed to start captured.
// Reserved keeps the attempt visible to webshotd until cleanup completes.
type Attempt struct {
	ID                            uuid.UUID
	Link, Token, PodUID           string
	Deadline                      time.Time
	Revoked, Reserved, Terminated bool
	CreationRequested             bool
	Result                        []byte
	Downloaded                    int64
}

func (s *Store) Attempt(ctx context.Context, id uuid.UUID) (Attempt, error) {
	a := Attempt{ID: id}
	var deadline *time.Time
	err := s.Shared.QueryRow(ctx, sql.Query("select_attempt"), id).Scan(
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
	)
	if deadline != nil {
		a.Deadline = *deadline
	}

	return a, err
}

// Stage records an attempt for the oldest pending job without an attempt row.
// The job stays pending until StartAttempt records its deadline.
func (s *Store) Stage(ctx context.Context) (uuid.UUID, error) {
	tx, err := s.Shared.Begin(ctx)
	if err != nil {
		return uuid.Nil(), err
	}

	defer tx.Rollback(ctx)

	var id uuid.UUID
	err = tx.QueryRow(ctx, sql.Query("select_pending_capture_job")).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil(), nil
	}

	if err != nil {
		return uuid.Nil(), err
	}

	token := make([]byte, 32)

	if _, err = rand.Read(token); err != nil {
		return uuid.Nil(), err
	}

	tag, err := tx.Exec(
		ctx,
		sql.Query("insert_attempt"),
		id,
		hex.EncodeToString(token),
	)
	if err != nil || tag.RowsAffected() == 0 {
		return uuid.Nil(), err
	}

	return id, tx.Commit(ctx)
}

// StartAttempt sets the attempt deadline and marks the job running in one transaction.
func (s *Store) StartAttempt(ctx context.Context, a Attempt, deadline time.Time) (bool, error) {
	tx, err := s.Shared.Begin(ctx)
	if err != nil {
		return false, err
	}

	defer tx.Rollback(ctx)

	tag, err := tx.Exec(ctx, sql.Query("start_capture_attempt"), a.ID, a.PodUID, deadline)
	if err != nil || tag.RowsAffected() == 0 {
		return false, err
	}

	var id uuid.UUID
	if err = tx.QueryRow(ctx, sql.Query("update_crawl_job_running"), a.ID).Scan(&id); err != nil {
		return false, err
	}

	err = tx.Commit(ctx)
	return err == nil, err
}

// AttemptLock keeps terminal writes on the PostgreSQL session that owns the
// advisory lock. If that session drops, another replica can resume the attempt.
type AttemptLock struct {
	id   uuid.UUID
	conn *pgxpool.Conn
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

	return &AttemptLock{id: id, conn: c}, nil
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
	ID             uuid.UUID
	Status, PodUID string
	Deadline       *time.Time
	HasResult      bool
}

// Active lists reserved attempts, including finished jobs awaiting Pod cleanup.
func (s *Store) Active(ctx context.Context) ([]Reservation, error) {
	rows, err := s.Shared.Query(ctx, sql.Query("select_reserved_attempts"))
	if err != nil {
		return nil, err
	}

	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Reservation, error) {
		var r Reservation
		err := row.Scan(&r.ID, &r.Status, &r.Deadline, &r.PodUID, &r.HasResult)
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
