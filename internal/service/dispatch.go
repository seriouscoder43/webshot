package service

import (
	"context"
	"time"
	"uuid"

	"github.com/seriouscoder43/webshot/internal/link"
	"github.com/seriouscoder43/webshot/internal/store"
	sql "github.com/seriouscoder43/webshot/sql"
	"go.opentelemetry.io/otel/propagation"
)

// reap revokes access before asking Kubernetes to stop the worker. If cleanup
// is unconfirmed, the reservation stays visible to the next reconciliation.
func (s *Service) reap(id uuid.UUID) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := s.DB.Revoke(ctx, id); err != nil {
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

	if err := s.DB.Release(ctx, id); err != nil {
		s.Error(ctx, "capture", "release", err)
	}
}

// dispatch submits queued work and observes workers in batches. The completion
// loop handles one archive at a time per replica, outside pod scheduling.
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
			// A busy finisher will pick up the durable results on a later pass.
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
	defer store.UnlockAttempt(lock, id)

	// If the PostgreSQL session is lost, another replica can take the lock.
	// Cancel publication and join the monitor before reusing the connection.
	ctx, cancel := context.WithCancel(s.ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				ping, stop := context.WithTimeout(ctx, time.Second)
				err := lock.Ping(ping)
				stop()
				if err != nil {
					cancel()
					return
				}
			}
		}
	}()
	defer func() {
		cancel()
		<-done
	}()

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

		jobCtx := (propagation.TraceContext{}).Extract(ctx, propagation.MapCarrier{"traceparent": parent})
		l, err := link.Parse(j.Link)
		if err != nil {
			if err = s.DB.Finish(jobCtx, id, nil, "crawler_failed", "invalid queued link"); err != nil {
				s.Error(jobCtx, "capture", "finish", err)
				return
			}
		} else if !s.run(jobCtx, j, l) {
			return
		}
	}

	s.reap(id)
}
