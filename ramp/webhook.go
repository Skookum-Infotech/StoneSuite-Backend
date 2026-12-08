package ramp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// WebhookPathPrefix is where Ramp posts a tenant's events; the tenant's id follows it.
// main.go spells the route out (cmd/gen-apidocs reads it), so keep the two in step.
const WebhookPathPrefix = "/api/webhooks/ramp/"

// webhookEvents are the bill events that change something StoneSuite follows. Each
// needs bills:read, which the connection already has. payments.updated would need
// payments:read; bills.paid already says when a payment completes.
var webhookEvents = []string{
	"bills.created", "bills.updated", "bills.approved", "bills.rejected", "bills.paid", "bills.archived",
}

// Webhook states shown on the Ramp page.
const (
	WebhookOff         = "off"         // not set up (yet)
	WebhookUnavailable = "unavailable" // this server has no public HTTPS address
	WebhookPending     = "pending"     // Ramp has it, waiting for the verification challenge
	WebhookActive      = "active"      // Ramp sends events
	WebhookFailed      = "failed"      // setting it up failed; webhookError says why
)

// subscription is one of Ramp's webhook subscriptions.
type subscription struct {
	ID          string   `json:"id"`
	EndpointURL string   `json:"endpoint_url"`
	EventTypes  []string `json:"event_types"`
	Status      string   `json:"status"` // active | inactive | pending_verification
	Secret      string   `json:"secret"` // only in the answer to a create
}

type subscriptionCreate struct {
	EndpointURL string   `json:"endpoint_url"`
	EventTypes  []string `json:"event_types"`
}

// WebhookStatus is the webhook part of Status.
type WebhookStatus struct {
	State       string     `json:"state"`
	Message     string     `json:"message,omitempty"`
	LastEventAt *time.Time `json:"lastEventAt,omitempty"`
}

// webhookURL is the address Ramp posts this tenant's events to, or "" when this server
// cannot be reached from the internet (Ramp only calls public HTTPS addresses).
func (s *Service) webhookURL(tenantID string) string {
	base := strings.TrimRight(s.client.cfg.WebhookBaseURL, "/")
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "https" || u.Host == "" || tenantID == "" {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if host == "localhost" || host == "127.0.0.1" || host == "::1" || strings.HasSuffix(host, ".localhost") {
		return ""
	}
	return base + WebhookPathPrefix + url.PathEscape(tenantID)
}

func (a *api) subscriptions(ctx context.Context) ([]subscription, error) {
	var out []subscription
	// The listing is a plain array in Ramp's spec; accept a {data: [...]} page too.
	var raw any
	if err := a.call(ctx, http.MethodGet, "/webhooks", nil, nil, &raw); err != nil {
		return nil, err
	}
	switch v := raw.(type) {
	case []any:
		out = decodeSubscriptions(v)
	case map[string]any:
		if data, ok := v["data"].([]any); ok {
			out = decodeSubscriptions(data)
		}
	}
	return out, nil
}

func decodeSubscriptions(items []any) []subscription {
	out := make([]subscription, 0, len(items))
	for _, it := range items {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		sub := subscription{}
		sub.ID, _ = m["id"].(string)
		sub.EndpointURL, _ = m["endpoint_url"].(string)
		sub.Status, _ = m["status"].(string)
		out = append(out, sub)
	}
	return out
}

func (a *api) createSubscription(ctx context.Context, endpoint string) (subscription, error) {
	var out subscription
	err := a.call(ctx, http.MethodPost, "/webhooks", nil,
		subscriptionCreate{EndpointURL: endpoint, EventTypes: webhookEvents}, &out)
	if err == nil && (out.ID == "" || out.Secret == "") {
		err = errors.New("ramp: webhook subscription created without an id or secret")
	}
	return out, err
}

func (a *api) deleteSubscription(ctx context.Context, id string) error {
	err := a.call(ctx, http.MethodDelete, "/webhooks/"+url.PathEscape(id), nil, nil, nil)
	if notFound(err) {
		return nil
	}
	return err
}

func (a *api) verifySubscription(ctx context.Context, id, challenge string) error {
	return a.call(ctx, http.MethodPost, "/webhooks/"+url.PathEscape(id)+"/verify", nil,
		map[string]string{"challenge": challenge}, nil)
}

// SetUpWebhook makes Ramp post this tenant's bill events to StoneSuite, replacing any
// subscription StoneSuite made before (for this address, or the one it remembers).
// Ramp then sends a challenge, which HandleVerification answers. Without a public
// HTTPS address nothing is set up and the state says so; changes still arrive through
// Sync now and opening vendor bills.
func (s *Service) SetUpWebhook(ctx context.Context, pool *pgxpool.Pool, tenantID string) (WebhookStatus, error) {
	endpoint := s.webhookURL(tenantID)
	if endpoint == "" {
		if err := s.saveWebhook(ctx, pool, "", "", WebhookUnavailable, ""); err != nil {
			return WebhookStatus{}, err
		}
		return s.webhookStatus(ctx, pool)
	}
	a, _, err := s.prepare(ctx, pool)
	if err != nil {
		return WebhookStatus{}, err
	}
	if err := a.dropOldSubscriptions(ctx, pool, endpoint); err != nil {
		return WebhookStatus{}, err
	}
	// Ramp may post the challenge before it answers the create: forget the old
	// subscription and any old challenge first, so the one waiting afterwards is the
	// new subscription's, and is not sent for the old id meanwhile.
	if _, err := pool.Exec(ctx, `UPDATE ramp_connection SET webhook_challenge = '', webhook_id = '',
		webhook_secret_enc = '', webhook_state = $1, webhook_error = '' WHERE id = 1`, WebhookPending); err != nil {
		return WebhookStatus{}, fmt.Errorf("ramp: clear webhook: %w", err)
	}
	sub, err := a.createSubscription(ctx, endpoint)
	if err != nil {
		if serr := s.saveWebhook(ctx, pool, "", "", WebhookFailed, "Ramp refused the webhook: "+plain(err)); serr != nil {
			slog.WarnContext(ctx, "ramp webhook failure not saved", "err", serr)
		}
		return WebhookStatus{}, err
	}
	secretEnc, err := s.cipher.Encrypt(sub.Secret)
	if err != nil {
		return WebhookStatus{}, fmt.Errorf("ramp: encrypt webhook secret: %w", err)
	}
	state := WebhookPending
	if sub.Status == "active" {
		state = WebhookActive
	}
	if err := s.saveWebhook(ctx, pool, sub.ID, secretEnc, state, ""); err != nil {
		return WebhookStatus{}, err
	}
	// A challenge that came in while the create was still being answered.
	if err := s.verifyWaiting(ctx, pool); err != nil {
		slog.WarnContext(ctx, "ramp webhook verification deferred", "err", err)
	}
	return s.webhookStatus(ctx, pool)
}

// dropOldSubscriptions deletes the subscription StoneSuite remembers and any other one
// pointing at this tenant's address, so events are never delivered twice.
func (a *api) dropOldSubscriptions(ctx context.Context, pool *pgxpool.Pool, endpoint string) error {
	var known string
	err := pool.QueryRow(ctx, `SELECT webhook_id FROM ramp_connection WHERE id = 1`).Scan(&known)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("ramp: read webhook: %w", err)
	}
	subs, err := a.subscriptions(ctx)
	if err != nil {
		return err
	}
	for _, sub := range subs {
		if sub.ID == known || sub.EndpointURL == endpoint {
			if err := a.deleteSubscription(ctx, sub.ID); err != nil {
				return err
			}
			if sub.ID == known {
				known = ""
			}
		}
	}
	// Remembered but not listed (another business, say): try anyway, quietly.
	if known != "" {
		if err := a.deleteSubscription(ctx, known); err != nil {
			slog.WarnContext(ctx, "ramp: old webhook not deleted", "err", err)
		}
	}
	return nil
}

// removeWebhook deletes the subscription at Ramp before a disconnect. Best effort:
// a subscription left behind only posts events that are then ignored.
func (s *Service) removeWebhook(ctx context.Context, pool *pgxpool.Pool) {
	var id string
	if err := pool.QueryRow(ctx, `SELECT webhook_id FROM ramp_connection WHERE id = 1`).Scan(&id); err != nil || id == "" {
		return
	}
	a := &api{s: s, pool: pool}
	if err := a.deleteSubscription(ctx, id); err != nil {
		slog.WarnContext(ctx, "ramp webhook not deleted at disconnect", "err", err)
	}
}

func (s *Service) saveWebhook(ctx context.Context, pool *pgxpool.Pool, id, secretEnc, state, message string) error {
	tag, err := pool.Exec(ctx, `UPDATE ramp_connection SET webhook_id = $1, webhook_secret_enc = $2,
		webhook_state = $3, webhook_error = $4, updated_at = $5 WHERE id = 1`, id, secretEnc, state, message, s.now())
	if err != nil {
		return fmt.Errorf("ramp: save webhook: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotConnected
	}
	return nil
}

// HandleVerification takes Ramp's challenge for a new subscription. It is kept until
// the subscription's id is known (Ramp may send it before answering the create), then
// handed back to Ramp, which activates the subscription. The request is not signed, so
// it is ignored once the webhook is active: a stray one must not mark it failed.
func (s *Service) HandleVerification(ctx context.Context, pool *pgxpool.Pool, challenge string) error {
	tag, err := pool.Exec(ctx, `UPDATE ramp_connection SET webhook_challenge = $1
		WHERE id = 1 AND webhook_state <> $2`, challenge, WebhookActive)
	if err != nil {
		return fmt.Errorf("ramp: save webhook challenge: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return nil // not connected, or already verified
	}
	return s.verifyWaiting(ctx, pool)
}

// verifyWaiting hands a waiting challenge to Ramp once the subscription id is known.
// Taking the challenge out first means two callers never both send it.
func (s *Service) verifyWaiting(ctx context.Context, pool *pgxpool.Pool) error {
	id, challenge, err := takeChallenge(ctx, pool)
	if err != nil || challenge == "" {
		return err
	}
	a := &api{s: s, pool: pool}
	if err := a.verifySubscription(ctx, id, challenge); err != nil {
		if serr := s.saveWebhookState(ctx, pool, id, WebhookFailed, "Ramp did not accept the verification: "+plain(err)); serr != nil {
			slog.WarnContext(ctx, "ramp webhook failure not saved", "err", serr)
		}
		return err
	}
	return s.saveWebhookState(ctx, pool, id, WebhookActive, "")
}

// takeChallenge removes and returns the waiting challenge with its subscription id,
// or "" when there is none or the id is not known yet (the challenge then stays).
func takeChallenge(ctx context.Context, pool *pgxpool.Pool) (id, challenge string, err error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return "", "", fmt.Errorf("ramp: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	err = tx.QueryRow(ctx, `SELECT webhook_id, webhook_challenge FROM ramp_connection WHERE id = 1 FOR UPDATE`).
		Scan(&id, &challenge)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		return "", "", fmt.Errorf("ramp: read webhook challenge: %w", err)
	}
	if id == "" || challenge == "" {
		return "", "", nil
	}
	if _, err := tx.Exec(ctx, `UPDATE ramp_connection SET webhook_challenge = '' WHERE id = 1`); err != nil {
		return "", "", fmt.Errorf("ramp: take webhook challenge: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return "", "", fmt.Errorf("ramp: commit webhook challenge: %w", err)
	}
	return id, challenge, nil
}

// saveWebhookState changes the state of subscription id, if it is still the current one.
func (s *Service) saveWebhookState(ctx context.Context, pool *pgxpool.Pool, id, state, message string) error {
	if _, err := pool.Exec(ctx, `UPDATE ramp_connection SET webhook_state = $2, webhook_error = $3
		WHERE id = 1 AND webhook_id = $1`, id, state, message); err != nil {
		return fmt.Errorf("ramp: save webhook state: %w", err)
	}
	return nil
}

// webhookStatus reads the webhook part of the status. Not connected reads as off.
func (s *Service) webhookStatus(ctx context.Context, pool *pgxpool.Pool) (WebhookStatus, error) {
	st := WebhookStatus{State: WebhookOff}
	var state, message string
	var last *time.Time
	err := pool.QueryRow(ctx, `SELECT webhook_state, webhook_error, webhook_event_at FROM ramp_connection WHERE id = 1`).
		Scan(&state, &message, &last)
	if errors.Is(err, pgx.ErrNoRows) {
		return st, nil
	}
	if err != nil {
		return st, fmt.Errorf("ramp: load webhook: %w", err)
	}
	if state != "" {
		st.State = state
	}
	st.Message, st.LastEventAt = message, last
	return st, nil
}
