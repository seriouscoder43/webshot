package remote

import (
	"io"

	"github.com/prometheus/client_golang/prometheus"
)

type requestMetrics struct {
	requests *prometheus.CounterVec
	inFlight prometheus.Gauge
	wait     prometheus.Histogram
	uploads  prometheus.Gauge
	bytes    prometheus.Gauge
}

func (r *Runner) newRequestMetrics(reg prometheus.Registerer) *requestMetrics {
	m := &requestMetrics{
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "capture_requests_total",
			Help: "Authorized requests by operation and admission to the attempt's request slot.",
		}, []string{"operation", "admission"}),
		inFlight: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "capture_requests_in_flight",
			Help: "Attempts with an active request on this replica, including queued uploads.",
		}),
		wait: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "capture_result_upload_wait_seconds",
			Help:    "Time queued for an upload slot, including waits that ended in cancellation or expiry.",
			Buckets: []float64{0.01, 0.05, 0.1, 0.2, 0.5, 1, 2, 5, 10, 20, 30, 45, 60, 75, 120},
		}),
		uploads: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "capture_result_uploads_in_flight",
			Help: "Authorized result submissions being decoded, validated or saved.",
		}),
		bytes: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "capture_result_upload_bytes_in_flight",
			Help: "Encoded body bytes read so far across active result submissions.",
		}),
	}
	for _, op := range []string{"assignment", "policy", "result"} {
		m.requests.WithLabelValues(op, "admitted")
		m.requests.WithLabelValues(op, "rejected")
	}
	waiting := prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "capture_result_uploads_waiting",
		Help: "Authorized submissions waiting for this replica to start reading their bodies.",
	}, func() float64 { return float64(r.UploadsWaiting()) })
	reg.MustRegister(m.requests, m.inFlight, waiting, m.wait, m.uploads, m.bytes)
	return m
}

// Count actual reads so chunked and interrupted uploads are included without
// trusting Content-Length or buffering a second copy of the body.
type resultReader struct {
	io.Reader
	total prometheus.Gauge
	read  int64
}

func (r *resultReader) Read(b []byte) (int, error) {
	n, err := r.Reader.Read(b)
	r.read += int64(n)
	r.total.Add(float64(n))
	return n, err
}
