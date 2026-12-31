package service

import (
	"context"
	"time"
	"uuid"

	"github.com/seriouscoder43/webshot/internal/link"
	"github.com/seriouscoder43/webshot/internal/store"
	"github.com/seriouscoder43/webshot/internal/store/sharedstate"
	"github.com/seriouscoder43/webshot/internal/telemetry"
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

const maxUnfinishedResults = 10

func needsPod(a store.Reservation) bool {
	return a.Status == "pending" && a.PodUID == "" && !a.CreationRequested && !a.Replacing
}

// Uploads wait on this replica, while saved results accumulate across replicas.
// Pausing new Pod requests still lets existing Pods submit results, so the
// backlog can grow past maxUnfinishedResults.
func podCapacity(active []store.Reservation, waiting int64) (limit, available int) {
	if waiting > 0 {
		return 0, 0
	}
	var pending, saved int
	for _, a := range active {
		switch {
		case a.Status == "pending" && !needsPod(a):
			pending++
		case a.Status == "running" && a.HasResult:
			saved++
		}
	}
	if saved >= maxUnfinishedResults {
		return 0, 0
	}
	// Keep the queue in PostgreSQL so Kubernetes cannot schedule a newer
	// capture ahead of an older Pod waiting for resources.
	return 1, max(0, 1-pending)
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

	paused := false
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
		active, err := s.DB.Active(ctx)
		if err != nil {
			cancel()
			s.Error(s.ctx, "capture", "reservations", err)
			continue
		}

		limit, available := podCapacity(active, s.Crawler.UploadsWaiting())
		if limit == 0 && !paused {
			s.pauses.Inc()
		}
		paused = limit == 0
		s.podLimit.Set(float64(limit))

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
			case needsPod(a):
				// A previous pass reserved the job without requesting a Pod.
				if available > 0 {
					live = append(live, a)
					available--
				}
			default:
				// Always reconcile Pods that have already been requested.
				live = append(live, a)
			}
		}
		offerBatch(cleanup, finished)
		offerBatch(complete, ready)

		if available > 0 {
			staged, err := s.DB.Stage(ctx)
			if err != nil {
				s.Error(ctx, "capture", "stage", err)
			} else if staged != nil {
				live = append(live, *staged)
			}
		}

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
	processing, err := sharedstate.New(s.DB.Shared).SelectCaptureProcessing(ctx, id)
	if err != nil {
		s.Error(ctx, "capture", "processing", err)
		return
	}
	if processing.ResultSubmittedAt != nil {
		wait := processing.ProcessingAt.Sub(*processing.ResultSubmittedAt)
		s.resultWait.Observe(max(0, wait.Seconds()))
		s.processing.Inc()
		defer s.processing.Dec()
	}

	jobCtx := telemetry.WithTraceparent(ctx, processing.Traceparent)
	l, err := link.Parse(j.Link)
	if err != nil {
		if _, err := lock.Finish(jobCtx, nil, "crawler_failed", "invalid queued link"); err != nil {
			s.Error(jobCtx, "capture", "finish", err)
		}
		return
	}

	s.run(jobCtx, j, l, lock)
}
