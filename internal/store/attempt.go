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

// Attempt holds a job's durable worker identity. A zero deadline means the
// worker has yet to start. Reserved keeps the attempt visible until cleanup.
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

// Stage creates a durable attempt for the oldest pending job without a pod.
// The job stays pending until StartAttempt records the worker's deadline.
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

// StartAttempt arms the capability and marks the job running together.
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

// LockAttempt acquires the session lock for execution and recovery across replicas.
// A nil connection with no error means another session holds the lock. The caller
// owns a successful connection until it calls UnlockAttempt.
func (s *Store) LockAttempt(
	ctx context.Context,
	id uuid.UUID,
) (*pgxpool.Conn, error) {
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

	return c, nil
}

// UnlockAttempt uses its own deadline so a canceled capture can release the lock.
// If unlocking fails, closing the session keeps a held lock out of the pool.
func UnlockAttempt(c *pgxpool.Conn, id uuid.UUID) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := c.Exec(ctx, sql.Query("unlock_capture_attempt"), id.String()); err != nil {
		_ = c.Conn().Close(ctx)
	}

	c.Release()
}

// Reservation is the small snapshot used to reconcile live and retiring workers.
type Reservation struct {
	ID             uuid.UUID
	Status, PodUID string
	Deadline       *time.Time
	HasResult      bool
}

// Active lists reservations, including terminal jobs still awaiting worker cleanup.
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

// Release returns the reservation and discards the worker result. The caller
// must establish that worker cleanup is complete before releasing capacity.
func (s *Store) Release(ctx context.Context, id uuid.UUID) error {
	_, err := s.Shared.Exec(ctx, sql.Query("release_capture_attempt"), id)
	return err
}
