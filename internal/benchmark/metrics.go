package benchmark

import (
	"fmt"
	"io"
	"math"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
)

func parseMetrics(r io.Reader) (map[string]*dto.MetricFamily, error) {
	parser := expfmt.NewTextParser(model.UTF8Validation)
	return parser.TextToMetricFamilies(r)
}

func capturesIdle(r io.Reader) (bool, error) {
	families, err := parseMetrics(r)
	if err != nil {
		return false, fmt.Errorf("parse dev metrics: %w", err)
	}
	idle := true
	for _, name := range []string{"capture_queue_pending", "capture_reservations", "capture_results_unfinished"} {
		samples := families[name].GetMetric()
		if len(samples) == 0 {
			return false, fmt.Errorf("missing dev metrics: %s", name)
		}
		if len(samples) != 1 || len(samples[0].Label) != 0 || samples[0].Gauge == nil || samples[0].Gauge.Value == nil {
			return false, fmt.Errorf("invalid %s metric: expected one unlabeled gauge", name)
		}
		n := *samples[0].Gauge.Value
		if n < 0 || n >= 1<<64 || n != math.Trunc(n) {
			return false, fmt.Errorf("invalid %s metric: expected an unsigned integer, got %g", name, n)
		}
		idle = idle && n == 0
	}
	return idle, nil
}
