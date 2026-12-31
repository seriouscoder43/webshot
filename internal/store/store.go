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
	"github.com/seriouscoder43/webshot/internal/api/common"
	"github.com/seriouscoder43/webshot/internal/capture"
	"github.com/seriouscoder43/webshot/internal/config"
	"github.com/seriouscoder43/webshot/internal/link"
	"github.com/seriouscoder43/webshot/internal/store/capturemeta"
	"github.com/seriouscoder43/webshot/internal/store/sharedstate"
	"github.com/seriouscoder43/webshot/internal/telemetry"
	"go.opentelemetry.io/otel/trace"
)

type Capture struct {
	ID        uuid.UUID
	CreatedAt time.Time
	Link      string
	ReplayURL string
}

type Job struct {
	ID              uuid.UUID
	Link            string
	Status          string
	CreatedAt       time.Time
	Deadline        time.Time
	StartedAt       *time.Time
	FinishedAt      *time.Time
	ResultCreatedAt *time.Time
	Result          *Capture
	Error           *common.ErrorEnvelope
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
	q := sharedstate.New(s.Shared)
	prefix := l.Prefix()
	keys := link.PolicyKeys(prefix)
	if allow {
		return q.CheckAllowlistPrefix(ctx, sharedstate.CheckAllowlistPrefixParams{Prefix: prefix, Keys: keys})
	}
	return q.CheckDenylistPrefix(ctx, sharedstate.CheckDenylistPrefixParams{Prefix: prefix, Keys: keys})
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
	q := sharedstate.New(s.Shared)
	if allow {
		return q.InsertAllowlistPrefix(ctx, l.Prefix())
	}
	return q.InsertDenylistPrefix(ctx, l.Prefix())
}

func (s *Store) RemoveAllow(ctx context.Context, l link.Link) error {
	return sharedstate.New(s.Shared).DeleteAllowlistPrefix(ctx, l.Prefix())
}

func jobFromRow(row sharedstate.SelectCrawlJobRow, err error) (*Job, error) {
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	j := Job{
		ID:              row.ID,
		Link:            row.Link,
		Status:          row.Status,
		CreatedAt:       row.CreatedAt,
		Deadline:        row.Deadline,
		StartedAt:       row.StartedAt,
		FinishedAt:      row.FinishedAt,
		ResultCreatedAt: row.ResultCreatedAt,
	}
	if j.Status == "succeeded" && row.ResultCaptureID != nil && j.ResultCreatedAt != nil {
		j.Result = &Capture{
			ID:        *row.ResultCaptureID,
			CreatedAt: *j.ResultCreatedAt,
			Link:      j.Link,
		}
	}

	if j.Status == "failed" {
		// Only return stored messages that capture.SafeFailureMessage recognizes.
		category, message := row.ErrorCategory, row.ErrorMessage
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

		j.Error = common.NewError(msg)
	}

	return &j, nil
}

func (s *Store) Job(ctx context.Context, id uuid.UUID) (*Job, error) {
	return jobFromRow(sharedstate.New(s.Shared).SelectCrawlJob(ctx, id))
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

	q := sharedstate.New(tx)
	if ratelimit > 0 {
		// Serialize the lookup and possible insertion for this link across replicas.
		if err := q.LockCrawlJobLink(ctx, "link:"+key); err != nil {
			return nil, false, err
		}

		latest, err := q.SelectLatestCrawlJobByLink(ctx, key)
		old, err := jobFromRow(sharedstate.SelectCrawlJobRow(latest), err)
		if err != nil {
			return nil, false, err
		}

		if old != nil && time.Now().Before(old.CreatedAt.Add(ratelimit)) {
			return old, false, tx.Commit(ctx)
		}
	}

	if err := q.CaptureQueueLock(ctx); err != nil {
		return nil, false, err
	}

	queued, err := q.CountPendingCaptureJobs(ctx)
	if err != nil {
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

	row, err := q.InsertCrawlJob(ctx, sharedstate.InsertCrawlJobParams{
		ID:            j.ID,
		Link:          key,
		Traceparent:   telemetry.Traceparent(ctx),
		BudgetSeconds: budget.Seconds(),
	})
	if err != nil {
		return nil, false, err
	}
	j.CreatedAt, j.Deadline = row.CreatedAt, row.Deadline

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
	if result != nil {
		row, err := l.queries.UpdateCrawlJobSucceeded(ctx, sharedstate.UpdateCrawlJobSucceededParams{
			JobID:           l.id,
			ResultCreatedAt: result.CreatedAt,
			ResultCaptureID: result.ID,
		})
		if err != nil {
			return nil, err
		}
		l.finished.succeeded.Add(1)
		return jobDurationMS(row.StartedAt, row.FinishedAt), nil
	}

	row, err := l.queries.UpdateCrawlJobFailed(ctx, sharedstate.UpdateCrawlJobFailedParams{
		JobID:         l.id,
		ErrorCategory: category,
		ErrorMessage:  message,
	})
	if err != nil {
		return nil, err
	}
	l.finished.failed.Add(1)
	if category == "crawler_failed" {
		_, timeout := capture.PublicFailure(context.DeadlineExceeded)
		if message == timeout {
			if row.StartedAt == nil {
				l.finished.timedOutPending.Add(1)
			} else {
				l.finished.timedOutRunning.Add(1)
			}
		}
	}
	return jobDurationMS(row.StartedAt, row.FinishedAt), nil
}

func jobDurationMS(started *time.Time, finished time.Time) *int64 {
	if started == nil {
		return nil
	}
	ms := finished.Sub(*started).Round(time.Millisecond).Milliseconds()
	return &ms
}

// CleanupJobs removes expired terminal jobs and preserves any job whose
// attempt still holds a reservation.
func (s *Store) CleanupJobs(ctx context.Context, cutoff time.Time) error {
	return sharedstate.New(s.Shared).DeleteCrawlJobsExpired(ctx, cutoff)
}

func (s *Store) ByID(ctx context.Context, id uuid.UUID) (*Capture, error) {
	row, err := capturemeta.New(s.Capture).SelectCapture(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}

	return &Capture{ID: id, CreatedAt: row.CreatedAt, Link: row.Link, ReplayURL: row.ReplayURL}, err
}

// ByHash looks up the newest capture with this link and content hash. It
// returns nil with no error when no capture matches.
func (s *Store) ByHash(
	ctx context.Context,
	l link.Link,
	hash []byte,
) (*Capture, error) {
	row, err := capturemeta.New(s.Capture).SelectCaptureByLinkHash(ctx, capturemeta.SelectCaptureByLinkHashParams{
		Link:          l.Key,
		ContentSHA256: hash,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}

	return &Capture{ID: row.ID, CreatedAt: row.CreatedAt, Link: l.Key}, err
}

// The writer must hold this lock before it can send COMMIT. If the reply is
// lost, a reader taking the same lock waits for that transaction to finish.
// READ COMMITTED gives the following statement a fresh snapshot after the wait.
func (s *Store) withPublicationLock(
	ctx context.Context,
	id uuid.UUID,
	fn func(*capturemeta.Queries) error,
) error {
	return pgx.BeginTxFunc(
		ctx,
		s.Capture,
		pgx.TxOptions{IsoLevel: pgx.ReadCommitted},
		func(tx pgx.Tx) error {
			q := capturemeta.New(tx)
			if err := q.LockCapturePublication(ctx, id); err != nil {
				return err
			}

			return fn(q)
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
	err := s.withPublicationLock(ctx, id, func(q *capturemeta.Queries) error {
		row, err := q.InsertCapture(ctx, capturemeta.InsertCaptureParams{
			ID:            id,
			Host:          l.Host,
			PolicyPath:    path,
			LinkSuffix:    l.RequestURI()[len(path):],
			ContentSHA256: hash,
			ReplayURL:     replay,
		})
		if err != nil {
			return err
		}
		c.ID, c.CreatedAt = row.ID, row.CreatedAt

		// The capture row is uncommitted. Hold shared locks on its ancestor prefixes
		// while reading policy from the other database and committing the row.
		if err := q.LockCapturePurgeShared(ctx, purgeLockKeys(l.Prefix())); err != nil {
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
	var row capturemeta.CheckCapturePublicationRow
	ctx = context.WithValue(ctx, checkPublicationKey{}, true)
	err := s.withPublicationLock(ctx, id, func(q *capturemeta.Queries) error {
		var err error
		row, err = q.CheckCapturePublication(ctx, capturemeta.CheckCapturePublicationParams{
			ID:            id,
			Link:          l.Key,
			ContentSHA256: hash,
			ReplayURL:     replay,
		})
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !row.Matches {
		return nil, fmt.Errorf("capture %s has different metadata", id)
	}

	return &Capture{ID: id, Link: l.Key, ReplayURL: replay, CreatedAt: row.CreatedAt}, nil
}

// WaitForPublications runs after the deny rule commits. Its exclusive lock
// waits out inserts that could have passed the old policy. The following
// scan sees all captures committed by those transactions.
func (s *Store) WaitForPublications(ctx context.Context, prefix string) error {
	keys := purgeLockKeys(prefix)
	return capturemeta.New(s.Capture).LockCapturePurge(ctx, keys[len(keys)-1])
}

func (s *Store) PurgeIDs(
	ctx context.Context,
	prefix string,
	limit int,
) ([]uuid.UUID, error) {
	host, path := link.SplitPrefix(prefix)
	q := capturemeta.New(s.Capture)
	if path == "" {
		return q.SelectIDsByDenyHostPaged(ctx, capturemeta.SelectIDsByDenyHostPagedParams{
			Host:     host,
			PageSize: int64(limit),
		})
	}
	return q.SelectIDsByDenyPrefixPaged(ctx, capturemeta.SelectIDsByDenyPrefixPagedParams{
		Host:       host,
		Path:       path,
		UpperBound: link.PrefixUpper(path),
		PageSize:   int64(limit),
	})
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
