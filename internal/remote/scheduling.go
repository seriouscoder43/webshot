package remote

import (
	"context"
	"errors"
	"fmt"
	"time"
	"uuid"

	"github.com/seriouscoder43/webshot/internal/capture"
	"github.com/seriouscoder43/webshot/internal/kube"
	"github.com/seriouscoder43/webshot/internal/link"
	"github.com/seriouscoder43/webshot/internal/store"
	sql "github.com/seriouscoder43/webshot/sql"
)

// Reconcile advances scheduling and returns attempts ready for result handling
// or cleanup. Neither waiting for a Pod nor running Chromium holds a session lock.
func (r *Runner) Reconcile(ctx context.Context, reservations []store.Reservation) ([]uuid.UUID, error) {
	var ready []uuid.UUID
	var live []store.Reservation
	now := time.Now()
	for _, a := range reservations {
		if a.Status == "failed" || a.Status == "succeeded" || a.HasResult ||
			(a.Deadline != nil && !now.Before(*a.Deadline)) {
			ready = append(ready, a.ID)
		} else {
			live = append(live, a)
		}
	}
	if len(live) == 0 {
		return ready, nil
	}

	pods, err := r.Kube.Pods(ctx)
	if err != nil {
		return ready, err
	}

	var failures []error
	for _, a := range live {
		if ctx.Err() != nil {
			return ready, errors.Join(append(failures, ctx.Err())...)
		}
		p, found := pods[kube.Name(store.Attempt{ID: a.ID})]
		if a.Status == "running" {
			if !found || p.Metadata.UID != a.PodUID || podStopped(p) {
				ready = append(ready, a.ID)
				continue
			}
			if p.Status.Phase != "Pending" {
				continue
			}
		} else if found && a.PodUID == p.Metadata.UID && a.PodUID != "" &&
			!podStarted(p) && !podStopped(p) {
			continue
		}

		if err := r.advance(ctx, a.ID); err != nil {
			failures = append(failures, fmt.Errorf("schedule capture %s: %w", a.ID, err))
		}
	}

	return ready, errors.Join(failures...)
}

func podStarted(p kube.Pod) bool {
	return p.Spec.NodeName != "" && p.Status.StartTime != nil
}

func podStopped(p kube.Pod) bool {
	return p.Metadata.DeletionTimestamp != nil || p.Status.Phase == "Failed" || p.Status.Phase == "Succeeded"
}

// advance handles one scheduling step. Another webshotd replica can resume
// from the saved Pod UID, creation_requested flag and attempt deadline.
func (r *Runner) advance(ctx context.Context, id uuid.UUID) error {
	lock, err := r.DB.LockAttempt(ctx, id)
	if err != nil || lock == nil {
		return err
	}
	defer lock.Unlock()

	a, err := r.DB.Attempt(ctx, id)
	if err != nil || !a.Reserved || a.Revoked {
		return err
	}
	if !a.Deadline.IsZero() && !time.Now().Before(a.Deadline) {
		return nil
	}

	p, err := r.Kube.Get(ctx, a)
	if errors.Is(err, kube.ErrNotFound) {
		if !a.Deadline.IsZero() {
			return nil // webshotd revokes the attempt token when it processes the result.
		}
		if a.PodUID != "" || a.CreationRequested {
			return failBeforeStart(ctx, lock, fmt.Errorf("cannot confirm whether Kubernetes created the capture Pod"))
		}
		return r.createPod(ctx, a, lock)
	}
	if err != nil {
		return err
	}
	if p.Metadata.UID == "" || (a.PodUID != "" && a.PodUID != p.Metadata.UID) {
		return failBeforeStart(ctx, lock, fmt.Errorf("capture Pod UID differs from the recorded UID"))
	}
	if err = r.recordPod(ctx, a, p); err != nil {
		return err
	}
	a.PodUID = p.Metadata.UID
	if podStopped(p) {
		if a.Deadline.IsZero() {
			return failBeforeStart(ctx, lock, p.CaptureFailure())
		}
		return nil
	}
	if !podStarted(p) {
		return nil
	}

	if a.Deadline.IsZero() {
		if err = r.checkPolicy(ctx, a, lock); err != nil {
			return err
		}
		deadline := p.Status.StartTime.Add(r.Config.Crawler.RunTimeout + r.Config.Crawler.Overhead)
		if !time.Now().Before(deadline) {
			return failBeforeStart(ctx, lock, context.DeadlineExceeded)
		}
		// Record the deadline before creating the Secret. Without the Secret
		// Kubernetes cannot start the container.
		started, err := r.DB.StartAttempt(ctx, a, deadline)
		if err != nil || !started {
			return err
		}
	}
	return r.Kube.Grant(ctx, a)
}

func (r *Runner) createPod(ctx context.Context, a store.Attempt, lock *store.AttemptLock) error {
	if err := r.checkPolicy(ctx, a, lock); err != nil {
		return err
	}

	// An API timeout may conceal a successful create. Only a definitive
	// rejection lets us clear creation_requested and release the reservation.
	tag, err := r.DB.Shared.Exec(ctx, sql.Query("set_capture_creation_intent"), a.ID, true)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	p, err := r.Kube.Create(ctx, a, r.Config.Crawler.RunTimeout+r.Config.Crawler.Overhead)
	if err != nil {
		if kube.CreationRejected(err) {
			if _, resetErr := r.DB.Shared.Exec(ctx, sql.Query("set_capture_creation_intent"), a.ID, false); resetErr != nil {
				return errors.Join(err, resetErr)
			}
		}
		return failBeforeStart(ctx, lock, err)
	}
	return r.recordPod(ctx, a, p)
}

func (r *Runner) recordPod(ctx context.Context, a store.Attempt, p kube.Pod) error {
	if a.PodUID == p.Metadata.UID && a.PodUID != "" {
		return nil
	}
	if p.Metadata.UID == "" {
		return fmt.Errorf("capture Pod has no UID")
	}
	tag, err := r.DB.Shared.Exec(ctx, sql.Query("set_capture_pod_uid"), a.ID, p.Metadata.UID)
	if err == nil && tag.RowsAffected() != 1 {
		return fmt.Errorf("capture Pod UID differs from the recorded UID")
	}
	return err
}

func (r *Runner) checkPolicy(ctx context.Context, a store.Attempt, lock *store.AttemptLock) error {
	l, err := link.Parse(a.Link)
	if err != nil {
		return failBeforeStart(ctx, lock, err)
	}
	reason, err := r.DB.Policy(ctx, l.Prefix(), r.Config.AllowlistOnly)
	if err != nil {
		return err
	}
	if reason != "" {
		return failBeforeStart(ctx, lock, capture.PolicyFailure(reason))
	}
	return nil
}

func failBeforeStart(ctx context.Context, lock *store.AttemptLock, cause error) error {
	_, message := capture.PublicFailure(cause)
	_, err := lock.Finish(ctx, nil, "crawler_failed", message)
	return errors.Join(cause, err)
}
