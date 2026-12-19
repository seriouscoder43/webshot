// Package service owns capture jobs and their service lifetime.
package service

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"
	"uuid"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/seriouscoder43/webshot/internal/archive"
	"github.com/seriouscoder43/webshot/internal/capture"
	"github.com/seriouscoder43/webshot/internal/config"
	"github.com/seriouscoder43/webshot/internal/link"
	"github.com/seriouscoder43/webshot/internal/store"
	"github.com/seriouscoder43/webshot/internal/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

var ErrStopping = errors.New("service is stopping")

type Crawler interface {
	Reconcile(context.Context, []store.Reservation) ([]uuid.UUID, error)
	Capture(context.Context, link.Link) (archive.Result, error)
	Cleanup(context.Context, uuid.UUID) (bool, error)
}

type Objects interface {
	Put(
		context.Context,
		uuid.UUID,
		[]byte,
	) error
	Delete(context.Context, uuid.UUID) error
}

type Service struct {
	tracer    trace.Tracer
	Config    config.Config
	DB        *store.Store
	Objects   Objects
	Crawler   Crawler
	ctx       context.Context
	cancel    context.CancelFunc
	mu        sync.Mutex
	stopping  bool
	wg        sync.WaitGroup
	Registry  *prometheus.Registry
	jobs      prometheus.Counter
	captures  *prometheus.CounterVec
	durations *prometheus.CounterVec
	errors    *prometheus.CounterVec
}

// New starts job dispatch and retention cleanup under parent. Call Stop to
// join background work before closing the database and object clients.
func New(
	parent context.Context,
	c config.Config,
	db *store.Store,
	objects Objects,
	crawler Crawler,
	tracer trace.Tracer,
) *Service {
	ctx, cancel := context.WithCancel(parent)
	s := &Service{
		tracer:   tracer,
		Config:   c,
		DB:       db,
		Objects:  objects,
		Crawler:  crawler,
		ctx:      ctx,
		cancel:   cancel,
		Registry: prometheus.NewRegistry(),
	}
	s.jobs = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "capture_jobs_created_total",
			Help: "Capture jobs created.",
		},
	)
	s.captures = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "capture_captures_total",
			Help: "Completed capture jobs.",
		},
		[]string{"result"},
	)
	s.durations = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "capture_duration_ms_sum",
			Help: "Total capture job duration in milliseconds.",
		},
		[]string{"result"},
	)
	s.errors = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "errors_total",
			Help: "Operation failures.",
		},
		[]string{
			"component",
			"op",
		},
	)
	s.Registry.MustRegister(
		s.jobs,
		s.captures,
		s.durations,
		s.errors,
		newCaptureMetrics(db),
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	s.wg.Go(s.cleanup)
	s.wg.Go(s.dispatch)

	return s
}

// Stop prevents new jobs and purges, cancels service work, and waits for
// in-flight job finalization and cleanup.
func (s *Service) Stop() {
	s.mu.Lock()
	s.stopping = true
	s.cancel()
	s.mu.Unlock()
	s.wg.Wait()
}

func (s *Service) Error(
	ctx context.Context,
	component, op string,
	err error,
) {
	s.errors.WithLabelValues(component, op).Inc()
	slog.ErrorContext(
		ctx,
		"operation failed",
		"component",
		component,
		"operation",
		op,
		"error",
		err,
	)
}

func (s *Service) Create(
	ctx context.Context,
	l link.Link,
) (*store.Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.stopping {
		return nil, ErrStopping
	}

	j, created, err := s.DB.CreateJob(
		ctx,
		l.Key,
		s.Config.LinkRatelimit,
	)
	if err != nil {
		return nil, err
	}

	if created {
		s.jobs.Inc()

	}

	return j, nil
}

// run completes one claimed job under its attempt lock. The dispatcher reaps
// the worker separately because recording an outcome can precede termination.
func (s *Service) run(
	ctx context.Context,
	job *store.Job,
	l link.Link,
	lock *store.AttemptLock,
) (finished bool) {
	id := job.ID
	ctx, span := s.tracer.Start(
		ctx,
		"capture.job",
		trace.WithTimestamp(job.CreatedAt),
		trace.WithAttributes(attribute.String("webshot.job.id", id.String())),
	)
	defer span.End()

	started := *job.StartedAt
	_, wait := s.tracer.Start(ctx, "capture.wait", trace.WithTimestamp(job.CreatedAt))
	wait.End(trace.WithTimestamp(started))
	var result *store.Capture
	var runErr error
	var discardUpload bool
	category := "crawler_failed"
	ctx, stopMonitor := lock.Monitor(ctx)
	defer func() {
		if v := recover(); v != nil {
			slog.ErrorContext(
				ctx,
				"capture panic",
				"panic",
				v,
			)
			runErr = errors.New("internal server error")
			category = "internal_server_error"
		}

		if err := stopMonitor(); err != nil {
			s.Error(ctx, "capture", "lock", err)
			telemetry.Fail(span, err)
			return
		}

		// Use a fresh deadline for the terminal write, keeping the locked
		// session even when the browser deadline or service lifetime expired.
		ctx, cancel := context.WithTimeout(
			telemetry.Continue(context.Background(), ctx),
			5*time.Second,
		)
		defer cancel()

		outcome := "succeeded"
		message := ""

		if runErr != nil {
			result = nil
			outcome = "failed"
			message = runErr.Error()
			if category == "crawler_failed" {
				_, message = capture.PublicFailure(runErr)
			}
			s.Error(
				ctx,
				"crawler",
				"run",
				runErr,
			)
		}

		telemetry.Fail(span, runErr)
		span.SetAttributes(attribute.String("webshot.job.outcome", outcome))

		if err := lock.Finish(
			ctx,
			result,
			category,
			message,
		); err != nil {
			s.Error(
				ctx,
				"db",
				"shared_state_write",
				err,
			)
			telemetry.Fail(span, err)
			span.SetAttributes(attribute.Bool("webshot.job.finalization_failed", true))

			return
		}

		// A replacement coordinator uses the same object key. Only discard
		// an unpublished upload once this session has recorded the failure.
		if discardUpload {
			if err := s.Objects.Delete(ctx, id); err != nil {
				s.Error(ctx, "s3", "delete_object", err)
			}
		}

		s.captures.WithLabelValues(outcome).Inc()
		s.durations.WithLabelValues(outcome).Add(
			float64(time.Since(started).Milliseconds()),
		)
		finished = true
	}()

	// An accepted result can wait for archive processing after the pod has
	// finished. The worker's original deadline still bounds capability use.
	ctx, cancel := context.WithTimeout(
		capture.WithJob(ctx, id),
		s.Config.Crawler.RunTimeout+s.Config.Crawler.Overhead,
	)
	defer cancel()

	var reason string
	reason, runErr = s.DB.Policy(
		ctx,
		l.Prefix(),
		s.Config.AllowlistOnly,
	)
	if runErr != nil {
		return
	}

	if reason != "" {
		runErr = capture.PolicyFailure(reason)

		return
	}

	var a archive.Result
	a, runErr = func() (result archive.Result, err error) {
		crawlCtx, crawlSpan := s.tracer.Start(ctx, "capture.browser")
		defer func() {
			telemetry.End(crawlSpan, err)
		}()

		return s.Crawler.Capture(crawlCtx, l)
	}()
	if runErr != nil {
		if errors.Is(runErr, capture.ErrSizeLimit) {
			category = "size_limit"
		}

		return
	}

	if int64(len(a.WACZ)) > s.Config.Crawler.SizeLimitBytes {
		runErr = capture.ErrSizeLimit
		category = "size_limit"

		return
	}

	// Identical content for the same normalized link reuses its existing capture ID.
	result, runErr = s.DB.ByHash(
		ctx,
		l.Key,
		a.Hash,
	)
	if runErr != nil {
		category = "internal_server_error"

		return
	}

	if result != nil {
		return
	}

	// Write the archive before publishing the metadata that exposes its URL.
	if runErr = s.Objects.Put(
		ctx,
		id,
		a.WACZ,
	); runErr != nil {
		category = "s3_upload_failed"

		return
	}

	// Policy can change while the browser runs or the upload is in progress.
	reason, runErr = s.DB.Policy(
		ctx,
		l.Prefix(),
		s.Config.AllowlistOnly,
	)
	if runErr == nil && reason != "" {
		runErr = capture.PolicyFailure(reason)
	}

	if runErr == nil {
		result, runErr = s.DB.Insert(
			ctx,
			id,
			l,
			a.Hash,
			a.ReplayURL,
		)
		if runErr == nil {
			return
		}
		category = "internal_server_error"

		// A timeout can hide a committed insert. Resolve it on the primary under
		// a fresh deadline before deciding whether the archive is safe to delete.
		cleanup, stop := context.WithTimeout(
			telemetry.Continue(context.Background(), ctx),
			5*time.Second,
		)
		defer stop()

		stored, err := s.DB.CheckPublication(
			cleanup,
			id,
			l,
			a.Hash,
			a.ReplayURL,
		)
		if err != nil {
			slog.ErrorContext(
				cleanup,
				"retaining archive with unverified metadata",
				"id",
				id,
				"error",
				err,
			)
			runErr = errors.Join(runErr, err)
			return
		}

		if stored != nil {
			slog.WarnContext(
				cleanup,
				"recovered committed capture after insert error",
				"id",
				id,
				"error",
				runErr,
			)
			result, runErr = stored, nil
			return
		}
	}

	discardUpload = true
	return
}

// Deny records the policy change synchronously and schedules a bounded purge
// under the service lifetime with the request's trace identity.
func (s *Service) Deny(ctx context.Context, prefix string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.stopping {
		return ErrStopping
	}

	if err := s.DB.AddPrefix(
		ctx,
		prefix,
		false,
	); err != nil {
		return err
	}

	parent := telemetry.Continue(s.ctx, ctx)
	s.wg.Go(
		func() {
			ctx, span := s.tracer.Start(parent, "capture.purge")
			defer span.End()

			ctx, cancel := context.WithTimeout(
				ctx,
				s.Config.Purge.Timeout,
			)
			defer cancel()

			if err := s.purge(ctx, prefix); err != nil {
				telemetry.Fail(span, err)
				s.Error(
					ctx,
					"s3",
					"purge",
					err,
				)
			}
		},
	)

	return nil
}

func (s *Service) purge(ctx context.Context, prefix string) error {
	for {
		ids, err := s.DB.PurgeIDs(
			ctx,
			prefix,
			s.Config.Purge.DeleteBatchSize,
		)
		if err != nil {
			return err
		}

		if len(ids) == 0 {
			return nil
		}

		for _, id := range ids {
			if err = s.Objects.Delete(ctx, id); err != nil {
				return err
			}
		}

		// Remove metadata only after every object in the batch has been deleted.
		// A failed batch retains the IDs for a subsequent purge.
		if err = s.DB.DeleteCaptures(ctx, ids); err != nil {
			return err
		}
	}
}

func (s *Service) cleanup() {
	t := time.NewTicker(
		s.Config.CrawlJob.CleanupInterval,
	)
	defer t.Stop()

	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
			ctx, span := s.tracer.Start(s.ctx, "capture.cleanup")
			ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			err := s.DB.CleanupJobs(
				ctx,
				time.Now().Add(-s.Config.CrawlJob.Retention),
			)
			cancel()
			telemetry.End(span, err)
			if err != nil {
				s.Error(
					ctx,
					"db",
					"shared_state_write",
					err,
				)
			}
		}
	}
}
