package service

import (
	"context"
	"time"

	"github.com/seriouscoder43/webshot/internal/link"
	"github.com/seriouscoder43/webshot/internal/store"
	"github.com/seriouscoder43/webshot/internal/telemetry"
)

// Deny commits both the policy and the purge request before returning.
func (s *Service) Deny(ctx context.Context, l link.Link) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.stopping {
		return ErrStopping
	}

	if err := s.DB.RequestPurge(ctx, l); err != nil {
		return err
	}
	wakeWorker(s.purges)
	return nil
}

// The purge and deletion loops each drain their queue before waiting,
// so one wakeup per queue is enough.
func wakeWorker(wake chan<- struct{}) {
	select {
	case wake <- struct{}{}:
	default:
	}
}

// Poll on startup and while idle to recover expired claims and work queued
// by other replicas. Each scan or S3 deletion gets its own timeout,
// including the query that claims it.
func (s *Service) purgeWorker(wake <-chan struct{}, work func(context.Context) bool) {
	for s.ctx.Err() == nil {
		ctx, cancel := context.WithTimeout(s.ctx, s.Config.Purge.Timeout)
		claimed := work(ctx)
		cancel()
		if claimed {
			continue
		}

		select {
		case <-s.ctx.Done():
			return
		case <-wake:
		case <-time.After(time.Second):
		}
	}
}

func (s *Service) stagePurge(ctx context.Context) bool {
	request, err := s.DB.ClaimPurge(ctx, s.Config.Purge.Timeout)
	if err != nil {
		s.Error(ctx, "db", "claim_purge", err)
		return false
	}
	if request == nil {
		return false
	}

	ctx, span := s.tracer.Start(telemetry.WithTraceparent(ctx, request.Traceparent), "capture.purge")
	err = s.queueDeletions(ctx, request)
	if err != nil {
		s.Error(ctx, "db", "purge", err)
	}
	telemetry.End(span, err)
	return true
}

func (s *Service) queueDeletions(ctx context.Context, request *store.PurgeRequest) error {
	if err := s.DB.WaitForPublications(ctx, request.Prefix); err != nil {
		return err
	}

	// Each committed batch disappears from subsequent scans. A retry can
	// start at the first page even if the previous commit reply was lost.
	for {
		ids, err := s.DB.PurgeIDs(ctx, request.Prefix, s.Config.Purge.DeleteBatchSize)
		if err != nil {
			return err
		}
		if len(ids) == 0 {
			return s.DB.FinishPurge(ctx, request.ID)
		}

		if err := s.DB.QueueArchiveDeletions(ctx, ids); err != nil {
			return err
		}
		wakeWorker(s.deletions)
	}
}

func (s *Service) deleteArchive(ctx context.Context) bool {
	deletion, err := s.DB.ClaimArchiveDeletion(ctx, s.Config.Purge.Timeout)
	if err != nil {
		s.Error(ctx, "db", "claim_archive_deletion", err)
		return false
	}
	if deletion == nil {
		return false
	}

	ctx, span := s.tracer.Start(
		telemetry.WithTraceparent(ctx, deletion.Traceparent),
		"capture.delete_archive",
	)
	// If the acknowledgement fails, repeating the S3 delete is safe.
	err = s.Objects.Delete(ctx, deletion.ID)
	if err != nil {
		s.Error(ctx, "s3", "delete_object", err)
	} else if err = s.DB.FinishArchiveDeletion(ctx, deletion.ID); err != nil {
		s.Error(ctx, "db", "finish_archive_deletion", err)
	}
	telemetry.End(span, err)
	return true
}
