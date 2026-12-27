package benchmark

import (
	"fmt"
	"math"
	"strings"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
)

const startupMetric = "capture_browser_startup_seconds"
const processStart = "process_start_time_seconds"

// Keep just these two metric families in their original Prometheus format.
func startupSnapshot(data []byte) string {
	var out strings.Builder
	for line := range strings.Lines(string(data)) {
		name := strings.TrimPrefix(line, "# TYPE ")
		if strings.HasPrefix(name, startupMetric) || strings.HasPrefix(name, processStart+" ") {
			out.WriteString(line)
		}
	}
	return out.String()
}

type startupPhase struct {
	Phase                string
	N                    uint64
	MeanMS, P50MS, P95MS *float64
}

func readStartup(snapshot string) (float64, map[string]*dto.Histogram, error) {
	parser := expfmt.NewTextParser(model.UTF8Validation)
	families, err := parser.TextToMetricFamilies(strings.NewReader(snapshot))
	if err != nil {
		return 0, nil, err
	}
	start := families[processStart].GetMetric()
	if len(start) != 1 || !(start[0].GetGauge().GetValue() > 0) {
		return 0, nil, fmt.Errorf("missing webshotd process start time")
	}
	phases := make(map[string]*dto.Histogram)
	for _, m := range families[startupMetric].GetMetric() {
		if len(m.Label) != 1 || m.Label[0].GetName() != "phase" || m.Histogram == nil {
			return 0, nil, fmt.Errorf("invalid %s metric", startupMetric)
		}
		name := m.Label[0].GetValue()
		if phases[name] != nil {
			return 0, nil, fmt.Errorf("duplicate %s histogram", name)
		}
		phases[name] = m.Histogram
	}
	return start[0].GetGauge().GetValue(), phases, nil
}

func startupStats(before, after string) ([]startupPhase, error) {
	start, a, err := readStartup(before)
	if err != nil {
		return nil, err
	}
	end, b, err := readStartup(after)
	if err != nil {
		return nil, err
	}
	if start != end {
		return nil, fmt.Errorf("webshotd restarted during measurement")
	}
	var phases []startupPhase
	for _, name := range []string{"chromium", "devtools"} {
		p, err := phaseDelta(a[name], b[name])
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if len(phases) > 0 && p.N != phases[0].N {
			return nil, fmt.Errorf("inconsistent browser startup counts")
		}
		p.Phase = name
		phases = append(phases, p)
	}
	return phases, nil
}

// Subtract cumulative counts first, then interpolate within the bucket
// containing each rank. An unbounded bucket has no finite estimate.
func phaseDelta(a, b *dto.Histogram) (startupPhase, error) {
	var p startupPhase
	for _, h := range []*dto.Histogram{a, b} {
		if h == nil || h.SampleCount == nil || h.SampleSum == nil || len(h.Bucket) < 2 ||
			!math.IsInf(h.Bucket[len(h.Bucket)-1].GetUpperBound(), 1) ||
			h.Bucket[len(h.Bucket)-1].GetCumulativeCount() != h.GetSampleCount() {
			return p, fmt.Errorf("missing or incomplete histogram")
		}
	}
	if len(a.Bucket) != len(b.Bucket) {
		return p, fmt.Errorf("histogram buckets changed")
	}
	sum := b.GetSampleSum() - a.GetSampleSum()
	if b.GetSampleCount() < a.GetSampleCount() || sum < 0 || math.IsNaN(sum) || math.IsInf(sum, 0) {
		return p, fmt.Errorf("invalid or reset histogram counters")
	}
	p.N = b.GetSampleCount() - a.GetSampleCount()
	if p.N > 0 {
		p.MeanMS = new(sum * 1000 / float64(p.N))
	}
	var lower float64
	var previous uint64
	for i, bucket := range b.Bucket {
		upper := bucket.GetUpperBound()
		old, current := a.Bucket[i].GetCumulativeCount(), bucket.GetCumulativeCount()
		if upper != a.Bucket[i].GetUpperBound() || upper <= lower {
			return p, fmt.Errorf("invalid or changed histogram bounds")
		}
		if current < old || current-old < previous || current-old > p.N {
			return p, fmt.Errorf("invalid or reset bucket counters")
		}
		count := current - old
		if count > previous && !math.IsInf(upper, 1) {
			estimate := func(q float64, dst **float64) {
				rank := q * float64(p.N)
				if rank > float64(previous) && rank <= float64(count) {
					fraction := (rank - float64(previous)) / float64(count-previous)
					*dst = new(1000 * (lower + (upper-lower)*fraction))
				}
			}
			estimate(.50, &p.P50MS)
			estimate(.95, &p.P95MS)
		}
		lower, previous = upper, count
	}
	return p, nil
}
