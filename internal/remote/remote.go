// Package remote connects trusted job orchestration to disposable Kubernetes workers.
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

func (r *Runner) Capture(
	ctx context.Context,
	l link.Link,
) (archive.Result, error) {
	id, ok := capture.Job(ctx)
	if !ok {
		return archive.Result{}, fmt.Errorf("missing durable capture identity")
	}

	a, err := r.DB.Attempt(ctx, id)
	if err != nil {
		return archive.Result{}, err
	}

	if len(a.Result) == 0 && (a.Revoked || !time.Now().Before(a.Deadline)) {
		if !time.Now().Before(a.Deadline) {
			return archive.Result{}, context.DeadlineExceeded
		}

		return archive.Result{}, &capture.Failure{Code: "canceled"}
	}

	var p kube.Pod

	if len(a.Result) == 0 {
		p, err = r.Kube.Get(ctx, a)
		if errors.Is(err, kube.ErrNotFound) && a.PodUID == "" {
			if a.CreationRequested {
				return archive.Result{}, fmt.Errorf("capture creation is unconfirmed")
			}

			// A timed-out POST may still create a pod. Persist intent before sending it.
			if _, err = r.DB.Shared.Exec(
				ctx,
				sql.Query("set_capture_creation_intent"),
				id,
				true,
			); err != nil {
				return archive.Result{}, err
			}

			p, err = r.Kube.Create(ctx, a)
			if kube.CreationRejected(err) {
				if _, resetErr := r.DB.Shared.Exec(
					ctx,
					sql.Query("set_capture_creation_intent"),
					id,
					false,
				); resetErr != nil {
					return archive.Result{}, errors.Join(err, resetErr)
				}
			}
		}

		if err != nil {
			return archive.Result{}, err
		}

		if a.PodUID != "" && p.Metadata.UID != a.PodUID {
			return archive.Result{}, fmt.Errorf("capture pod identity mismatch")
		}

		if a.PodUID == "" {
			_, err = r.DB.Shared.Exec(
				ctx,
				sql.Query("set_capture_pod_uid"),
				id,
				p.Metadata.UID,
			)
			if err != nil {
				return archive.Result{}, err
			}
		}
	}

	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()

	for {
		a, err = r.DB.Attempt(ctx, id)
		if err != nil {
			return archive.Result{}, err
		}

		if len(a.Result) > 0 {
			var result capture.Result

			if err = json.Unmarshal(
				a.Result,
				&result,
				json.RejectUnknownMembers(true),
			); err != nil {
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
				return archive.Result{}, fmt.Errorf("capture seed identity mismatch")
			}

			if err = r.DB.Revoke(ctx, id); err != nil {
				return archive.Result{}, err
			}

			// The archive and its identity are generated in the trusted process.
			out, err := archive.Build(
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

			if a.Downloaded > int64(len(out.WACZ))*r.Config.Crawler.NetworkRatio {
				return archive.Result{}, &capture.Failure{Code: "network_limit"}
			}

			return out, nil
		}

		if a.Revoked {
			return archive.Result{}, &capture.Failure{Code: "canceled"}
		}

		p, err = r.Kube.Get(ctx, a)
		if err != nil {
			return archive.Result{}, err
		}

		if p.Terminated() || p.Status.Reason == "Evicted" || p.Status.Reason == "DeadlineExceeded" {
			return archive.Result{}, p.CaptureFailure()
		}

		select {
		case <-ctx.Done():
			return archive.Result{}, ctx.Err()
		case <-ticker.C:
		}
	}
}

func (r *Runner) Cleanup(ctx context.Context, id uuid.UUID) (bool, error) {
	a, err := r.DB.Attempt(ctx, id)
	if err != nil {
		return false, err
	}

	p, err := r.Kube.Get(ctx, a)
	if errors.Is(err, kube.ErrNotFound) {
		// A missing API object is NOT evidence that an observed process stopped.
		if (a.PodUID != "" || a.CreationRequested) && !a.Terminated {
			return false, nil
		}

		return true, r.Kube.DeleteSecret(ctx, a)
	}

	if err != nil {
		return false, err
	}

	if a.PodUID == "" {
		a.PodUID = p.Metadata.UID

		if _, err = r.DB.Shared.Exec(
			ctx,
			sql.Query("set_capture_pod_uid"),
			id,
			a.PodUID,
		); err != nil {
			return false, err
		}
	}

	if p.Metadata.UID != a.PodUID {
		return false, fmt.Errorf("capture pod identity mismatch")
	}

	if p.Terminated() {
		// Persist termination evidence before deleting the API object.
		if _, err = r.DB.Shared.Exec(
			ctx,
			sql.Query("confirm_capture_termination"),
			id,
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

func (r *Runner) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/assignment", r.assignment)
	mux.HandleFunc("POST /v1/policy", r.policy)
	mux.HandleFunc("PUT /v1/result", r.result)
	slots := make(chan struct{}, r.Config.Crawler.Concurrency*4)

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
			r.Config.Crawler.RunTimeout+r.Config.Crawler.Overhead,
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
			ID:       a.ID,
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

	r.mu.Lock()

	if r.submitting == nil {
		r.submitting = map[uuid.UUID]bool{}
	}

	busy := r.submitting[a.ID]
	if !busy {
		r.submitting[a.ID] = true
	}

	r.mu.Unlock()

	if busy || len(a.Result) > 0 {
		http.Error(w, "result already submitted", 409)
		return
	}

	defer func() {
		r.mu.Lock()
		delete(r.submitting, a.ID)
		r.mu.Unlock()
	}()

	var result capture.Result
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

	tag, err := r.DB.Shared.Exec(
		req.Context(),
		sql.Query("submit_capture_result"),
		a.ID,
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
