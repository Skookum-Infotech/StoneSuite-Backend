package services

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"stonesuite-backend/config"
)

// retryPolicy bounds how hard one email is retried.
type retryPolicy struct {
	// waits are the pauses before each retry; its length is the retry count.
	waits []time.Duration
	// total caps every attempt and wait together.
	total time.Duration
	// minTimeLeft is how much time the request must have left to retry at all.
	minTimeLeft time.Duration
}

// emailRetryPolicy rides out a restart of the notify service while a user
// waits. One action can send several emails inside a single 110s request
// (REQUEST_TIMEOUT), so once an earlier email has used up its time the later
// ones get one attempt each and the request can still answer.
func emailRetryPolicy() retryPolicy {
	return retryPolicy{
		waits:       []time.Duration{time.Second, 3 * time.Second, 8 * time.Second},
		total:       45 * time.Second,
		minTimeLeft: 75 * time.Second,
	}
}

// notifyError is a failed create call: the notify service answered with a
// non-2xx status, or (status 0) could not be reached.
type notifyError struct {
	status int
	err    error
}

func (e *notifyError) Error() string { return e.err.Error() }
func (e *notifyError) Unwrap() error { return e.err }

// retryable reports whether the same request may succeed if sent again.
func (e *notifyError) retryable() bool {
	return e.status == 0 || e.status == http.StatusTooManyRequests || e.status >= http.StatusInternalServerError
}

// SendNotificationWithRetry is SendNotificationWithResult that also retries when
// the notify service is briefly unavailable. Every attempt carries the same
// IdempotencyKey (the caller's, or a new one), so a retry never emails twice.
// Callers with their own retries, such as the automation engine, must use
// SendNotificationWithResult.
func SendNotificationWithRetry(ctx context.Context, req NotificationRequest) (NotificationResult, error) {
	return sendWithRetry(ctx, req, emailRetryPolicy())
}

func sendWithRetry(ctx context.Context, req NotificationRequest, p retryPolicy) (NotificationResult, error) {
	if req.IdempotencyKey == "" {
		req.IdempotencyKey = rand.Text()
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < p.minTimeLeft {
		p.waits = nil
	}
	ctx, cancel := context.WithTimeout(ctx, p.total)
	defer cancel()

	return sendParts(ctx, req, func(ctx context.Context, cfg config.Config, part NotificationRequest) (NotificationResult, error) {
		return postWithRetry(ctx, cfg, part, p.waits)
	})
}

// postWithRetry makes one create call, repeating it after each wait while the
// failure is temporary and ctx has time left.
func postWithRetry(ctx context.Context, cfg config.Config, req NotificationRequest, waits []time.Duration) (NotificationResult, error) {
	for attempt := 1; ; attempt++ {
		res, err := postNotification(ctx, cfg, req)
		if err == nil {
			return res, nil
		}
		var ne *notifyError
		if attempt > len(waits) || !errors.As(err, &ne) || !ne.retryable() || !sleepBeforeRetry(ctx, req, attempt, err, waits[attempt-1]) {
			slog.ErrorContext(ctx, "notify send failed", notifyLogAttrs(req, attempt, err)...)
			return res, fmt.Errorf("after %d attempt(s): %w", attempt, err)
		}
	}
}

// sleepBeforeRetry logs the retry and waits for it, reporting false if ctx ends first.
func sleepBeforeRetry(ctx context.Context, req NotificationRequest, attempt int, err error, wait time.Duration) bool {
	if deadline, ok := ctx.Deadline(); ctx.Err() != nil || (ok && time.Until(deadline) <= wait) {
		return false
	}
	slog.WarnContext(ctx, "notify send failed, retrying", append(notifyLogAttrs(req, attempt, err), "retry_in", wait.String())...)
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// notifyLogAttrs identifies a failed send without its recipients, links, codes
// or the notify service's response body, any of which may be sensitive.
func notifyLogAttrs(req NotificationRequest, attempt int, err error) []any {
	attrs := []any{"event_type", req.EventType, "resource", req.Resource, "tenant_id", req.TenantID, "attempt", attempt}
	var ne *notifyError
	var transport *url.Error
	switch {
	case errors.As(err, &transport):
		return append(attrs, "reason", transport.Err.Error())
	case errors.As(err, &ne):
		return append(attrs, "status", ne.status)
	default:
		return append(attrs, "reason", "request could not be built")
	}
}
