// Package store manages capture metadata and shared state in PostgreSQL.
package store

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/seriouscoder43/webshot/internal/capture"
	"github.com/seriouscoder43/webshot/internal/config"
	"github.com/seriouscoder43/webshot/internal/link"
	"github.com/seriouscoder43/webshot/internal/telemetry"
	sql "github.com/seriouscoder43/webshot/sql"
	"go.opentelemetry.io/otel/trace"
)

type Capture struct {
	ID        uuid.UUID `json:"uuid"`
	CreatedAt time.Time `json:"created_at"`
	Link      string    `json:"link,omitempty"`
	ReplayURL string    `json:"-"`
}

type ErrorEnvelope struct {
	Error struct {
		Message string `json:"message"`
	} `json:"error"`
}

func Error(message string) *ErrorEnvelope {
	e := new(ErrorEnvelope)
	e.Error.Message = message

	return e
}

type Job struct {
	ID              uuid.UUID      `json:"uuid"`
	Link            string         `json:"link"`
	Status          string         `json:"status"`
	CreatedAt       time.Time      `json:"created_at"`
	Deadline        time.Time      `json:"-"`
	StartedAt       *time.Time     `json:"started_at,omitempty"`
	FinishedAt      *time.Time     `json:"finished_at,omitempty"`
	ResultCreatedAt *time.Time     `json:"result_created_at,omitempty"`
	Result          *Capture       `json:"result,omitempty"`
	Error           *ErrorEnvelope `json:"error,omitempty"`
}

// Store uses Capture for capture metadata and pending archive deletions.
// Shared holds jobs, attempts, policy rules and purge requests. Each database
// commits its own transactions.
type Store struct {
	Capture, Shared *pgxpool.Pool
	finished        jobCompletions
}

type jobCompletions struct {
	succeeded, failed                atomic.Uint64
	timedOutPending, timedOutRunning atomic.Uint64
}

// FinishedJobs counts terminal writes confirmed by PostgreSQL for this replica.
func (s *Store) FinishedJobs() (succeeded, failed uint64) {
	return s.finished.succeeded.Load(), s.finished.failed.Load()
}

// TimedOutJobs splits confirmed capture timeouts by the job status before failure.
func (s *Store) TimedOutJobs() (pending, running uint64) {
	return s.finished.timedOutPending.Load(), s.finished.timedOutRunning.Load()
}

type checkPublicationKey struct{}

// Open checks both primary endpoints and their schema contracts before
// returning the pools to webshotd.
func Open(
	ctx context.Context,
	c config.Config,
	tracer trace.Tracer,
) (*Store, error) {
	open := func(dsn, database string, schemaVersion int) (*pgxpool.Pool, error) {
		cfg, err := pgxpool.ParseConfig(dsn)
		if err != nil {
			return nil, err
		}

		cfg.ConnConfig.Tracer = newQueryTracer(tracer, database)
		cfg.MaxConns = c.PG.MaxConnections
		cfg.MinConns = 1
		cfg.ConnConfig.ConnectTimeout = 5 * time.Second
		// A lost commit reply can mean other connections dropped too,
		// including one just used by a purge. Always ping before checking
		// whether a capture was committed. Otherwise use pgx's idle threshold.
		cfg.ShouldPing = func(ctx context.Context, p pgxpool.ShouldPingParams) bool {
			return p.IdleDuration > time.Second || ctx.Value(checkPublicationKey{}) != nil
		}
		// Check writability on every new connection, including reconnects.
		cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
			var readonly string

			if err := conn.QueryRow(ctx, "show transaction_read_only").Scan(&readonly); err != nil {
				return err
			}

			if readonly != "off" {
				return errors.New("database endpoint is read-only")
			}

			return nil
		}
		pool, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			return nil, err
		}

		if err = pool.Ping(ctx); err != nil {
			pool.Close()

			return nil, err
		}

		if err := CheckSchema(ctx, pool, schemaVersion); err != nil {
			pool.Close()
			return nil, err
		}

		return pool, nil
	}
	a, err := open(c.PG.CaptureDSN, "capture_meta_db", captureSchemaVersion)
	if err != nil {
		return nil, fmt.Errorf("capture database: %w", err)
	}

	b, err := open(c.PG.SharedDSN, "shared_state_db", SharedSchemaVersion)
	if err != nil {
		a.Close()

		return nil, fmt.Errorf("shared database: %w", err)
	}

	return &Store{
		Capture: a,
		Shared:  b,
	}, nil
}

func (s *Store) Close() {
	s.Capture.Close()
	s.Shared.Close()
}

func (s *Store) Listed(
	ctx context.Context,
	l link.Link,
	allow bool,
) (bool, error) {
	name := "check_denylist_prefix"

	if allow {
		name = "check_allowlist_prefix"
	}

	prefix := l.Prefix()
	var yes bool
	err := s.Shared.QueryRow(ctx, sql.Query(name), prefix, link.PolicyKeys(prefix)).Scan(&yes)

	return yes, err
}

// Policy returns an empty reason for an allowed prefix. In ordinary mode an
// allowlist match takes precedence. Allowlist-only mode requires an allowlist
// match and gives a denylist match precedence.
func (s *Store) Policy(
	ctx context.Context,
	l link.Link,
	allowlistOnly bool,
) (string, error) {
	allow, err := s.Listed(
		ctx,
		l,
		true,
	)
	if err != nil {
		return "", err
	}

	if allow && !allowlistOnly {
		return "", nil
	}

	deny, err := s.Listed(
		ctx,
		l,
		false,
	)
	if err != nil {
		return "", err
	}

	if deny {
		return "link matches a denylist rule", nil
	}

	if allowlistOnly && !allow {
		return "link matches no allowlist rule", nil
	}

	return "", nil
}

func (s *Store) AddPrefix(
	ctx context.Context,
	l link.Link,
	allow bool,
) error {
	name, reason := "insert_denylist_prefix", "deny_and_purge"

	if allow {
		name, reason = "insert_allowlist_prefix", "allowlist_add"
	}

	_, err := s.Shared.Exec(ctx, sql.Query(name), l.Prefix(), reason)

	return err
}

func (s *Store) RemoveAllow(ctx context.Context, l link.Link) error {
	_, err := s.Shared.Exec(
		ctx,
		sql.Query("delete_allowlist_prefix"),
		l.Prefix(),
	)

	return err
}

func scanJob(row pgx.Row) (*Job, error) {
	var j Job
	var category, message *string
	var resultID *uuid.UUID
	err := row.Scan(
		&j.ID,
		&j.Link,
		&j.Status,
		&category,
		&message,
		&j.CreatedAt,
		&j.Deadline,
		&j.StartedAt,
		&j.FinishedAt,
		&j.ResultCreatedAt,
		&resultID,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	if j.Status == "succeeded" && resultID != nil && j.ResultCreatedAt != nil {
		j.Result = &Capture{
			ID:        *resultID,
			CreatedAt: *j.ResultCreatedAt,
			Link:      j.Link,
		}
	}

	if j.Status == "failed" {
		// Only return stored messages that capture.SafeFailureMessage recognizes.
		msg := "internal server error"

		if category != nil && *category == "crawler_failed" {
			msg = "capture failed"
			if message != nil && capture.SafeFailureMessage(*message) {
				msg = *message
			}
		}

		if category != nil && *category == "size_limit" {
			msg = capture.ErrSizeLimit.Error()
		}

		j.Error = Error(msg)
	}

	return &j, nil
}

func (s *Store) Job(ctx context.Context, id uuid.UUID) (*Job, error) {
	return scanJob(
		s.Shared.QueryRow(
			ctx,
			sql.Query("select_crawl_job"),
			id,
		),
	)
}

// CreateJob returns the most recent job for the link with created=false when
// it is inside the rate-limit window. Otherwise it enqueues a new pending job
// if the shared queue has room.
func (s *Store) CreateJob(
	ctx context.Context,
	l link.Link,
	ratelimit, budget time.Duration,
) (*Job, bool, error) {
	key := l.Key
	tx, err := s.Shared.Begin(ctx)
	if err != nil {
		return nil, false, err
	}

	defer tx.Rollback(ctx)

	if ratelimit > 0 {
		// Serialize the lookup and possible insertion for this link across replicas.
		if _, err = tx.Exec(
			ctx,
			sql.Query("lock_crawl_job_link"),
			"link:"+key,
		); err != nil {
			return nil, false, err
		}

		old, err := scanJob(
			tx.QueryRow(
				ctx,
				sql.Query("select_latest_crawl_job_by_link"),
				key,
			),
		)
		if err != nil {
			return nil, false, err
		}

		if old != nil && time.Now().Before(old.CreatedAt.Add(ratelimit)) {
			return old, false, tx.Commit(ctx)
		}
	}

	if _, err = tx.Exec(ctx, sql.Query("capture_queue_lock")); err != nil {
		return nil, false, err
	}

	var queued int

	if err = tx.QueryRow(ctx, sql.Query("count_pending_capture_jobs")).Scan(&queued); err != nil {
		return nil, false, err
	}

	if queued >= 200 {
		return nil, false, ErrQueueFull
	}

	j := &Job{
		ID:     uuid.New(),
		Link:   key,
		Status: "pending",
	}

	if err = tx.QueryRow(
		ctx,
		sql.Query("insert_crawl_job"),
		j.ID,
		key,
		telemetry.Traceparent(ctx),
		budget.Seconds(),
	).
		Scan(
			&j.CreatedAt,
			&j.Deadline,
		); err != nil {
		return nil, false, err
	}

	return j, true, tx.Commit(ctx)
}

// Finish records job success or failure and returns the milliseconds from
// start to finish, or nil if the job never entered running. webshotd releases
// the reservation after Pod cleanup.
func (l *AttemptLock) Finish(
	ctx context.Context,
	result *Capture,
	category, message string,
) (*int64, error) {
	name := "update_crawl_job_failed"
	counter := &l.finished.failed
	args := []any{
		l.id,
		category,
		message,
	}

	if result != nil {
		name = "update_crawl_job_succeeded"
		counter = &l.finished.succeeded
		args = []any{
			l.id,
			result.CreatedAt,
			result.ID,
		}
	}

	var got uuid.UUID
	var durationMS *int64

	err := l.conn.QueryRow(
		ctx,
		sql.Query(name),
		args...,
	).Scan(
		&got,
		&durationMS,
	)

	if err != nil {
		return nil, err
	}
	counter.Add(1)
	if result == nil && category == "crawler_failed" {
		_, timeout := capture.PublicFailure(context.DeadlineExceeded)
		if message == timeout {
			if durationMS == nil {
				l.finished.timedOutPending.Add(1)
			} else {
				l.finished.timedOutRunning.Add(1)
			}
		}
	}
	return durationMS, nil
}

// CleanupJobs removes expired terminal jobs and preserves any job whose
// attempt still holds a reservation.
func (s *Store) CleanupJobs(ctx context.Context, cutoff time.Time) error {
	_, err := s.Shared.Exec(
		ctx,
		sql.Query("delete_crawl_jobs_expired"),
		cutoff,
	)

	return err
}

func (s *Store) ByID(ctx context.Context, id uuid.UUID) (*Capture, error) {
	c := &Capture{ID: id}
	err := s.Capture.QueryRow(
		ctx,
		sql.Query("select_capture"),
		id,
	).Scan(
		&c.CreatedAt,
		&c.Link,
		&c.ReplayURL,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}

	return c, err
}

// ByHash looks up the newest capture with this link and content hash. It
// returns nil with no error when no capture matches.
func (s *Store) ByHash(
	ctx context.Context,
	l link.Link,
	hash []byte,
) (*Capture, error) {
	c := &Capture{Link: l.Key}
	err := s.Capture.QueryRow(
		ctx,
		sql.Query("select_capture_by_link_hash"),
		l.Key,
		hash,
	).
		Scan(
			&c.ID,
			&c.CreatedAt,
		)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}

	return c, err
}

// The writer must hold this lock before it can send COMMIT. If the reply is
// lost, a reader taking the same lock waits for that transaction to finish.
// READ COMMITTED gives the following statement a fresh snapshot after the wait.
func (s *Store) withPublicationLock(
	ctx context.Context,
	id uuid.UUID,
	fn func(pgx.Tx) error,
) error {
	return pgx.BeginTxFunc(
		ctx,
		s.Capture,
		pgx.TxOptions{IsoLevel: pgx.ReadCommitted},
		func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, sql.Query("lock_capture_publication"), id.String()); err != nil {
				return err
			}

			return fn(tx)
		},
	)
}

// Deeper rules share the last lock with their descendants. PurgeIDs checks
// the complete rule after the wait.
func purgeLockKeys(prefix string) []string {
	const maxLocks = 8
	keys := link.PolicyKeys(prefix)
	return keys[:min(len(keys), maxLocks)]
}

func (s *Store) Insert(
	ctx context.Context,
	id uuid.UUID,
	l link.Link,
	hash []byte,
	replay string,
	allowlistOnly bool,
) (*Capture, error) {
	c := &Capture{
		Link:      l.Key,
		ReplayURL: replay,
	}
	path := l.PolicyPath()
	err := s.withPublicationLock(ctx, id, func(tx pgx.Tx) error {
		err := tx.QueryRow(
			ctx,
			sql.Query("insert_capture"),
			id,
			l.Host,
			path,
			l.RequestURI()[len(path):],
			hash,
			replay,
		).Scan(&c.ID, &c.CreatedAt)
		if err != nil {
			return err
		}

		// The capture row is uncommitted. Hold shared locks on its ancestor prefixes
		// while reading policy from the other database and committing the row.
		if _, err := tx.Exec(
			ctx,
			sql.Query("lock_capture_purge_shared"),
			purgeLockKeys(l.Prefix()),
		); err != nil {
			return err
		}

		reason, err := s.Policy(ctx, l, allowlistOnly)
		if err != nil {
			return err
		}
		if reason != "" {
			return capture.PolicyFailure(reason)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return c, nil
}

// CheckPublication checks whether the metadata commit succeeded after an
// insert error. Only a nil capture with no error confirms the row is absent.
func (s *Store) CheckPublication(
	ctx context.Context,
	id uuid.UUID,
	l link.Link,
	hash []byte,
	replay string,
) (*Capture, error) {
	c := &Capture{ID: id, Link: l.Key, ReplayURL: replay}
	var matches bool
	ctx = context.WithValue(ctx, checkPublicationKey{}, true)
	err := s.withPublicationLock(ctx, id, func(tx pgx.Tx) error {
		return tx.QueryRow(
			ctx,
			sql.Query("check_capture_publication"),
			id,
			l.Key,
			hash,
			replay,
		).Scan(&c.CreatedAt, &matches)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !matches {
		return nil, fmt.Errorf("capture %s has different metadata", id)
	}

	return c, nil
}

// WaitForPublications runs after the deny rule commits. Its exclusive lock
// waits out inserts that could have passed the old policy. The following
// scan sees all captures committed by those transactions.
func (s *Store) WaitForPublications(ctx context.Context, prefix string) error {
	keys := purgeLockKeys(prefix)
	_, err := s.Capture.Exec(
		ctx,
		sql.Query("lock_capture_purge"),
		keys[len(keys)-1],
	)
	return err
}

func (s *Store) PurgeIDs(
	ctx context.Context,
	prefix string,
	limit int,
) ([]uuid.UUID, error) {
	host, path := link.SplitPrefix(prefix)
	name := "select_ids_by_deny_host_paged"
	args := []any{host, limit}
	if path != "" {
		name = "select_ids_by_deny_prefix_paged"
		args = []any{host, path, link.PrefixUpper(path), limit}
	}
	rows, err := s.Capture.Query(ctx, sql.Query(name), args...)
	if err != nil {
		return nil, err
	}

	return pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
}

const (
	captureSchemaVersion = 1
	SharedSchemaVersion  = 1
)

// CheckSchema checks the database schema version at webshotd and egressd startup.
func CheckSchema(ctx context.Context, pool *pgxpool.Pool, want int) error {
	var version int

	if err := pool.QueryRow(
		ctx,
		"SELECT version FROM webshot_schema_contract WHERE singleton",
	).Scan(&version); err != nil {
		return fmt.Errorf("database schema contract unavailable: %w", err)
	}

	if version != want {
		return fmt.Errorf("incompatible database schema contract %d", version)
	}

	return nil
}
