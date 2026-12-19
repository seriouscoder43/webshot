// Package remote lets webshotd start capture Pods, receive attempt results
// from captured and clean up each Pod.
package remote

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/seriouscoder43/webshot/internal/archive"
	"github.com/seriouscoder43/webshot/internal/capture"
	"github.com/seriouscoder43/webshot/internal/config"
	"github.com/seriouscoder43/webshot/internal/kube"
	"github.com/seriouscoder43/webshot/internal/link"
	"github.com/seriouscoder43/webshot/internal/store"
	sql "github.com/seriouscoder43/webshot/sql"
)

type Runner struct {
	Config        config.Config
	CaptureConfig capture.Config
	DB            *store.Store
	Kube          *kube.Client
	mu            sync.Mutex
	submitting    map[uuid.UUID]bool
}

// Capture reads an attempt result from PostgreSQL and builds the WACZ on
// success. If no result arrived, it checks the deadline and Pod status.
func (r *Runner) Capture(
	ctx context.Context,
	l link.Link,
) (archive.Result, error) {
	id, ok := capture.Job(ctx)
	if !ok {
		return archive.Result{}, fmt.Errorf("missing capture job UUID in context")
	}

	a, err := r.DB.Attempt(ctx, id)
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
		a, err = r.DB.Attempt(ctx, id)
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

	// webshotd builds the WACZ and computes the content hash from the responses.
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
	// Now compare the recorded traffic with the actual WACZ size.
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
		if _, err = r.DB.Shared.Exec(
			ctx,
			sql.Query("confirm_capture_termination"),
			a.AttemptID,
		); err != nil {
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

// Handler serves the capture protocol. Each webshotd replica limits concurrent
// requests on this listener independently of the public and admin APIs.
func (r *Runner) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/assignment", r.assignment)
	mux.HandleFunc("POST /v1/policy", r.policy)
	mux.HandleFunc("PUT /v1/result", r.result)
	slots := make(chan struct{}, 8)

	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		select {
		case slots <- struct{}{}:
			defer func() {
				<-slots
			}()
		default:
			http.Error(w, "busy", 429)
			return
		}

		ctx, cancel := context.WithTimeout(
			req.Context(),
			r.Config.Crawler.JobTimeout(),
		)
		defer cancel()

		mux.ServeHTTP(w, req.WithContext(ctx))
	})
}

func (r *Runner) authorize(
	w http.ResponseWriter,
	req *http.Request,
) (store.Attempt, bool) {
	token, ok := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer ")
	if !ok || len(token) != 64 {
		http.Error(w, "unauthorized", 401)
		return store.Attempt{}, false
	}

	var id uuid.UUID
	err := r.DB.Shared.QueryRow(
		req.Context(),
		sql.Query("authorize_capture_attempt"),
		token,
	).Scan(&id)
	if err != nil {
		http.Error(w, "unauthorized", 401)
		return store.Attempt{}, false
	}

	a, err := r.DB.Attempt(req.Context(), id)
	if err != nil {
		http.Error(w, "unavailable", 503)
		return store.Attempt{}, false
	}

	return a, true
}

func (r *Runner) assignment(w http.ResponseWriter, req *http.Request) {
	a, ok := r.authorize(w, req)
	if !ok {
		return
	}

	proxy, err := url.Parse(r.CaptureConfig.ProxyURL)
	if err != nil {
		http.Error(w, "invalid proxy", 503)
		return
	}

	// webshotd resolves the egressd Service to one IPv4 address because
	// capture Pods cannot query DNS.
	addresses, err := net.DefaultResolver.LookupNetIP(
		req.Context(),
		"ip4",
		proxy.Hostname(),
	)
	if err != nil || len(addresses) != 1 {
		http.Error(w, "proxy unavailable", 503)
		return
	}

	proxy.Host = net.JoinHostPort(addresses[0].String(), proxy.Port())
	w.Header().Set("Content-Type", "application/json")
	_ = json.MarshalWrite(
		w,
		capture.Assignment{
			ID:       a.JobID,
			Link:     a.Link,
			Deadline: a.Deadline,
			Proxy:    proxy.String(),
			Options:  capture.OptionsFrom(r.Config),
		},
	)
}

func (r *Runner) policy(w http.ResponseWriter, req *http.Request) {
	_, ok := r.authorize(w, req)
	if !ok {
		return
	}

	var p capture.PolicyRequest

	if err := json.UnmarshalRead(
		http.MaxBytesReader(w, req.Body, 65536),
		&p,
		json.RejectUnknownMembers(true),
	); err != nil {
		http.Error(w, "invalid policy request", 400)
		return
	}

	reason, err := r.DB.Policy(
		req.Context(),
		p.Prefix,
		r.Config.AllowlistOnly,
	)
	if err != nil {
		http.Error(w, "policy unavailable", 503)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.MarshalWrite(w, capture.PolicyResponse{Reason: reason})
}

func (r *Runner) result(w http.ResponseWriter, req *http.Request) {
	a, ok := r.authorize(w, req)
	if !ok {
		return
	}

	// Limit concurrent decoding of the same attempt's payload on this replica.
	r.mu.Lock()

	if r.submitting == nil {
		r.submitting = map[uuid.UUID]bool{}
	}

	busy := r.submitting[a.AttemptID]
	if !busy {
		r.submitting[a.AttemptID] = true
	}

	r.mu.Unlock()

	if busy || len(a.Result) > 0 {
		http.Error(w, "result already submitted", 409)
		return
	}

	defer func() {
		r.mu.Lock()
		delete(r.submitting, a.AttemptID)
		r.mu.Unlock()
	}()

	var result capture.Result
	// Cap the encoded payload separately from the decoded capture limit.
	// JSON and base64 framing can make the wire payload larger.
	limit := r.Config.Crawler.SizeLimitBytes*2 + 2<<20

	if err := json.UnmarshalRead(
		http.MaxBytesReader(w, req.Body, limit),
		&result,
		json.RejectUnknownMembers(true),
	); err != nil {
		http.Error(w, "invalid or oversized result", 400)
		return
	}

	if err := capture.Validate(result, r.Config); err != nil {
		http.Error(w, "invalid capture", 400)
		return
	}

	b, err := json.Marshal(result)
	if err != nil {
		http.Error(w, "invalid result", 400)
		return
	}

	// Only one replica can store the attempt result. The same update revokes
	// the attempt token.
	tag, err := r.DB.Shared.Exec(
		req.Context(),
		sql.Query("submit_capture_result"),
		a.AttemptID,
		b,
	)
	if err != nil {
		http.Error(w, "result unavailable", 503)
		return
	}

	if tag.RowsAffected() != 1 {
		http.Error(w, "expired or duplicate result", 409)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}
