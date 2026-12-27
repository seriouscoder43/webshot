// Package benchmark measures real captures against the dev deployment.
// Persist observations independently of the reports computed from them.
package benchmark

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/seriouscoder43/webshot/internal/api"
	"github.com/seriouscoder43/webshot/internal/api/common"
	"github.com/seriouscoder43/webshot/internal/benchmark/sampler"
)

const (
	Page = "test-target/with-subresource"
	Idle = 5 * time.Second
)

type Run struct {
	ID, Revision, Context, Page string
	Generation                  string
	Dirty                       bool
	Started                     time.Time
	BudgetSeconds               int
	VMCPUs, VMMemoryMiB         int
	Workloads                   []Workload
	Failure                     string
}

type Workload struct {
	Name          string
	Count         int
	IntervalNanos int64
	Jobs          []Request
	Containers    map[string]Container
	Frames        []sampler.Frame
	StartupBefore string
	StartupAfter  string
}

type Request struct {
	Link         string
	Sent         time.Time
	LatencyNanos int64
	Status       int
	Problem      string
	Job          *api.CaptureJob
}

type Client struct {
	HTTP          *http.Client
	Public, Admin string
}

func (c Client) request(ctx context.Context, method, url string, data []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(data))
	if err != nil {
		return 0, nil, err
	}
	if data != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	return resp.StatusCode, b, err
}

func (c Client) Ready(ctx context.Context) error {
	status, _, err := c.request(ctx, http.MethodGet, c.Admin+"/health/ready", nil)
	if err != nil {
		return err
	}
	if status != http.StatusNoContent {
		return fmt.Errorf("dev readiness returned HTTP %d", status)
	}
	return nil
}

// WaitIdle returns the startup metrics from the same scrape that saw the
// queue drain. No extra HTTP traffic is needed to measure a workload.
func (c Client) WaitIdle(ctx context.Context) (string, error) {
	for {
		status, b, err := c.request(ctx, http.MethodGet, c.Admin+"/service/monitor", nil)
		if err != nil {
			return "", err
		}
		if status != http.StatusOK {
			return "", fmt.Errorf("dev metrics returned HTTP %d", status)
		}
		idle := true
		pending := map[string]bool{"capture_queue_pending": true, "capture_reservations": true, "capture_results_unfinished": true}
		for line := range bytes.Lines(b) {
			name, value, _ := bytes.Cut(line, []byte(" "))
			if pending[string(name)] {
				n, err := strconv.ParseUint(string(bytes.TrimSpace(value)), 10, 64)
				if err != nil {
					return "", fmt.Errorf("invalid %s metric: %w", name, err)
				}
				idle = idle && n == 0
				delete(pending, string(name))
			}
		}
		if len(pending) > 0 {
			return "", fmt.Errorf("missing dev metrics %v", pending)
		}
		if idle {
			return startupSnapshot(b), nil
		}
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("waiting for captures and reservations to clear: %w", ctx.Err())
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func (c Client) post(ctx context.Context, r *Request) error {
	body, err := json.Marshal(api.CreateCaptureJSONRequestBody{Link: r.Link})
	if err != nil {
		return err
	}
	start := time.Now()
	r.Sent = start.UTC()
	status, b, err := c.request(ctx, http.MethodPost, c.Public+"/v1/capture", body)
	r.LatencyNanos = time.Since(start).Nanoseconds()
	r.Status = status
	if err != nil {
		return err
	}
	if status == http.StatusTooManyRequests {
		var reason common.ErrorEnvelope
		if err := json.Unmarshal(b, &reason); err != nil {
			return err
		}
		r.Problem = reason.Error.Message
		if strings.TrimSpace(r.Problem) == "" {
			return fmt.Errorf("missing rejection reason")
		}
		return nil
	}
	if status != http.StatusAccepted {
		return fmt.Errorf("submission returned HTTP %d", status)
	}
	var job api.CaptureJob
	if err := json.Unmarshal(b, &job); err != nil {
		return err
	}
	if job.Uuid == uuid.Nil() || job.Link != r.Link || job.CreatedAt.IsZero() {
		return fmt.Errorf("unexpected job for %s", r.Link)
	}
	r.Job = &job
	return nil
}

func (c Client) finish(ctx context.Context, r *Request) error {
	id := r.Job.Uuid
	status, b, err := c.request(ctx, http.MethodGet, c.Public+"/v1/capture/jobs/"+id.String(), nil)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("job %s returned HTTP %d", id, status)
	}
	var j api.CaptureJob
	if err := json.Unmarshal(b, &j); err != nil {
		return err
	}
	if j.Uuid != id || j.Link != r.Link || !j.CreatedAt.Equal(r.Job.CreatedAt) || j.FinishedAt == nil ||
		(j.Status != api.Succeeded && j.Status != api.Failed) {
		return fmt.Errorf("missing or inconsistent final status for %s", id)
	}
	if j.Status == api.Succeeded && (j.Result == nil || j.Result.Uuid == uuid.Nil() || j.StartedAt == nil || j.Error != nil) {
		return fmt.Errorf("missing result or start time for %s", id)
	}
	if j.Status == api.Failed && (j.Error == nil || j.Error.Error.Message == "") {
		return fmt.Errorf("missing failure reason for %s", id)
	}
	if j.FinishedAt.Before(j.CreatedAt) || (j.StartedAt != nil && (j.StartedAt.Before(j.CreatedAt) || j.StartedAt.After(*j.FinishedAt))) {
		return fmt.Errorf("out-of-order timestamps for %s", id)
	}
	r.Job = &j
	if j.Error != nil {
		r.Problem = j.Error.Error.Message
	}
	return nil
}

// Exercise schedules arrivals independently of previous response times.
// Jobs carry the server's timestamps, in the same clock domain as the sampler.
func (c Client) Exercise(ctx context.Context, runID string, budget time.Duration, w *Workload) error {
	w.Jobs = make([]Request, w.Count)
	submissions := make([]error, w.Count)
	var wg sync.WaitGroup
	start := time.Now()
	for i := range w.Jobs {
		if wait := time.Until(start.Add(time.Duration(i) * time.Duration(w.IntervalNanos))); wait > 0 {
			select {
			case <-ctx.Done():
				wg.Wait()
				return ctx.Err()
			case <-time.After(wait):
			}
		}
		if ctx.Err() != nil {
			break
		}
		r := &w.Jobs[i]
		r.Link = fmt.Sprintf("%s?benchmark=%s-%s-%d", Page, runID, w.Name, i+1)
		wg.Go(func() {
			if err := c.post(ctx, r); err != nil {
				r.Problem = err.Error()
				submissions[i] = fmt.Errorf("request %d failed: %w", i+1, err)
			}
		})
	}
	wg.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	idle, cancel := context.WithTimeout(ctx, budget+20*time.Second)
	defer cancel()
	after, err := c.WaitIdle(idle)
	if err != nil {
		return err
	}
	w.StartupAfter = after
	var errs []error
	for i := range w.Jobs {
		r := &w.Jobs[i]
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if r.Job != nil {
			if err := c.finish(ctx, r); err != nil {
				r.Problem = err.Error()
				errs = append(errs, err)
			}
		} else if submissions[i] != nil {
			errs = append(errs, submissions[i])
		}
	}
	return errors.Join(errs...)
}
