// Package service handles webshotd API requests, capture jobs and purges.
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

var ErrStopping = errors.New("webshotd is stopping")

type Crawler interface {
	UploadsWaiting() int64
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
	tracer     trace.Tracer
	Config     config.Config
	DB         *store.Store
	Objects    Objects
	Crawler    Crawler
	ctx        context.Context
	cancel     context.CancelFunc
	mu         sync.Mutex
	stopping   bool
	wg         sync.WaitGroup
	purges     chan struct{}
	deletions  chan struct{}
	Registry   *prometheus.Registry
	jobs       prometheus.Counter
	captures   *prometheus.CounterVec
	durations  *prometheus.CounterVec
	rejected   *prometheus.CounterVec
	processing prometheus.Gauge
	resultWait prometheus.Histogram
	podLimit   prometheus.Gauge
	pauses     prometheus.Counter
	errors     *prometheus.CounterVec
}

// New starts job dispatch, purges and retention cleanup under parent. Call Stop to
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
		tracer:    tracer,
		Config:    c,
		DB:        db,
		Objects:   objects,
		Crawler:   crawler,
		ctx:       ctx,
		cancel:    cancel,
		purges:    make(chan struct{}, 1),
		deletions: make(chan struct{}, 1),
		Registry:  prometheus.NewRegistry(),
	}
	s.jobs = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "capture_jobs_created_total",
			Help: "New capture jobs queued by this webshotd replica.",
		},
	)
	s.captures = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "capture_captures_total",
			Help: "Capture jobs this replica moved from running to succeeded or failed.",
		},
		[]string{"result"},
	)
	s.durations = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "capture_duration_ms_sum",
			Help: "Total milliseconds from job start to finish, excluding queue time, by final status.",
		},
		[]string{"result"},
	)
	s.rejected = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "api_requests_rejected_total",
		Help: "HTTP 429 responses due to an API listener limit or a full capture queue.",
	}, []string{"limit"})
	for _, limit := range []string{"public", "admin", "capture_queue"} {
		s.rejected.WithLabelValues(limit)
	}
	s.processing = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "capture_results_processing",
		Help: "Saved results this replica is processing through job finalization.",
	})
	s.resultWait = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    "capture_result_wait_seconds",
		Help:    "Time from saving a capture result to starting processing on this replica.",
		Buckets: []float64{0.01, 0.05, 0.1, 0.2, 0.5, 1, 2, 5, 10, 20, 30, 45, 60, 75, 120},
	})
	s.podLimit = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "capture_pending_pod_limit",
		Help: "Pending Pods this replica allows before deferring new Pod requests. Zero while paused.",
	})
	s.podLimit.Set(dispatchBatchSize)
	s.pauses = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "capture_scheduling_pauses_total",
		Help: "Times this replica paused new Pod requests due to queued uploads or saved results.",
	})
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
		s.rejected,
		s.processing,
		s.resultWait,
		s.podLimit,
		s.pauses,
		s.errors,
		newCaptureMetrics(db),
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	s.wg.Go(s.cleanup)
	s.wg.Go(s.dispatch)
	s.wg.Go(func() {
		s.purgeWorker(s.purges, s.stagePurge)
	})
	s.wg.Go(func() {
		s.purgeWorker(s.deletions, s.deleteArchive)
	})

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
		l,
		s.Config.LinkRatelimit,
		s.Config.Crawler.JobTimeout(),
	)
	if err != nil {
		return nil, err
	}

	if created {
		s.jobs.Inc()

	}

	return j, nil
}

// run finishes one job under its attempt lock. webshotd cleans up the Pod
// separately because the job can finish before the container stops.
func (s *Service) run(
	ctx context.Context,
	job *store.Job,
	l link.Link,
	lock *store.AttemptLock,
) {
	id := job.ID
	ctx, span := s.tracer.Start(
		ctx,
		"capture.job",
		trace.WithTimestamp(job.CreatedAt),
		trace.WithAttributes(attribute.String("webshot.job.id", id.String())),
	)
	defer span.End()

	_, wait := s.tracer.Start(ctx, "capture.wait", trace.WithTimestamp(job.CreatedAt))
	wait.End(trace.WithTimestamp(*job.StartedAt))
	var result *store.Capture
	var runErr error
	var discardUpload bool
	category := "crawler_failed"
	// Processing a saved result, even after a restart, uses the time left
	// from submission. Only commit recovery and finalization get fresh time.
	jobCtx, cancel := context.WithDeadline(capture.WithJob(ctx, id), job.Deadline)
	defer cancel()
	ctx, stopMonitor := lock.Monitor(jobCtx)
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

		if runErr != nil && errors.Is(jobCtx.Err(), context.DeadlineExceeded) {
			category = "crawler_failed"
			runErr = &capture.Failure{Code: "timeout", Cause: runErr}
		}

		// Record the final job status using the session that holds the lock.
		// Give this write its own timeout even during shutdown.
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

		duration, err := lock.Finish(
			ctx,
			result,
			category,
			message,
		)
		if err != nil {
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

		// Another webshotd replica may reuse this S3 key. Delete the upload
		// only after this session records the job failure.
		if discardUpload {
			if err := s.Objects.Delete(ctx, id); err != nil {
				s.Error(ctx, "s3", "delete_object", err)
			}
		}

		s.captures.WithLabelValues(outcome).Inc()
		if duration == nil {
			return
		}

		// The database clock can move backwards, but counters cannot decrease.
		durationMS := *duration
		if durationMS < 0 {
			slog.WarnContext(
				ctx,
				"capture finished before its recorded start",
				"id",
				id,
				"duration_ms",
				durationMS,
			)
			durationMS = 0
		}

		s.durations.WithLabelValues(outcome).Add(float64(durationMS))
	}()

	if runErr = ctx.Err(); runErr != nil {
		return
	}
	var reason string
	reason, runErr = s.DB.Policy(
		ctx,
		l,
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
		// In webshotd this span covers reading the attempt result and building the WACZ.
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
		l,
		a.Hash,
	)
	if runErr != nil {
		category = "internal_server_error"

		return
	}

	if result != nil {
		return
	}

	// Upload the WACZ before committing the metadata that makes its URL public.
	if runErr = s.Objects.Put(
		ctx,
		id,
		a.WACZ,
	); runErr != nil {
		category = "s3_upload_failed"

		return
	}

	// Insert rechecks policy before committing the new capture.
	result, runErr = s.DB.Insert(
		ctx,
		id,
		l,
		a.Hash,
		a.ReplayURL,
		s.Config.AllowlistOnly,
	)
	if runErr == nil {
		return
	}
	if _, denied := errors.AsType[*capture.Failure](runErr); denied {
		discardUpload = true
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
			"keeping WACZ because the metadata commit could not be confirmed",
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

	discardUpload = true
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
