package service

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/seriouscoder43/webshot/internal/store"
	sql "github.com/seriouscoder43/webshot/sql"
)

// captureMetrics reports local job completions and shared capture state.
type captureMetrics struct {
	db       *store.Store
	finished *prometheus.Desc
	timeouts *prometheus.Desc
	gauges   [5]*prometheus.Desc
}

func newCaptureMetrics(db *store.Store) *captureMetrics {
	return &captureMetrics{
		db: db,
		finished: prometheus.NewDesc(
			"capture_jobs_finished_total",
			"Capture jobs this replica finished, including jobs that failed before running.",
			[]string{"result"},
			nil,
		),
		timeouts: prometheus.NewDesc(
			"capture_jobs_timed_out_total",
			"Capture timeouts recorded by this replica, by job status before failure.",
			[]string{"stage"},
			nil,
		),
		gauges: [5]*prometheus.Desc{
			prometheus.NewDesc(
				"capture_queue_pending",
				"Pending capture jobs, including those waiting for a Pod to start.",
				nil,
				nil,
			),
			prometheus.NewDesc(
				"capture_reservations",
				"Reserved capture attempts, including those awaiting Pod cleanup.",
				nil,
				nil,
			),
			prometheus.NewDesc(
				"capture_termination_unconfirmed",
				"Reserved attempts for finished jobs without confirmed Pod termination.",
				nil,
				nil,
			),
			prometheus.NewDesc(
				"capture_results_unfinished",
				"Saved results for running jobs, including those being processed.",
				nil,
				nil,
			),
			prometheus.NewDesc(
				"capture_oldest_result_age_seconds",
				"Age of the oldest saved result for a running job, or zero when none remain.",
				nil,
				nil,
			),
		},
	}
}

func (c *captureMetrics) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.finished
	ch <- c.timeouts
	for _, d := range c.gauges {
		ch <- d
	}
}

func (c *captureMetrics) Collect(ch chan<- prometheus.Metric) {
	succeeded, failed := c.db.FinishedJobs()
	ch <- prometheus.MustNewConstMetric(c.finished, prometheus.CounterValue, float64(succeeded), "succeeded")
	ch <- prometheus.MustNewConstMetric(c.finished, prometheus.CounterValue, float64(failed), "failed")
	pending, running := c.db.TimedOutJobs()
	ch <- prometheus.MustNewConstMetric(c.timeouts, prometheus.CounterValue, float64(pending), "pending")
	ch <- prometheus.MustNewConstMetric(c.timeouts, prometheus.CounterValue, float64(running), "running")

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	var pendingJobs, reserved, unconfirmed, unfinished int64
	var oldest float64
	err := c.db.Shared.QueryRow(
		ctx,
		sql.Query("select_capture_lifecycle_counts"),
	).Scan(
		&pendingJobs,
		&reserved,
		&unconfirmed,
		&unfinished,
		&oldest,
	)
	if err != nil {
		ch <- prometheus.NewInvalidMetric(c.gauges[0], err)
		return
	}

	values := [...]float64{float64(pendingJobs), float64(reserved), float64(unconfirmed), float64(unfinished), oldest}
	for i, d := range c.gauges {
		ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, values[i])
	}
}
