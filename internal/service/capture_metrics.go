package service

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/seriouscoder43/webshot/internal/store"
	sql "github.com/seriouscoder43/webshot/sql"
)

// captureMetrics reads queue and reservation counts from the shared database
// on each scrape so it includes work owned by other replicas.
type captureMetrics struct {
	db          *store.Store
	descriptors [3]*prometheus.Desc
}

func newCaptureMetrics(db *store.Store) *captureMetrics {
	return &captureMetrics{
		db: db,
		descriptors: [3]*prometheus.Desc{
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
	for _, d := range c.descriptors {
		ch <- d
	}
}

func (c *captureMetrics) Collect(ch chan<- prometheus.Metric) {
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
		ch <- prometheus.NewInvalidMetric(c.descriptors[0], err)
		return
	}

	for i, d := range c.descriptors {
		ch <- prometheus.MustNewConstMetric(
			d,
			prometheus.GaugeValue,
			float64(counts[i]),
		)
	}
}
