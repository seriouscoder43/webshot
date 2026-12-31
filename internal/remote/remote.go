// Package remote lets webshotd start capture Pods, receive attempt results
// from captured and clean up each Pod.
package remote

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/seriouscoder43/webshot/internal/archive"
	"github.com/seriouscoder43/webshot/internal/capture"
	"github.com/seriouscoder43/webshot/internal/config"
	"github.com/seriouscoder43/webshot/internal/kube"
	"github.com/seriouscoder43/webshot/internal/link"
	"github.com/seriouscoder43/webshot/internal/store"
	"github.com/seriouscoder43/webshot/internal/store/sharedstate"
)

type Runner struct {
	Config        config.Config
	CaptureConfig capture.Config
	DB            *store.Store
	Kube          *kube.Client

	waitingUploads atomic.Int64
}

// UploadsWaiting counts authorized submissions waiting for this replica
// to start reading the result body.
func (r *Runner) UploadsWaiting() int64 {
	return r.waitingUploads.Load()
}

// Capture reads an attempt result from PostgreSQL and builds the archive on
// success. If no result arrived, it checks the deadline and Pod status.
func (r *Runner) Capture(
	ctx context.Context,
	l link.Link,
) (archive.Result, error) {
	id, ok := capture.Job(ctx)
	if !ok {
		return archive.Result{}, fmt.Errorf("missing capture job UUID in context")
	}

	a, err := r.DB.AttemptWithResult(ctx, id)
	if err != nil {
		return archive.Result{}, err
	}

	if len(a.Result) == 0 {
		if !time.Now().Before(a.Deadline) {
			return archive.Result{}, context.DeadlineExceeded
		}
		if a.Revoked {
			return archive.Result{}, &capture.Failure{Code: "canceled"}
		}

		p, err := r.Kube.Get(ctx, a)
		if err != nil {
			return archive.Result{}, err
		}
		if p.Metadata.UID == "" || p.Metadata.UID != a.PodUID {
			return archive.Result{}, fmt.Errorf("capture Pod UID differs from the recorded UID")
		}

		// The result may have arrived between the first read and the Pod status check.
		a, err = r.DB.AttemptWithResult(ctx, id)
		if err != nil {
			return archive.Result{}, err
		}
		if len(a.Result) == 0 {
			return archive.Result{}, p.CaptureFailure()
		}
	}

	// The result write checked the deadline and revoked the attempt token.
	var result capture.Result
	if err = json.Unmarshal(a.Result, &result, json.RejectUnknownMembers(true)); err != nil {
		return archive.Result{}, err
	}
	if err = capture.Validate(result, r.Config); err != nil {
		return archive.Result{}, err
	}
	if result.Error != "" {
		if result.ErrorCode == "size_limit" {
			return archive.Result{}, capture.ErrSizeLimit
		}
		return archive.Result{}, &capture.Failure{
			Code:   result.ErrorCode,
			Detail: result.Error,
			Cause:  errors.New(result.Error),
		}
	}

	if result.Exchange.SeedURL != l.URL(true) && (r.Config.HTTPSOnly || result.Exchange.SeedURL != l.URL(false)) {
		return archive.Result{}, fmt.Errorf("unexpected initial URL in capture result")
	}
	if err = r.DB.Revoke(ctx, id); err != nil {
		return archive.Result{}, err
	}

	// webshotd builds the archive and computes the content hash from the responses.
	out, err := archive.Build(
		ctx,
		result.Exchange,
		"seed_url="+result.Exchange.SeedURL+"\nfinal_url="+result.Exchange.Main.URL+"\n",
		"",
	)
	if err != nil {
		return out, err
	}
	if int64(len(out.WACZ)) > r.Config.Crawler.SizeLimitBytes {
		return archive.Result{}, capture.ErrSizeLimit
	}
	// egressd uses the capture size limit to cap traffic while Chromium runs.
	// Now compare the recorded traffic with the actual archive size.
	if a.Downloaded > int64(len(out.WACZ))*r.Config.Crawler.NetworkRatio {
		return archive.Result{}, &capture.Failure{Code: "network_limit"}
	}
	return out, nil
}

// Cleanup deletes the Pod and Secret after webshotd revokes the attempt token.
// A true result with no error lets the caller release the reservation.
// A false result with no error means the caller should check again later.
func (r *Runner) Cleanup(ctx context.Context, id uuid.UUID) (bool, error) {
	a, err := r.DB.Attempt(ctx, id)
	if err != nil {
		return false, err
	}
	return r.cleanup(ctx, a)
}

// Keep all cleanup operations tied to the same attempt, even if another
// replica finishes replacing it after this one loses its session.
func (r *Runner) cleanup(ctx context.Context, a store.Attempt) (bool, error) {
	// webshotd records a deadline before creating the required Secret.
	// A revoked attempt without a deadline could never start its container.
	neverStarted := a.Revoked && a.Deadline.IsZero()

	p, err := r.Kube.Get(ctx, a)
	if errors.Is(err, kube.ErrNotFound) {
		// A Pod may be gone from the API while its node still runs it. An
		// earlier POST can also still be in flight when this GET returns 404.
		if (a.PodUID != "" || a.CreationRequested) && !a.Terminated && !(neverStarted && a.PodUID != "") {
			return false, nil
		}

		return true, r.Kube.DeleteSecret(ctx, a)
	}

	if err != nil {
		return false, err
	}

	if a.PodUID != "" && p.Metadata.UID != a.PodUID {
		return false, fmt.Errorf("capture Pod UID differs from the recorded UID")
	}
	if err := r.recordPod(ctx, a, p); err != nil {
		return false, err
	}
	a.PodUID = p.Metadata.UID

	if neverStarted || p.Terminated() {
		// Record termination before removing the finalizer so another replica
		// can release the reservation even after Kubernetes removes the Pod.
		if _, err = sharedstate.New(r.DB.Shared).ConfirmCaptureTermination(ctx, a.AttemptID); err != nil {
			return false, err
		}

		if err = r.Kube.Delete(ctx, a); err != nil {
			return false, err
		}

		if err = r.Kube.Finalize(ctx, a); err != nil {
			return false, err
		}

		return true, r.Kube.DeleteSecret(ctx, a)
	}

	if p.Metadata.DeletionTimestamp == nil {
		err = r.Kube.Delete(ctx, a)
	}

	return false, err
}

// Each replica serves one request per authorized attempt. Only result
// submissions compete for the memory used to decode and persist a body.
type captureHandler struct {
	*Runner
	active  sync.Map // attempt UUID to operation
	uploads chan struct{}
	metrics *requestMetrics
}

// Handler serves assignment, policy and result requests from capture Pods.
func (r *Runner) Handler(reg prometheus.Registerer) http.Handler {
	h := &captureHandler{
		Runner:  r,
		uploads: make(chan struct{}, 2),
		metrics: r.newRequestMetrics(reg),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/assignment", h.authorized("assignment", h.assignment))
	mux.HandleFunc("POST /v1/policy", h.authorized("policy", h.policy))
	mux.HandleFunc("PUT /v1/result", h.authorized("result", h.result))
	return mux
}

// Read only the fields needed by the listener. Fetching the saved result
// here could bring a large payload into memory outside the upload limit.
func (h *captureHandler) authorize(ctx context.Context, token string) (store.Attempt, error) {
	row, err := sharedstate.New(h.DB.Shared).AuthorizeCaptureAttempt(ctx, token)
	return store.Attempt{
		Token:     token,
		AttemptID: row.AttemptID,
		JobID:     row.JobID,
		Link:      row.Link,
		Deadline:  row.Deadline,
	}, err
}

func (h *captureHandler) authorized(
	operation string,
	serve func(http.ResponseWriter, *http.Request, store.Attempt),
) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		token, ok := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer ")
		if !ok || len(token) != 64 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		ctx, cancel := context.WithTimeout(req.Context(), h.Config.Crawler.JobTimeout())
		defer cancel()
		a, err := h.authorize(ctx, token)
		if errors.Is(err, pgx.ErrNoRows) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if err != nil {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}

		if active, busy := h.active.LoadOrStore(a.AttemptID, operation); busy {
			h.metrics.requests.WithLabelValues(operation, "rejected").Inc()
			if active == "result" && operation == "result" {
				http.Error(w, "result already submitted", http.StatusConflict)
			} else {
				http.Error(w, "attempt busy", http.StatusTooManyRequests)
			}
			return
		}
		defer h.active.Delete(a.AttemptID)
		h.metrics.requests.WithLabelValues(operation, "admitted").Inc()
		h.metrics.inFlight.Inc()
		defer h.metrics.inFlight.Dec()

		ctx, stop := context.WithDeadline(ctx, a.Deadline)
		defer stop()
		// For requests on an HTTP server, interrupt blocked socket reads too.
		// Canceling the context alone would leave the upload slot occupied.
		if req.Body != http.NoBody && ctx.Value(http.ServerContextKey) != nil {
			deadline, _ := ctx.Deadline()
			if err := http.NewResponseController(w).SetReadDeadline(deadline); err != nil {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
		}
		serve(w, req.WithContext(ctx), a)
	}
}

func (r *Runner) assignment(w http.ResponseWriter, req *http.Request, a store.Attempt) {
	proxy, err := capture.ResolveServiceURL(req.Context(), r.CaptureConfig.ProxyURL)
	if err != nil {
		http.Error(w, "proxy unavailable", 503)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.MarshalWrite(
		w,
		capture.Assignment{
			ID:       a.JobID,
			Link:     a.Link,
			Deadline: a.Deadline,
			Proxy:    proxy,
			Options:  capture.OptionsFrom(r.Config),
		},
	)
}

func (r *Runner) policy(w http.ResponseWriter, req *http.Request, _ store.Attempt) {
	var p capture.PolicyRequest

	if err := json.UnmarshalRead(
		http.MaxBytesReader(w, req.Body, 65536),
		&p,
		json.RejectUnknownMembers(true),
	); err != nil {
		http.Error(w, "invalid policy request", 400)
		return
	}

	l, err := link.Parse(p.Link)
	if err != nil {
		http.Error(w, "invalid policy link", 400)
		return
	}
	reason, err := r.DB.Policy(
		req.Context(),
		l,
		r.Config.AllowlistOnly,
	)
	if err != nil {
		http.Error(w, "policy unavailable", 503)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.MarshalWrite(w, capture.PolicyResponse{Reason: reason})
}

// waitForUpload holds neither a database connection nor the result body.
// The attempt keeps its request slot until the submission ends.
func (h *captureHandler) waitForUpload(ctx context.Context) error {
	h.waitingUploads.Add(1)
	defer h.waitingUploads.Add(-1)
	start := time.Now()
	defer func() { h.metrics.wait.Observe(time.Since(start).Seconds()) }()
	select {
	case h.uploads <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (h *captureHandler) result(w http.ResponseWriter, req *http.Request, a store.Attempt) {
	ctx := req.Context()
	queued := false
	select {
	case h.uploads <- struct{}{}:
	default:
		queued = true
		if err := h.waitForUpload(ctx); err != nil {
			http.Error(w, "attempt expired", http.StatusConflict)
			return
		}
	}
	defer func() { <-h.uploads }()
	if ctx.Err() != nil {
		http.Error(w, "attempt expired", http.StatusConflict)
		return
	}
	if queued {
		// egressd or another replica may have revoked the token during the wait.
		current, err := h.authorize(ctx, a.Token)
		if errors.Is(err, pgx.ErrNoRows) || ctx.Err() != nil {
			http.Error(w, "expired or duplicate result", http.StatusConflict)
			return
		}
		if err != nil {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		if current.AttemptID != a.AttemptID {
			http.Error(w, "expired or duplicate result", http.StatusConflict)
			return
		}
	}

	var result capture.Result
	// Cap the encoded payload separately from the decoded capture limit.
	// JSON and base64 framing can make the wire payload larger.
	limit := h.Config.Crawler.SizeLimitBytes*2 + 2<<20
	body := &resultReader{Reader: http.MaxBytesReader(w, req.Body, limit), total: h.metrics.bytes}
	h.metrics.uploads.Inc()
	defer func() {
		h.metrics.bytes.Sub(float64(body.read))
		h.metrics.uploads.Dec()
	}()

	if err := json.UnmarshalRead(
		body,
		&result,
		json.RejectUnknownMembers(true),
	); err != nil {
		if ctx.Err() != nil || errors.Is(err, os.ErrDeadlineExceeded) {
			http.Error(w, "attempt expired", http.StatusConflict)
			return
		}
		http.Error(w, "invalid or oversized result", 400)
		return
	}

	if err := capture.ValidateSubmission(result, h.Config); err != nil {
		http.Error(w, "invalid capture", 400)
		return
	}

	// Consume timings at admission only. Recovery must never replay observations.
	startups := result.Startups
	result.Startups = nil
	b, err := json.Marshal(result)
	if err != nil {
		http.Error(w, "invalid result", 400)
		return
	}

	// Only one replica can store the attempt result. The same update revokes
	// the attempt token.
	n, err := sharedstate.New(h.DB.Shared).SubmitCaptureResult(req.Context(), sharedstate.SubmitCaptureResultParams{
		AttemptID: a.AttemptID,
		Result:    b,
	})
	if err != nil {
		http.Error(w, "result unavailable", 503)
		return
	}

	if n != 1 {
		http.Error(w, "expired or duplicate result", 409)
		return
	}

	for _, s := range startups {
		h.metrics.startup.WithLabelValues("chromium").Observe(s.Chromium)
		h.metrics.startup.WithLabelValues("devtools").Observe(s.Devtools)
	}
	w.WriteHeader(http.StatusNoContent)
}
