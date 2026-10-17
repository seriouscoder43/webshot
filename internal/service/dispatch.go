package service

import (
	"context"
	"sync"
	"time"
	"uuid"

	"github.com/seriouscoder43/webshot/internal/link"
	"github.com/seriouscoder43/webshot/internal/store"
	sql "github.com/seriouscoder43/webshot/sql"
	"go.opentelemetry.io/otel/propagation"
)

type disposable interface {
	Cleanup(context.Context, uuid.UUID) (bool, error)
}

func (s *Service) reap(id uuid.UUID) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := s.DB.Revoke(ctx, id); err != nil {
		s.Error(ctx, "capture", "revoke", err)
		return
	}

	if d, ok := s.Crawler.(disposable); ok {
		stopped, err := d.Cleanup(ctx, id)
		if err != nil {
			s.Error(ctx, "capture", "termination", err)
			return
		}

		if !stopped {
			return
		}
	}

	if err := s.DB.Release(ctx, id); err != nil {
		s.Error(ctx, "capture", "release", err)
	}
}

func (s *Service) dispatch() {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()

	var mu sync.Mutex
	running := map[uuid.UUID]bool{}

	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
		}

		ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
		_, err := s.DB.Claim(
			ctx,
			s.Config.Crawler.Concurrency,
			s.Config.Crawler.RunTimeout+s.Config.Crawler.Overhead,
		)
		if err != nil {
			s.Error(ctx, "capture", "claim", err)
			cancel()
			continue
		}

		ids, err := s.DB.Active(ctx)
		cancel()
		if err != nil {
			s.Error(s.ctx, "capture", "reconcile", err)
			continue
		}

		for _, id := range ids {
			mu.Lock()
			busy := running[id]
			if !busy {
				running[id] = true
			}

			mu.Unlock()

			if busy {
				continue
			}

			s.wg.Go(func() {
				defer func() {
					mu.Lock()
					delete(running, id)
					mu.Unlock()
				}()

				lock, err := s.DB.LockAttempt(s.ctx, id)
				if err != nil {
					s.Error(s.ctx, "capture", "lock", err)
					return
				}

				if lock == nil {
					return
				}

				defer store.UnlockAttempt(lock, id)

				ctx, cancel := context.WithCancel(s.ctx)
				done := make(chan struct{})
				go func() {
					defer close(done)

					t := time.NewTicker(time.Second)
					defer t.Stop()

					for {
						select {
						case <-ctx.Done():
							return
						case <-t.C:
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

				if j == nil {
					return
				}

				if j.Status == "running" {
					var parent string

					if err := s.DB.Shared.QueryRow(
						ctx,
						sql.Query("select_capture_trace"),
						id,
					).Scan(&parent); err != nil {
						s.Error(ctx, "capture", "trace", err)
						return
					}

					jobCtx := (propagation.TraceContext{}).Extract(
						ctx,
						propagation.MapCarrier{"traceparent": parent},
					)
					l, err := link.Parse(j.Link, s.Config.URLBytesMax)
					if err != nil {
						_ = s.DB.Finish(
							ctx,
							id,
							nil,
							"crawler_failed",
							"invalid queued link",
						)
					} else {
						s.run(jobCtx, id, l)
					}
				}

				s.reap(id)
			})
		}
	}
}
