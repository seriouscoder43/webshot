package benchmark

import (
	"math"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

func exampleStartup(values ...float64) string {
	reg := prometheus.NewRegistry()
	start := prometheus.NewGauge(prometheus.GaugeOpts{Name: processStart, Help: "Started"})
	start.Set(123)
	phases := prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: startupMetric, Help: "Startup", Buckets: []float64{.1, .2, .5},
	}, []string{"phase"})
	reg.MustRegister(start, phases)
	for _, name := range []string{"chromium", "devtools"} {
		h := phases.WithLabelValues(name)
		for _, v := range values {
			h.Observe(v)
		}
	}
	rec := httptest.NewRecorder()
	promhttp.HandlerFor(reg, promhttp.HandlerOpts{}).ServeHTTP(rec, httptest.NewRequest("GET", "/service/monitor", nil))
	return startupSnapshot(rec.Body.Bytes())
}

func TestStartupStats(t *testing.T) {
	before := exampleStartup(.02, .45)
	after := exampleStartup(.02, .45, .05, .15, .25, .35)
	phases, err := startupStats(before, after)
	if err != nil || len(phases) != 2 {
		t.Fatalf("startup phases: %v %v", phases, err)
	}
	for _, p := range phases {
		if p.N != 4 || math.Abs(*p.MeanMS-200) > 1e-8 || *p.P50MS != 200 || math.Abs(*p.P95MS-470) > 1e-8 {
			t.Errorf("%s: count %d, mean %g, p50 %g, p95 %g", p.Phase, p.N, *p.MeanMS, *p.P50MS, *p.P95MS)
		}
	}
	empty, err := startupStats(before, before)
	if err != nil || empty[0].N != 0 || empty[0].MeanMS != nil || empty[0].P50MS != nil || empty[0].P95MS != nil {
		t.Fatalf("empty workload: %v %v", empty, err)
	}
	overflow, err := startupStats(before, exampleStartup(.02, .45, 1))
	if err != nil || overflow[0].P50MS != nil || overflow[0].P95MS != nil {
		t.Fatalf("unbounded percentiles: %v %v", overflow, err)
	}
}

func TestUnavailableStartupStats(t *testing.T) {
	before, after := exampleStartup(.05), exampleStartup(.05, .15)
	for _, tc := range []struct{ snapshot, want string }{
		{"", "missing"},
		{strings.ReplaceAll(after, "chromium", "unknown"), "missing"},
		{strings.Replace(after, " 123\n", " 456\n", 1), "restarted"},
		{exampleStartup(), "reset"},
		{exampleStartup(.15, .15), "reset"},
		{strings.ReplaceAll(after, `le="0.1"`, `le="0.09"`), "bounds"},
	} {
		w := exampleWorkload()
		w.StartupBefore, w.StartupAfter = before, tc.snapshot
		s := summarize(w, 1)
		if len(s.Startup) != 0 || !strings.Contains(strings.Join(s.Warnings, " "), tc.want) {
			t.Fatalf("want unavailable statistics with %q, got %v %v", tc.want, s.Startup, s.Warnings)
		}
	}
}
