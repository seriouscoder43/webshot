package service

import (
	"context"
	"time"
	"uuid"

	"github.com/seriouscoder43/webshot/internal/link"
	"github.com/seriouscoder43/webshot/internal/store"
	"github.com/seriouscoder43/webshot/internal/telemetry"
	sql "github.com/seriouscoder43/webshot/sql"
)

// reap revokes the attempt token before requesting Pod termination.
// If cleanup is incomplete, webshotd keeps the reservation for the next pass.
func (s *Service) reap(id uuid.UUID, lock *store.AttemptLock) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := lock.Revoke(ctx); err != nil {
		s.Error(ctx, "capture", "revoke", err)
		return
	}

	stopped, err := s.Crawler.Cleanup(ctx, id)
	if err != nil {
		s.Error(ctx, "capture", "termination", err)
		return
	}
	if !stopped {
		return
	}

	if err := lock.Release(ctx); err != nil {
		s.Error(ctx, "capture", "release", err)
	}
}

func (s *Service) attemptWorker(handle func(uuid.UUID, *store.AttemptLock)) chan<- []uuid.UUID {
	batches := make(chan []uuid.UUID)
	s.wg.Go(func() {
		for batch := range batches {
			for _, id := range batch {
				if s.ctx.Err() != nil {
					return
				}
				lock, err := s.DB.LockAttempt(s.ctx, id)
				if err != nil {
					s.Error(s.ctx, "capture", "lock", err)
					continue
				}
				if lock != nil {
					handle(id, lock)
					lock.Unlock()
				}
			}
		}
	})
	return batches
}

func offerBatch(worker chan<- []uuid.UUID, ids []uuid.UUID) {
	if len(ids) == 0 {
		return
	}
	select {
	case worker <- ids:
	default:
		// If the worker is busy, the next pass finds the work in PostgreSQL.
	}
}

// Keep slow termination checks out of the result worker. A finished job
// remains reserved until the cleanup worker sees it on a later pass.
func (s *Service) dispatch() {
	complete := s.attemptWorker(s.complete)
	defer close(complete)
	cleanup := s.attemptWorker(s.reap)
	defer close(cleanup)

	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
		}

		ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
		if err := s.DB.ExpirePending(ctx); err != nil {
			s.Error(ctx, "capture", "expire", err)
		}
		if err := s.DB.Stage(ctx); err != nil {
			s.Error(ctx, "capture", "stage", err)
		}
		active, err := s.DB.Active(ctx)
		if err != nil {
			cancel()
			s.Error(s.ctx, "capture", "reservations", err)
			continue
		}

		// Saved results and expired attempts can be processed immediately,
		// even if listing other Pods takes the whole dispatch interval.
		var finished, ready []uuid.UUID
		live := active[:0]
		now := time.Now()
		for _, a := range active {
			switch {
			case a.Status == "failed" || a.Status == "succeeded":
				finished = append(finished, a.JobID)
			case a.HasResult || (a.Deadline != nil && !now.Before(*a.Deadline)):
				ready = append(ready, a.JobID)
			default:
				live = append(live, a)
			}
		}
		offerBatch(cleanup, finished)
		offerBatch(complete, ready)

		stopped, err := s.Crawler.Reconcile(ctx, live)
		cancel()
		if err != nil {
			s.Error(s.ctx, "capture", "reconcile", err)
		}
		offerBatch(complete, stopped)
	}
}

func (s *Service) complete(id uuid.UUID, lock *store.AttemptLock) {
	ctx := s.ctx
	j, err := s.DB.Job(ctx, id)
	if err != nil {
		s.Error(ctx, "capture", "job", err)
		return
	}
	if j == nil || j.Status != "running" {
		return
	}

	// Submission can happen on a different replica. Use the database clock
	// for both ends of the wait, including recovery after a restart.
	var parent string
	var wait *float64
	if err := s.DB.Shared.QueryRow(ctx, sql.Query("select_capture_processing"), id).Scan(&parent, &wait); err != nil {
		s.Error(ctx, "capture", "processing", err)
		return
	}
	if wait != nil {
		s.resultWait.Observe(max(0, *wait))
		s.processing.Inc()
		defer s.processing.Dec()
	}

	jobCtx := telemetry.WithTraceparent(ctx, parent)
	l, err := link.Parse(j.Link)
	if err != nil {
		if _, err := lock.Finish(jobCtx, nil, "crawler_failed", "invalid queued link"); err != nil {
			s.Error(jobCtx, "capture", "finish", err)
		}
		return
	}

	s.run(jobCtx, j, l, lock)
}
