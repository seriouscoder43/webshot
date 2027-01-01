package remote

import (
	"context"
	"errors"
	"fmt"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/seriouscoder43/webshot/internal/capture"
	"github.com/seriouscoder43/webshot/internal/kube"
	"github.com/seriouscoder43/webshot/internal/link"
	"github.com/seriouscoder43/webshot/internal/store"
	"github.com/seriouscoder43/webshot/internal/store/sharedstate"
	corev1 "k8s.io/api/core/v1"
)

// Reconcile schedules pending jobs and checks Pods still awaiting results.
// It returns running jobs whose Pods stopped or disappeared.
// Neither waiting for a Pod nor running Chromium holds a session lock.
func (r *Runner) Reconcile(ctx context.Context, reservations []store.Reservation) ([]uuid.UUID, error) {
	if len(reservations) == 0 {
		return nil, nil
	}

	pods, err := r.Kube.Pods(ctx)
	if err != nil {
		return nil, err
	}

	var ready []uuid.UUID
	var failures []error
	for _, a := range reservations {
		if ctx.Err() != nil {
			return ready, errors.Join(append(failures, ctx.Err())...)
		}
		p, found := pods[kube.Name(a.AttemptID)]
		if a.Status == "running" {
			if !found || string(p.UID) != a.PodUID || podStopped(p) {
				ready = append(ready, a.JobID)
				continue
			}
			if p.Status.Phase != corev1.PodPending {
				continue
			}
		} else if found && !a.Replacing && a.PodUID == string(p.UID) && a.PodUID != "" &&
			!podStarted(p) && !podStopped(p) && r.Kube.Matches(p, r.Config.Crawler.JobTimeout()) {
			continue
		}

		if err := r.advance(ctx, a); err != nil {
			failures = append(failures, fmt.Errorf("schedule capture %s: %w", a.JobID, err))
		}
	}

	return ready, errors.Join(failures...)
}

func podStarted(p *corev1.Pod) bool {
	return p.Spec.NodeName != "" && p.Status.StartTime != nil
}

func podStopped(p *corev1.Pod) bool {
	return p.DeletionTimestamp != nil || p.Status.Phase == corev1.PodFailed || p.Status.Phase == corev1.PodSucceeded
}

// advance handles one scheduling step. Another webshotd replica can resume
// from the saved Pod UID, creation_requested flag and attempt deadline.
func (r *Runner) advance(ctx context.Context, reservation store.Reservation) error {
	lock, err := r.DB.LockAttempt(ctx, reservation.JobID)
	if err != nil || lock == nil {
		return err
	}
	defer lock.Unlock()

	a, err := r.DB.Attempt(ctx, reservation.JobID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // Another replica retired the attempt after the list.
	}
	if err != nil || !a.Reserved || a.AttemptID != reservation.AttemptID {
		return err
	}
	if a.Status != "pending" && a.Status != "running" {
		return nil
	}
	if a.Replacing {
		return r.retire(ctx, lock, a)
	}
	if a.Revoked || !time.Now().Before(a.JobDeadline) ||
		(!a.Deadline.IsZero() && !time.Now().Before(a.Deadline)) {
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
	if p.UID == "" || (a.PodUID != "" && a.PodUID != string(p.UID)) {
		return failBeforeStart(ctx, lock, fmt.Errorf("capture Pod UID differs from the recorded UID"))
	}
	if err = r.recordPod(ctx, a, p); err != nil {
		return err
	}
	a.PodUID = string(p.UID)
	if podStopped(p) {
		if a.Deadline.IsZero() {
			return failBeforeStart(ctx, lock, kube.CaptureFailure(p))
		}
		return nil
	}
	lifetime := r.Config.Crawler.JobTimeout()
	if a.Deadline.IsZero() && !r.Kube.Matches(p, lifetime) {
		// Replace only the attempt so the job keeps its queue position and
		// original deadline. Even a Pod assigned between LIST and GET cannot
		// run captured until StartAttempt commits and we issue the Secret.
		requested, err := lock.RequestReplacement(ctx, a)
		if err != nil || !requested {
			return err
		}
		a.Revoked = true
		return r.retire(ctx, lock, a)
	}
	if !podStarted(p) {
		return nil
	}

	if a.Deadline.IsZero() {
		if err = r.checkPolicy(ctx, a, lock); err != nil {
			return err
		}
		podDeadline := p.Status.StartTime.Add(lifetime)
		if !time.Now().Before(podDeadline) {
			return failBeforeStart(ctx, lock, context.DeadlineExceeded)
		}
		// Record the deadline before creating the Secret. Without the Secret
		// Kubernetes cannot start the container.
		a.Deadline, err = r.DB.StartAttempt(ctx, a, podDeadline)
		if err != nil || a.Deadline.IsZero() {
			return err
		}
	}
	ctx, cancel := context.WithDeadline(ctx, a.Deadline)
	defer cancel()
	return r.Kube.Grant(ctx, a)
}

func (r *Runner) retire(ctx context.Context, lock *store.AttemptLock, a store.Attempt) error {
	stopped, err := r.cleanup(ctx, a)
	if err != nil || !stopped {
		return err
	}
	return lock.Retire(ctx, a)
}

func (r *Runner) createPod(ctx context.Context, a store.Attempt, lock *store.AttemptLock) error {
	if err := r.checkPolicy(ctx, a, lock); err != nil {
		return err
	}

	// An API timeout may conceal a successful create. Only a definitive
	// rejection lets us clear creation_requested and release the reservation.
	q := sharedstate.New(r.DB.Shared)
	intent := sharedstate.SetCaptureCreationIntentParams{AttemptID: a.AttemptID, CreationRequested: true}
	n, err := q.SetCaptureCreationIntent(ctx, intent)
	if err != nil || n == 0 {
		return err
	}
	p, err := r.Kube.Create(ctx, a, r.Config.Crawler.JobTimeout())
	if err != nil {
		if kube.CreationRejected(err) {
			intent.CreationRequested = false
			if _, resetErr := q.SetCaptureCreationIntent(ctx, intent); resetErr != nil {
				return errors.Join(err, resetErr)
			}
		}
		return failBeforeStart(ctx, lock, err)
	}
	return r.recordPod(ctx, a, p)
}

func (r *Runner) recordPod(ctx context.Context, a store.Attempt, p *corev1.Pod) error {
	if a.PodUID == string(p.UID) && a.PodUID != "" {
		return nil
	}
	if p.UID == "" {
		return fmt.Errorf("capture Pod has no UID")
	}
	n, err := sharedstate.New(r.DB.Shared).SetCapturePodUID(ctx, sharedstate.SetCapturePodUIDParams{
		AttemptID: a.AttemptID,
		PodUID:    string(p.UID),
	})
	if err == nil && n != 1 {
		return fmt.Errorf("capture Pod UID differs from the recorded UID")
	}
	return err
}

func (r *Runner) checkPolicy(ctx context.Context, a store.Attempt, lock *store.AttemptLock) error {
	l, err := link.Parse(a.Link)
	if err != nil {
		return failBeforeStart(ctx, lock, err)
	}
	reason, err := r.DB.Policy(ctx, l, r.Config.AllowlistOnly)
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
