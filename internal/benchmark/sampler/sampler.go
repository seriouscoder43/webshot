// Package sampler reads the dev guest's container cgroups. Container IDs let
// the host join samples to Pod events even after a capture Pod disappears.
package sampler

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const Interval = 250 * time.Millisecond

type Counters struct {
	CPUUsec, ThrottledUsec uint64
	Memory, Peak           uint64
	Cores                  float64
	MemoryLimit            uint64
}

type Frame struct {
	At           time.Time
	ElapsedNanos int64
	Containers   map[string]Counters
}

type reader struct {
	peak   *os.File
	limits Counters
}

func number(s string) (uint64, error) {
	return strconv.ParseUint(strings.TrimSpace(s), 10, 64)
}

func open(dir string, existing bool) (*reader, error) {
	cpu, err := os.ReadFile(filepath.Join(dir, "cpu.max"))
	if err != nil {
		return nil, err
	}
	fields := strings.Fields(string(cpu))
	if len(fields) != 2 {
		return nil, fmt.Errorf("invalid cpu.max %q", cpu)
	}
	r := &reader{}
	if fields[0] != "max" {
		quota, err := number(fields[0])
		period, perr := number(fields[1])
		if err != nil || perr != nil || period == 0 {
			return nil, fmt.Errorf("invalid cpu.max %q", cpu)
		}
		r.limits.Cores = float64(quota) / float64(period)
	}
	mem, err := os.ReadFile(filepath.Join(dir, "memory.max"))
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(string(mem)) != "max" {
		if r.limits.MemoryLimit, err = number(string(mem)); err != nil {
			return nil, err
		}
	}
	r.peak, err = os.OpenFile(filepath.Join(dir, "memory.peak"), os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	// The reset applies only to our open descriptor. Keep the lifetime
	// peak for containers created after sampling started.
	if existing {
		if _, err := r.peak.WriteString("reset"); err != nil {
			r.peak.Close()
			return nil, err
		}
	}
	return r, nil
}

func (r *reader) read(dir string) (Counters, error) {
	c := r.limits
	cpu, err := os.ReadFile(filepath.Join(dir, "cpu.stat"))
	if err != nil {
		return c, err
	}
	var usage, throttle bool
	for line := range strings.Lines(string(cpu)) {
		key, value, _ := strings.Cut(line, " ")
		switch key {
		case "usage_usec":
			c.CPUUsec, err = number(value)
			usage = true
		case "throttled_usec":
			c.ThrottledUsec, err = number(value)
			throttle = true
		}
		if err != nil {
			return c, err
		}
	}
	if !usage || !throttle {
		return c, fmt.Errorf("missing usage_usec or throttled_usec in %s/cpu.stat", dir)
	}
	mem, err := os.ReadFile(filepath.Join(dir, "memory.current"))
	if err != nil {
		return c, err
	}
	if c.Memory, err = number(string(mem)); err != nil {
		return c, err
	}
	if _, err = r.peak.Seek(0, io.SeekStart); err != nil {
		return c, err
	}
	peak, err := io.ReadAll(r.peak)
	if err != nil {
		return c, err
	}
	c.Peak, err = number(string(peak))
	return c, err
}

type readers map[string]*reader

func (rs readers) collect(root string, first bool) (map[string]Counters, error) {
	result := make(map[string]Counters)
	// Guaranteed Pods sit directly under kubepods.slice. The other
	// classes have one extra slice between the root and the Pod.
	for _, pattern := range []string{"*.slice/cri-containerd-*.scope", "*.slice/*.slice/cri-containerd-*.scope"} {
		dirs, err := filepath.Glob(filepath.Join(root, pattern))
		if err != nil {
			return nil, err
		}
		for _, dir := range dirs {
			id := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(dir), "cri-containerd-"), ".scope")
			r := rs[id]
			if r == nil {
				r, err = open(dir, first)
				if err != nil {
					if _, statErr := os.Stat(dir); errors.Is(statErr, os.ErrNotExist) {
						continue
					}
					return nil, err
				}
				rs[id] = r
			}
			c, err := r.read(dir)
			if err != nil {
				// The runtime can remove a container between any two reads.
				if _, statErr := os.Stat(dir); errors.Is(statErr, os.ErrNotExist) {
					continue
				}
				return nil, fmt.Errorf("sample %s: %w", id, err)
			}
			result[id] = c
		}
	}
	for id, r := range rs {
		if _, ok := result[id]; !ok {
			r.peak.Close()
			delete(rs, id)
		}
	}
	return result, nil
}

// Stream writes one frame per line until the host closes the SSH stream.
func Stream(w io.Writer) error {
	rs := make(readers)
	defer func() {
		for _, r := range rs {
			r.peak.Close()
		}
	}()
	tick := time.NewTicker(Interval)
	defer tick.Stop()
	var prev time.Time
	for {
		now := time.Now()
		values, err := rs.collect("/sys/fs/cgroup/kubepods.slice", prev.IsZero())
		if err != nil {
			return err
		}
		if len(values) == 0 {
			return fmt.Errorf("no containerd cgroups in the dev guest")
		}
		frame := Frame{At: now.UTC(), Containers: values}
		if !prev.IsZero() {
			frame.ElapsedNanos = now.Sub(prev).Nanoseconds()
		}
		data, err := json.Marshal(frame)
		if err != nil {
			return err
		}
		if _, err := w.Write(append(data, '\n')); err != nil {
			return err
		}
		prev = now
		<-tick.C
	}
}
