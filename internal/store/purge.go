package store

import (
	"context"
	"errors"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/seriouscoder43/webshot/internal/link"
	"github.com/seriouscoder43/webshot/internal/telemetry"
	"github.com/seriouscoder43/webshot/sql"
)

// RequestPurge commits the deny rule and purge request together before webshotd returns 202.
func (s *Store) RequestPurge(ctx context.Context, l link.Link) error {
	prefix := l.Prefix()
	return pgx.BeginFunc(ctx, s.Shared, func(tx pgx.Tx) error {
		if _, err := tx.Exec(
			ctx,
			sql.Query("insert_denylist_prefix"),
			prefix,
			link.Tree(prefix),
			"deny_and_purge",
		); err != nil {
			return err
		}
		_, err := tx.Exec(
			ctx,
			sql.Query("insert_purge_request"),
			uuid.New(),
			prefix,
			telemetry.Traceparent(ctx),
		)
		return err
	})
}

type PurgeRequest struct {
	ID                  uuid.UUID
	Prefix, Traceparent string
}

// ClaimPurge reserves a purge request for one scan timeout. If this webshotd
// replica stops, another replica can retry the scan when the claim expires.
func (s *Store) ClaimPurge(ctx context.Context, timeout time.Duration) (*PurgeRequest, error) {
	var p PurgeRequest
	err := s.Shared.QueryRow(
		ctx,
		sql.Query("claim_purge_request"),
		timeout.Seconds(),
	).Scan(&p.ID, &p.Prefix, &p.Traceparent)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

func (s *Store) QueueArchiveDeletions(ctx context.Context, ids []uuid.UUID) error {
	_, err := s.Capture.Exec(
		ctx,
		sql.Query("queue_archive_deletions"),
		ids,
		telemetry.Traceparent(ctx),
	)
	return err
}

func (s *Store) FinishPurge(ctx context.Context, id uuid.UUID) error {
	_, err := s.Shared.Exec(ctx, sql.Query("finish_purge_request"), id)
	return err
}

type ArchiveDeletion struct {
	ID          uuid.UUID
	Traceparent string
}

func (s *Store) ClaimArchiveDeletion(
	ctx context.Context,
	timeout time.Duration,
) (*ArchiveDeletion, error) {
	var d ArchiveDeletion
	err := s.Capture.QueryRow(
		ctx,
		sql.Query("claim_archive_deletion"),
		timeout.Seconds(),
	).Scan(&d.ID, &d.Traceparent)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &d, nil
}

func (s *Store) FinishArchiveDeletion(ctx context.Context, id uuid.UUID) error {
	_, err := s.Capture.Exec(ctx, sql.Query("finish_archive_deletion"), id)
	return err
}
