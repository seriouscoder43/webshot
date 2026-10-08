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
	err := s.Shared.QueryRow(ctx, sql.Query("select_attempt"), id).Scan(
		&a.Link,
		&a.Token,
		&a.Deadline,
		&a.PodUID,
		&a.Revoked,
		&a.Reserved,
		&a.Result,
		&a.Downloaded,
		&a.Terminated,
		&a.CreationRequested,
	)

	return a, err
}

func (s *Store) Claim(
	ctx context.Context,
	limit int,
	lifetime time.Duration,
) (*Job, error) {
	tx, err := s.Shared.Begin(ctx)
	if err != nil {
		return nil, err
	}

	defer tx.Rollback(ctx)

	if _, err = tx.Exec(ctx, sql.Query("capture_queue_lock")); err != nil {
		return nil, err
	}

	var count int

	if err = tx.QueryRow(ctx, sql.Query("count_reserved_attempts")).Scan(&count); err != nil {
		return nil, err
	}

	if count >= limit {
		return nil, nil
	}

	var id uuid.UUID
	err = tx.QueryRow(ctx, sql.Query("select_pending_capture_job")).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	token := make([]byte, 32)

	if _, err = rand.Read(token); err != nil {
		return nil, err
	}

	if _, err = tx.Exec(
		ctx,
		sql.Query("insert_attempt"),
		id,
		hex.EncodeToString(token),
		time.Now().Add(lifetime),
	); err != nil {
		return nil, err
	}

	if _, err = tx.Exec(ctx, sql.Query("update_crawl_job_running"), id); err != nil {
		return nil, err
	}

	j, err := scanJob(tx.QueryRow(ctx, sql.Query("select_crawl_job"), id))
	if err != nil {
		return nil, err
	}

	return j, tx.Commit(ctx)
}

// A session lock serializes execution and recovery for this job across replicas.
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

func UnlockAttempt(c *pgxpool.Conn, id uuid.UUID) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := c.Exec(ctx, sql.Query("unlock_capture_attempt"), id.String()); err != nil {
		_ = c.Conn().Close(ctx)
	}

	c.Release()
}

func (s *Store) Active(ctx context.Context) ([]uuid.UUID, error) {
	rows, err := s.Shared.Query(ctx, sql.Query("select_reserved_attempts"))
	if err != nil {
		return nil, err
	}

	return pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
}

func (s *Store) Revoke(ctx context.Context, id uuid.UUID) error {
	_, err := s.Shared.Exec(ctx, sql.Query("revoke_capture_attempt"), id)
	return err
}

func (s *Store) Release(ctx context.Context, id uuid.UUID) error {
	_, err := s.Shared.Exec(ctx, sql.Query("release_capture_attempt"), id)
	return err
}
