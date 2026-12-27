package benchmark

import (
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/seriouscoder43/webshot/internal/api"
	"github.com/seriouscoder43/webshot/internal/benchmark/sampler"
)

type distribution struct {
	N                   int
	Mean, P50, P95, Max float64
}

// Use the nearest rank, including for small samples.
func stats(samples []float64) distribution {
	n := len(samples)
	if n == 0 {
		return distribution{}
	}
	slices.Sort(samples)
	var sum float64
	for _, v := range samples {
		sum += v
	}
	return distribution{n, sum / float64(n), samples[(n-1)/2], samples[(95*n-1)/100], samples[n-1]}
}

type capture struct {
	Number, HTTP                        int
	ID, Outcome, Problem                string
	PostMS, From, Queue, Running, Total float64
	Started, Finished                   bool
	Points                              map[int]*point
}

type summary struct {
	Name, Interval              string
	Count                       int
	Start                       time.Time
	Seconds, Throughput         float64
	Outcomes                    map[string]int
	Post, Queue, Running, Total distribution
	Startup                     []startupPhase
	Captures                    []capture
	Timeline                    []moment
	Services                    []*service
	Images                      map[string][]string
	Warnings                    []string
	ProbeActivity               bool
}

func summarize(w Workload, budget int) summary {
	s := summary{
		Name: w.Name, Interval: time.Duration(w.IntervalNanos).String(), Count: w.Count,
		Outcomes: map[string]int{}, Images: map[string][]string{},
	}
	for _, r := range w.Jobs {
		if j := r.Job; j != nil && (s.Start.IsZero() || j.CreatedAt.Before(s.Start)) {
			s.Start = j.CreatedAt
		}
	}
	if w.Count > len(w.Jobs) {
		s.Outcomes["Incomplete"] = w.Count - len(w.Jobs)
	}
	var posts, queue, running, total []float64
	for i, r := range w.Jobs {
		c := capture{Number: i + 1, HTTP: r.Status, Problem: r.Problem, Outcome: "Incomplete"}
		if !r.Sent.IsZero() {
			c.PostMS = float64(r.LatencyNanos) / 1e6
			posts = append(posts, c.PostMS)
		}
		if r.Status == http.StatusTooManyRequests {
			c.Outcome = "Rejected"
		}
		if j := r.Job; j != nil {
			c.ID = j.Uuid.String()
			c.From = j.CreatedAt.Sub(s.Start).Seconds()
			c.Started, c.Finished = j.StartedAt != nil, j.FinishedAt != nil
			if c.Finished {
				c.Total = j.FinishedAt.Sub(j.CreatedAt).Seconds()
				s.Seconds = max(s.Seconds, j.FinishedAt.Sub(s.Start).Seconds())
				c.Queue = c.Total
				if c.Started {
					c.Queue = j.StartedAt.Sub(j.CreatedAt).Seconds()
					c.Running = j.FinishedAt.Sub(*j.StartedAt).Seconds()
				}
				switch {
				case j.Status == api.Succeeded:
					c.Outcome = "On time"
					if c.Total > float64(budget) {
						c.Outcome = "Late"
					}
					queue = append(queue, c.Queue)
					running = append(running, c.Running)
					total = append(total, c.Total)
				case strings.HasSuffix(r.Problem, "timed out"):
					c.Outcome = "Queue timeout"
					if c.Started {
						c.Outcome = "Run timeout"
					}
				default:
					c.Outcome = "Failed"
				}
			}
		}
		s.Outcomes[c.Outcome]++
		s.Captures = append(s.Captures, c)
	}
	s.Post, s.Queue, s.Running, s.Total = stats(posts), stats(queue), stats(running), stats(total)
	phases, err := startupStats(w.StartupBefore, w.StartupAfter)
	if err != nil {
		s.Warnings = append(s.Warnings, "Browser startup unavailable: "+err.Error())
	} else if phases[0].N < uint64(s.Total.N) {
		s.Warnings = append(s.Warnings, "Fewer browser startups than successful captures")
	} else {
		s.Startup = phases
	}
	if s.Seconds > 0 {
		s.Throughput = float64(s.Outcomes["On time"]) / s.Seconds
	} else {
		s.Warnings = append(s.Warnings, "No completed jobs to define the measurement window.")
		if len(w.Frames) > 0 {
			s.Start = w.Frames[0].At
		}
	}
	s.resources(w)
	return s
}

type moment struct {
	T               float64
	Queued, Running int
}

// One point represents an aligned sum of all instances of a service.
// CPU is unknown when the preceding observation is missing or invalid.
type point struct {
	CPU                                *float64
	RAM, CPULimit, RAMLimit, Throttled float64
	Instances                          int
}

type service struct {
	Name, Group                                        string
	Points                                             []*point
	CPU, RAM, CPUBefore, CPUAfter, RAMBefore, RAMAfter distribution
	CPUAt, RAMAt, CoreSeconds, Throttled, KernelPeak   float64
	CPUPct, RAMPct                                     *float64
}

const (
	mainGroup    = "Capture & storage"
	supportGroup = "Support"
	mib          = 1024 * 1024
)

func (c Container) service() string {
	if c.Namespace == "webshot-probe" {
		return "probe/" + c.Name
	}
	return c.Name
}

func group(name string) string {
	switch name {
	case "webshotd", "captured", "egressd", "postgres", "seaweedfs":
		return mainGroup
	}
	return supportGroup
}

func (p *point) add(c, previous sampler.Counters, seconds float64, valid bool) {
	if p.Instances == 0 && valid {
		p.CPU = new(float64)
	}
	if !valid {
		p.CPU = nil
	} else if p.CPU != nil {
		*p.CPU += float64(c.CPUUsec-previous.CPUUsec) / 1e6 / seconds
		p.Throttled += float64(c.ThrottledUsec-previous.ThrottledUsec) / 1e6
	}
	// A group with an unlimited member has no combined limit.
	if p.Instances == 0 || p.CPULimit != 0 {
		p.CPULimit += c.Cores
	}
	if c.Cores == 0 {
		p.CPULimit = 0
	}
	if p.Instances == 0 || p.RAMLimit != 0 {
		p.RAMLimit += float64(c.MemoryLimit) / mib
	}
	if c.MemoryLimit == 0 {
		p.RAMLimit = 0
	}
	p.RAM += float64(c.Memory) / mib
	p.Instances++
}

func (s *summary) resources(w Workload) {
	services := map[string]*service{}
	register := func(name, category string) {
		if services[name] == nil {
			services[name] = &service{Name: name, Group: category, Points: make([]*point, len(w.Frames))}
		}
	}
	register(mainGroup, "")
	register(supportGroup, "")
	register("captured", mainGroup)
	for _, c := range w.Containers {
		name := c.service()
		register(name, group(name))
		if !slices.Contains(s.Images[name], c.Image) {
			s.Images[name] = append(s.Images[name], c.Image)
			slices.Sort(s.Images[name])
		}
	}
	jobs := map[string]*capture{}
	for i := range s.Captures {
		c := &s.Captures[i]
		if c.ID != "" {
			jobs[c.ID] = c
		}
	}
	seen := map[string]bool{}
	pods := map[string]string{}
	warnings := map[string]bool{}
	var prev map[string]sampler.Counters
	for i, f := range w.Frames {
		m := moment{T: f.At.Sub(s.Start).Seconds()}
		for _, j := range jobs {
			if j.Finished && j.From <= m.T && m.T < j.From+j.Total {
				if j.Started && m.T >= j.From+j.Queue {
					m.Running++
				} else {
					m.Queued++
				}
			}
		}
		s.Timeline = append(s.Timeline, m)
		dt := time.Duration(f.ElapsedNanos)
		gap := dt > 2*sampler.Interval || dt <= 0 || (i > 0 && f.At.Sub(w.Frames[i-1].At) > 2*sampler.Interval)
		if i > 0 && gap {
			warnings["Missing sampler intervals"] = true
		}
		for _, id := range slices.Sorted(maps.Keys(f.Containers)) {
			c, ok := w.Containers[id]
			if !ok {
				warnings["Missing container metadata"] = true
				continue
			}
			name := c.service()
			if c.Namespace == "webshot-probe" && m.T >= 0 && m.T <= s.Seconds {
				s.ProbeActivity = true
			}
			current := f.Containers[id]
			old, present := prev[id]
			valid := i > 0 && !gap
			// A newly created cgroup starts at zero. Never subtract
			// counters across a gap, reset or change of container ID.
			if (!present && seen[id]) || current.CPUUsec < old.CPUUsec || current.ThrottledUsec < old.ThrottledUsec {
				valid = false
				warnings[name+" has missing or reset counters"] = true
			}
			seen[id] = true
			key := c.Namespace + "/" + c.Pod + "/" + c.Name
			if last := pods[key]; last != "" && last != id {
				warnings[name+" restarted"] = true
			}
			pods[key] = id
			for _, serviceName := range []string{name, group(name)} {
				svc := services[serviceName]
				if svc.Points[i] == nil {
					svc.Points[i] = &point{}
				}
				svc.Points[i].add(current, old, dt.Seconds(), valid)
				if serviceName == name {
					svc.KernelPeak = max(svc.KernelPeak, float64(current.Peak)/mib)
				}
			}
			if name == "captured" {
				j := jobs[c.Job]
				if j == nil {
					warnings["Unrelated capture traffic"] = true
					continue
				}
				if j.Points == nil {
					j.Points = map[int]*point{}
				}
				if j.Points[i] == nil {
					j.Points[i] = &point{}
				}
				j.Points[i].add(current, old, dt.Seconds(), valid)
			}
		}
		for name, svc := range services {
			if svc.Points[i] != nil {
				continue
			}
			if name == "captured" || strings.HasPrefix(name, "probe/") {
				p := &point{}
				if !gap {
					p.CPU = new(float64)
				}
				svc.Points[i] = p
			} else if svc.Group != "" {
				warnings[name+" has missing samples"] = true
				services[svc.Group].Points[i] = nil
			}
		}
		prev = f.Containers
	}
	for _, j := range s.Captures {
		if (j.Outcome == "On time" || j.Outcome == "Late") && len(j.Points) == 0 {
			warnings[fmt.Sprintf("No captured samples for request %d", j.Number)] = true
		}
	}
	for _, name := range slices.Sorted(maps.Keys(services)) {
		svc := services[name]
		svc.measure(s.Timeline, w.Frames, s.Seconds)
		s.Services = append(s.Services, svc)
	}
	if len(s.Timeline) < 2 || s.Timeline[0].T >= 0 || s.Timeline[len(s.Timeline)-1].T < s.Seconds {
		warnings["Samples do not cover the entire workload"] = true
	}
	s.Warnings = append(s.Warnings, slices.Sorted(maps.Keys(warnings))...)
}

func ratio(peak *float64, value, limit float64) *float64 {
	if limit > 0 {
		pct := 100 * value / limit
		if peak == nil || pct > *peak {
			return &pct
		}
	}
	return peak
}

func (svc *service) measure(timeline []moment, frames []sampler.Frame, seconds float64) {
	var cpu, ram, cpuBefore, cpuAfter, ramBefore, ramAfter []float64
	var cpuMax, ramMax, observed float64
	for i, p := range svc.Points {
		if p == nil {
			continue
		}
		t := timeline[i].T
		dt := time.Duration(frames[i].ElapsedNanos).Seconds()
		switch {
		case t < 0 && t >= -Idle.Seconds():
			ramBefore = append(ramBefore, p.RAM)
			if p.CPU != nil {
				cpuBefore = append(cpuBefore, *p.CPU)
			}
		case t > seconds && t > timeline[len(timeline)-1].T-Idle.Seconds():
			ramAfter = append(ramAfter, p.RAM)
			if p.CPU != nil && t-dt >= seconds {
				cpuAfter = append(cpuAfter, *p.CPU)
			}
		case seconds > 0 && t >= 0 && t <= seconds:
			ram = append(ram, p.RAM)
			if p.RAM > ramMax || len(ram) == 1 {
				ramMax, svc.RAMAt = p.RAM, t
			}
			svc.RAMPct = ratio(svc.RAMPct, p.RAM, p.RAMLimit)
		}
		// Apportion intervals straddling a boundary by the time inside it.
		overlap := math.Min(t, seconds) - math.Max(t-dt, 0)
		if p.CPU != nil && overlap > 0 {
			cpu = append(cpu, *p.CPU)
			observed += overlap
			svc.CoreSeconds += *p.CPU * overlap
			svc.Throttled += p.Throttled * overlap / dt
			if *p.CPU > cpuMax || len(cpu) == 1 {
				cpuMax, svc.CPUAt = *p.CPU, t
			}
			svc.CPUPct = ratio(svc.CPUPct, *p.CPU, p.CPULimit)
		}
	}
	svc.CPUBefore, svc.CPUAfter = stats(cpuBefore), stats(cpuAfter)
	svc.RAMBefore, svc.RAMAfter = stats(ramBefore), stats(ramAfter)
	svc.CPU, svc.RAM = stats(cpu), stats(ram)
	if observed > 0 {
		svc.CPU.Mean = svc.CoreSeconds / observed
	}
}
