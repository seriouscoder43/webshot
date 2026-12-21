package service

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/seriouscoder43/webshot/internal/store"
	sql "github.com/seriouscoder43/webshot/sql"
)

// captureMetrics reports local job completions and shared queue and reservation counts.
type captureMetrics struct {
	db       *store.Store
	finished *prometheus.Desc
	gauges   [3]*prometheus.Desc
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
		gauges: [3]*prometheus.Desc{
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
		},
	}
}

func (c *captureMetrics) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.finished
	for _, d := range c.gauges {
		ch <- d
	}
}

func (c *captureMetrics) Collect(ch chan<- prometheus.Metric) {
	succeeded, failed := c.db.FinishedJobs()
	ch <- prometheus.MustNewConstMetric(c.finished, prometheus.CounterValue, float64(succeeded), "succeeded")
	ch <- prometheus.MustNewConstMetric(c.finished, prometheus.CounterValue, float64(failed), "failed")

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	var counts [3]int64
	err := c.db.Shared.QueryRow(
		ctx,
		sql.Query("select_capture_lifecycle_counts"),
	).Scan(
		&counts[0],
		&counts[1],
		&counts[2],
	)
	if err != nil {
		ch <- prometheus.NewInvalidMetric(c.gauges[0], err)
		return
	}

	for i, d := range c.gauges {
		ch <- prometheus.MustNewConstMetric(
			d,
			prometheus.GaugeValue,
			float64(counts[i]),
		)
	}
}
