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

// dispatch schedules capture Pods and checks their status in batches.
// A separate loop processes one attempt result at a time per webshotd replica.
func (s *Service) dispatch() {
	complete := make(chan []uuid.UUID)
	s.wg.Go(func() {
		for batch := range complete {
			for _, id := range batch {
				if s.ctx.Err() != nil {
					return
				}
				s.complete(id)
			}
		}
	})
	defer close(complete)

	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
		}

		ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
		if _, err := s.DB.Stage(ctx); err != nil {
			s.Error(ctx, "capture", "stage", err)
		}
		active, err := s.DB.Active(ctx)
		if err != nil {
			cancel()
			s.Error(s.ctx, "capture", "reservations", err)
			continue
		}

		ready, err := s.Crawler.Reconcile(ctx, active)
		cancel()
		if err != nil {
			s.Error(s.ctx, "capture", "reconcile", err)
		}
		if len(ready) == 0 {
			continue
		}

		select {
		case complete <- ready:
		default:
			// If the completion loop is busy, the next pass finds the results in PostgreSQL.
		}
	}
}

func (s *Service) complete(id uuid.UUID) {
	lock, err := s.DB.LockAttempt(s.ctx, id)
	if err != nil {
		s.Error(s.ctx, "capture", "lock", err)
		return
	}
	if lock == nil {
		return
	}
	defer lock.Unlock()

	ctx := s.ctx
	j, err := s.DB.Job(ctx, id)
	if err != nil {
		s.Error(ctx, "capture", "job", err)
		return
	}
	if j == nil || j.Status == "pending" {
		return
	}

	if j.Status == "running" {
		// The submitting HTTP request may have ended on another replica.
		var parent string
		if err := s.DB.Shared.QueryRow(ctx, sql.Query("select_capture_trace"), id).Scan(&parent); err != nil {
			s.Error(ctx, "capture", "trace", err)
			return
		}

		jobCtx := telemetry.WithTraceparent(ctx, parent)
		l, err := link.Parse(j.Link)
		if err != nil {
			if _, err := lock.Finish(jobCtx, nil, "crawler_failed", "invalid queued link"); err != nil {
				s.Error(jobCtx, "capture", "finish", err)
				return
			}
		} else if !s.run(jobCtx, j, l, lock) {
			return
		}
	}

	s.reap(id, lock)
}
