package store

import (
	"context"
	"errors"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/seriouscoder43/webshot/internal/link"
	"github.com/seriouscoder43/webshot/internal/store/capturemeta"
	"github.com/seriouscoder43/webshot/internal/store/sharedstate"
	"github.com/seriouscoder43/webshot/internal/telemetry"
)

// RequestPurge commits the deny rule and purge request together before webshotd returns 202.
func (s *Store) RequestPurge(ctx context.Context, l link.Link) error {
	prefix := l.Prefix()
	return pgx.BeginFunc(ctx, s.Shared, func(tx pgx.Tx) error {
		q := sharedstate.New(tx)
		if err := q.InsertDenylistPrefix(ctx, prefix); err != nil {
			return err
		}
		return q.InsertPurgeRequest(ctx, sharedstate.InsertPurgeRequestParams{
			ID:          uuid.New(),
			Prefix:      prefix,
			Traceparent: telemetry.Traceparent(ctx),
		})
	})
}

type PurgeRequest = sharedstate.ClaimPurgeRequestRow

// ClaimPurge reserves a purge request for one scan timeout. If this webshotd
// replica stops, another replica can retry the scan when the claim expires.
func (s *Store) ClaimPurge(ctx context.Context, timeout time.Duration) (*PurgeRequest, error) {
	p, err := sharedstate.New(s.Shared).ClaimPurgeRequest(ctx, timeout.Seconds())
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

func (s *Store) QueueArchiveDeletions(ctx context.Context, ids []uuid.UUID) error {
	return capturemeta.New(s.Capture).QueueArchiveDeletions(ctx, capturemeta.QueueArchiveDeletionsParams{
		CaptureIDs:  ids,
		Traceparent: telemetry.Traceparent(ctx),
	})
}

func (s *Store) FinishPurge(ctx context.Context, id uuid.UUID) error {
	return sharedstate.New(s.Shared).FinishPurgeRequest(ctx, id)
}

type ArchiveDeletion = capturemeta.ClaimArchiveDeletionRow

func (s *Store) ClaimArchiveDeletion(
	ctx context.Context,
	timeout time.Duration,
) (*ArchiveDeletion, error) {
	d, err := capturemeta.New(s.Capture).ClaimArchiveDeletion(ctx, timeout.Seconds())
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &d, nil
}

func (s *Store) FinishArchiveDeletion(ctx context.Context, id uuid.UUID) error {
	return capturemeta.New(s.Capture).FinishArchiveDeletion(ctx, id)
}
