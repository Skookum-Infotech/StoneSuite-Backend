package ramp

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// SignatureHeader carries Ramp's HMAC-SHA256 of the raw body, keyed with the
	// subscription's secret.
	SignatureHeader = "X-Ramp-Signature"
	// MaxWebhookBodyBytes caps one event; Ramp sends one small JSON object per request.
	MaxWebhookBodyBytes = 64 << 10
	// verificationEvent is the challenge Ramp sends to a new subscription.
	verificationEvent = "webhooks.verification"
	// eventRetention is how long handled events are kept (they make posting idempotent).
	eventRetention = 14 * 24 * time.Hour
	maxEventType   = 100
)

// ErrBadSignature means an event was not signed with this tenant's webhook secret.
var ErrBadSignature = errors.New("ramp: invalid webhook signature")

// WebhookEvent is what one request from Ramp says. Events carry only ids: what
// changed is read from Ramp afterwards, since events may arrive out of order.
type WebhookEvent struct {
	ID         string `json:"id"`
	Type       string `json:"type"`
	BusinessID string `json:"business_id"`
	Challenge  string `json:"challenge"`
	Object     struct {
		ID string `json:"id"`
	} `json:"object"`
}

// IsVerification reports whether this is the challenge for a new subscription.
func (e WebhookEvent) IsVerification() bool { return e.Type == verificationEvent }

// ParseWebhook reads one request body.
func ParseWebhook(body []byte) (WebhookEvent, error) {
	var e WebhookEvent
	if err := json.Unmarshal(body, &e); err != nil {
		return e, fmt.Errorf("ramp: decode webhook: %w", err)
	}
	if e.Type == "" {
		return e, errors.New("ramp: webhook has no type")
	}
	return e, nil
}

// signatureMatches checks Ramp's HMAC-SHA256 of the raw body. Ramp's guide does not
// say how the digest is written; its example is hex, so hex is expected and base64
// (with or without a "sha256=" prefix) is accepted too.
func signatureMatches(secret string, body []byte, signature string) bool {
	signature = strings.TrimSpace(signature)
	if secret == "" || signature == "" {
		return false
	}
	signature = strings.TrimPrefix(signature, "sha256=")
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	want := mac.Sum(nil)
	if got, err := hex.DecodeString(signature); err == nil && hmac.Equal(got, want) {
		return true
	}
	if got, err := base64.StdEncoding.DecodeString(signature); err == nil && hmac.Equal(got, want) {
		return true
	}
	return false
}

// VerifyWebhook checks an event against the tenant's stored webhook secret.
func (s *Service) VerifyWebhook(ctx context.Context, pool *pgxpool.Pool, body []byte, signature string) error {
	if s.cipher == nil {
		return ErrCipherUnavailable
	}
	var secretEnc string
	err := pool.QueryRow(ctx, `SELECT webhook_secret_enc FROM ramp_connection WHERE id = 1`).Scan(&secretEnc)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && secretEnc == "") {
		return ErrBadSignature
	}
	if err != nil {
		return fmt.Errorf("ramp: load webhook secret: %w", err)
	}
	secret, err := s.cipher.Decrypt(secretEnc)
	if err != nil {
		return fmt.Errorf("ramp: decrypt webhook secret: %w", err)
	}
	if !signatureMatches(secret, body, signature) {
		return ErrBadSignature
	}
	return nil
}

// QueueWebhookEvent records a verified event and reports whether it is new. A retry
// of one already recorded, or an event for another Ramp business, is not.
func (s *Service) QueueWebhookEvent(ctx context.Context, pool *pgxpool.Pool, e WebhookEvent) (bool, error) {
	if e.ID == "" {
		return false, nil
	}
	tag, err := pool.Exec(ctx, `
		INSERT INTO ramp_webhook_event (event_id, event_type, object_id, received_at)
		SELECT $1, $2, $3, $4
		WHERE EXISTS (SELECT 1 FROM ramp_connection WHERE id = 1 AND ($5 = '' OR business_id = $5))
		ON CONFLICT (event_id) DO NOTHING`,
		e.ID, clip(e.Type, maxEventType), e.Object.ID, s.now(), e.BusinessID)
	if err != nil {
		return false, fmt.Errorf("ramp: queue webhook event: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return false, nil
	}
	if _, err := pool.Exec(ctx, `UPDATE ramp_connection SET webhook_event_at = $1 WHERE id = 1`, s.now()); err != nil {
		return true, fmt.Errorf("ramp: note webhook event: %w", err)
	}
	return true, nil
}

func pendingEvents(ctx context.Context, pool *pgxpool.Pool) (bool, error) {
	var waiting bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM ramp_webhook_event WHERE processed_at IS NULL)`).
		Scan(&waiting); err != nil {
		return false, fmt.Errorf("ramp: look for webhook events: %w", err)
	}
	return waiting, nil
}

// closeEvents marks the events received up to a pull's start as handled; a later one
// waits for the next pull, since the change it reports may have been missed.
func closeEvents(ctx context.Context, pool *pgxpool.Pool, upTo, now time.Time) error {
	if _, err := pool.Exec(ctx, `UPDATE ramp_webhook_event SET processed_at = $2
		WHERE processed_at IS NULL AND received_at <= $1`, upTo, now); err != nil {
		return fmt.Errorf("ramp: close webhook events: %w", err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM ramp_webhook_event WHERE processed_at < $1`, now.Add(-eventRetention)); err != nil {
		return fmt.Errorf("ramp: purge webhook events: %w", err)
	}
	return nil
}

// DrainWebhookEvents brings in what Ramp's queued events are about: a run of the same
// pull Sync now does (new Ramp bills, then the open linked ones), once for however many
// events are waiting. With automatic sync off the events stay queued for Sync now. A
// sync already running is waited for; it may well have read the change already.
func (s *Service) DrainWebhookEvents(ctx context.Context, pool *pgxpool.Pool) (SyncResult, error) {
	var res SyncResult
	on, err := autoSyncOn(ctx, pool)
	if err != nil || !on {
		return res, err
	}
	err = retryWhileBusy(ctx, func() error {
		waiting, err := pendingEvents(ctx, pool)
		if err != nil || !waiting {
			return err
		}
		release, err := lockSync(ctx, pool)
		if err != nil {
			return err
		}
		defer release()
		a, conn, err := s.prepare(ctx, pool)
		if err != nil {
			return err
		}
		started := s.now()
		if err := a.pullChanges(ctx, conn, &res); err != nil {
			return err
		}
		// The look also counts for whoever opens vendor bills next.
		if _, err := pool.Exec(ctx, `UPDATE ramp_connection SET looked_at = $1 WHERE id = 1`, started); err != nil {
			return fmt.Errorf("ramp: note look: %w", err)
		}
		return closeEvents(ctx, pool, started, s.now())
	})
	switch {
	case errors.Is(err, ErrSyncInProgress), errors.Is(err, ErrNotConnected):
		return res, nil
	case errors.Is(err, ErrReauthRequired):
		return res, nil // the Ramp page asks for a reconnect; events wait for it
	}
	return res, err
}
