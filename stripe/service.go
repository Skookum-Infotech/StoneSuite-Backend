package stripe

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/secret"
	"stonesuite-backend/services"
)

const (
	webhookSecretPrefix = "whsec_"
	keyHintLength       = 4
)

var (
	// ErrCipherUnavailable means SECRET_ENCRYPTION_KEY is unset, so keys cannot be stored.
	ErrCipherUnavailable = errors.New("stripe: secret encryption is not configured")
	// ErrNotConnected means the tenant has no Stripe connection.
	ErrNotConnected = errors.New("stripe: not connected")
	// ErrBadKey means the value is not a Stripe secret or restricted key.
	ErrBadKey = errors.New("stripe: not a secret or restricted key")
	// ErrBadWebhookSecret means the value is not a webhook signing secret.
	ErrBadWebhookSecret = errors.New("stripe: not a webhook signing secret")
)

// Service owns each tenant's Stripe connection and payment links.
type Service struct {
	client *Client
	cipher *secret.Cipher // nil when SECRET_ENCRYPTION_KEY is unset; connecting fails closed
	now    func() time.Time
	notify func(context.Context, services.NotificationRequest) error
}

// NewService builds a Service. cipher may be nil in local dev.
func NewService(client *Client, cipher *secret.Cipher) *Service {
	return &Service{client: client, cipher: cipher, now: time.Now, notify: services.SendNotification}
}

func (s *Service) decrypt(enc string) (string, error) {
	if s.cipher == nil {
		return "", ErrCipherUnavailable
	}
	out, err := s.cipher.Decrypt(enc)
	if err != nil {
		return "", fmt.Errorf("stripe: decrypt stored secret: %w", err)
	}
	return out, nil
}

// Status is what the UI shows for a tenant's connection. It never carries a secret.
type Status struct {
	Connected   bool       `json:"connected"`
	Mode        string     `json:"mode,omitempty"`
	KeyHint     string     `json:"keyHint,omitempty"`
	State       string     `json:"state,omitempty"`
	Message     string     `json:"message,omitempty"`
	ConnectedAt *time.Time `json:"connectedAt,omitempty"`
	// Ready: links are being made.
	Ready bool `json:"ready"`
	// WebhookURL is where Stripe must post this tenant's payment events.
	WebhookURL string `json:"webhookUrl"`
	// AutoWebhook: this server can register that address in Stripe itself.
	AutoWebhook      bool       `json:"autoWebhook"`
	HasWebhookSecret bool       `json:"hasWebhookSecret"`
	WebhookError     string     `json:"webhookError,omitempty"`
	LastEventAt      *time.Time `json:"lastEventAt,omitempty"`
}

// webhookAddress is the tenant's event address, and whether Stripe can reach it (only
// public HTTPS addresses can be registered).
func (s *Service) webhookAddress(tenantID string) (address string, public bool) {
	base := strings.TrimRight(s.client.cfg.WebhookBaseURL, "/")
	address = base + WebhookPathPrefix + url.PathEscape(tenantID)
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "https" || u.Host == "" || tenantID == "" {
		return address, false
	}
	host := strings.ToLower(u.Hostname())
	if host == "localhost" || host == "127.0.0.1" || host == "::1" || strings.HasSuffix(host, ".localhost") {
		return address, false
	}
	return address, true
}

// returnPagePath is the web app's public "thank you for your payment" page.
const returnPagePath = "/payment/complete"

// returnURL is where a payer is sent after paying this invoice, or "" when the app has
// no address Stripe takes: live mode requires HTTPS.
func (s *Service) returnURL(invoiceID, mode string) string {
	base := strings.TrimRight(s.client.cfg.AppBaseURL, "/")
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || !(u.Scheme == "https" || (u.Scheme == "http" && mode == ModeTest)) {
		return ""
	}
	return base + returnPagePath + "?invoice=" + url.QueryEscape(invoiceID)
}

// Status reports the tenant's connection.
func (s *Service) Status(ctx context.Context, pool *pgxpool.Pool, tenantID string) (Status, error) {
	var st Status
	st.WebhookURL, st.AutoWebhook = s.webhookAddress(tenantID)
	conn, ok, err := loadConnection(ctx, pool)
	if err != nil || !ok {
		return st, err
	}
	st.Connected, st.Mode, st.KeyHint = true, conn.Mode, conn.KeyHint
	st.State, st.Message, st.ConnectedAt = conn.State, conn.StateMessage, &conn.ConnectedAt
	st.Ready = conn.ready()
	st.HasWebhookSecret = conn.WebhookSecretEnc != ""
	st.WebhookError, st.LastEventAt = conn.WebhookError, conn.WebhookEventAt
	return st, nil
}

// ConnectInput is what the settings form sends. A blank SecretKey keeps the stored one;
// a blank WebhookSecret has StoneSuite register the webhook itself where it can.
type ConnectInput struct {
	SecretKey     string
	WebhookSecret string
}

// webhookSetting is the stored webhook part of a connection.
type webhookSetting struct{ id, secretEnc, problem string }

// Connect checks the key with Stripe and stores it. Nothing is saved when Stripe
// refuses the key.
func (s *Service) Connect(ctx context.Context, pool *pgxpool.Pool, tenantID, userID string, in ConnectInput) error {
	if s.cipher == nil {
		return ErrCipherUnavailable
	}
	old, existed, err := loadConnection(ctx, pool)
	if err != nil {
		return err
	}
	key := strings.TrimSpace(in.SecretKey)
	newKey := key != ""
	if !newKey && existed {
		if key, err = s.decrypt(old.KeyEnc); err != nil {
			return err
		}
	}
	mode := KeyMode(key)
	if mode == "" {
		return ErrBadKey
	}
	signing := strings.TrimSpace(in.WebhookSecret)
	if signing != "" && !strings.HasPrefix(signing, webhookSecretPrefix) {
		return ErrBadWebhookSecret
	}
	if err := s.client.checkKey(ctx, key); err != nil {
		return err
	}
	sameMode := existed && old.Mode == mode
	hook, err := s.chooseWebhook(ctx, key, tenantID, signing, newKey, old, sameMode)
	if err != nil {
		return err
	}
	if existed {
		if err := s.dropForeignLinks(ctx, pool, key, sameMode, newKey); err != nil {
			return err
		}
	}
	keyEnc, err := s.cipher.Encrypt(key)
	if err != nil {
		return fmt.Errorf("stripe: encrypt key: %w", err)
	}
	var by any
	if userID != "" {
		by = userID
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO stripe_connection (id, tenant_id, secret_key_enc, key_hint, mode, state, state_message,
			webhook_id, webhook_secret_enc, webhook_error, connected_by)
		VALUES (1, $1, $2, $3, $4, $5, '', $6, $7, $8, $9)
		ON CONFLICT (id) DO UPDATE SET tenant_id = EXCLUDED.tenant_id, secret_key_enc = EXCLUDED.secret_key_enc,
			key_hint = EXCLUDED.key_hint, mode = EXCLUDED.mode, state = EXCLUDED.state, state_message = '',
			webhook_id = EXCLUDED.webhook_id, webhook_secret_enc = EXCLUDED.webhook_secret_enc,
			webhook_error = EXCLUDED.webhook_error, connected_by = EXCLUDED.connected_by, updated_at = NOW()`,
		tenantID, keyEnc, key[len(key)-keyHintLength:], mode, StateActive, hook.id, hook.secretEnc, hook.problem, by)
	if err != nil {
		return fmt.Errorf("stripe: save connection: %w", err)
	}
	return nil
}

// chooseWebhook settles which signing secret the connection will hold: the pasted one,
// one from an endpoint registered now, or the one already stored.
func (s *Service) chooseWebhook(ctx context.Context, key, tenantID, signing string, newKey bool,
	old connection, sameMode bool) (webhookSetting, error) {
	var kept webhookSetting
	if sameMode {
		kept = webhookSetting{id: old.WebhookID, secretEnc: old.WebhookSecretEnc, problem: old.WebhookError}
	}
	if signing != "" {
		if kept.id != "" {
			if err := s.client.deleteWebhook(ctx, key, kept.id); err != nil {
				slog.WarnContext(ctx, "stripe: registered webhook not removed", "err", err)
			}
		}
		enc, err := s.cipher.Encrypt(signing)
		if err != nil {
			return webhookSetting{}, fmt.Errorf("stripe: encrypt signing secret: %w", err)
		}
		return webhookSetting{secretEnc: enc}, nil
	}
	address, public := s.webhookAddress(tenantID)
	if !public || (!newKey && kept.secretEnc != "") {
		return kept, nil
	}
	made, err := s.registerWebhook(ctx, key, address)
	if err != nil {
		// The key still works; the page says what is missing.
		slog.WarnContext(ctx, "stripe: webhook not registered", "err", err)
		var apiErr *APIError
		if errors.As(err, &apiErr) {
			kept.problem = "Stripe would not register the webhook: " + apiErr.Message
		} else {
			kept.problem = "StoneSuite could not reach Stripe to register the webhook."
		}
		return kept, nil
	}
	enc, err := s.cipher.Encrypt(made.Secret)
	if err != nil {
		return webhookSetting{}, fmt.Errorf("stripe: encrypt signing secret: %w", err)
	}
	return webhookSetting{id: made.ID, secretEnc: enc}, nil
}

// registerWebhook replaces any endpoint at this address, so events arrive once and the
// signing secret (shown only at creation) is known.
func (s *Service) registerWebhook(ctx context.Context, key, address string) (remoteWebhook, error) {
	existing, err := s.client.listWebhooks(ctx, key)
	if err != nil {
		return remoteWebhook{}, err
	}
	for _, w := range existing {
		if w.URL == address {
			if err := s.client.deleteWebhook(ctx, key, w.ID); err != nil {
				return remoteWebhook{}, err
			}
		}
	}
	return s.client.createWebhook(ctx, key, address)
}

// dropForeignLinks forgets links the new key cannot manage: another mode, or another
// Stripe account altogether.
func (s *Service) dropForeignLinks(ctx context.Context, pool *pgxpool.Pool, key string, sameMode, newKey bool) error {
	if !sameMode {
		return markAllLinksInactive(ctx, pool)
	}
	if !newKey {
		return nil
	}
	links, err := activeLinks(ctx, pool)
	if err != nil || len(links) == 0 {
		return err
	}
	if err := s.client.getLink(ctx, key, links[0].LinkID); isNotFound(err) {
		return markAllLinksInactive(ctx, pool)
	}
	return nil
}

// Check asks Stripe whether the stored key still works and records the answer.
func (s *Service) Check(ctx context.Context, pool *pgxpool.Pool) error {
	conn, ok, err := loadConnection(ctx, pool)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotConnected
	}
	key, err := s.decrypt(conn.KeyEnc)
	if err != nil {
		return err
	}
	if err := s.client.checkKey(ctx, key); err != nil {
		return s.noteFailure(ctx, pool, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE stripe_connection SET state = $1, state_message = '', updated_at = NOW()
		WHERE id = 1`, StateActive); err != nil {
		return fmt.Errorf("stripe: save connection state: %w", err)
	}
	return nil
}

// Disconnect switches off the links and webhook at Stripe, then forgets the keys. What
// Stripe cannot be told (a dead key) is logged and the connection removed anyway.
func (s *Service) Disconnect(ctx context.Context, pool *pgxpool.Pool) error {
	conn, ok, err := loadConnection(ctx, pool)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotConnected
	}
	if key, err := s.decrypt(conn.KeyEnc); err != nil {
		slog.WarnContext(ctx, "stripe: disconnecting without reaching Stripe", "err", err)
	} else {
		links, err := activeLinks(ctx, pool)
		if err != nil {
			return err
		}
		for _, l := range links {
			if err := s.client.deactivateLink(ctx, key, l.LinkID); err != nil {
				slog.WarnContext(ctx, "stripe: link left active at disconnect", "link", l.LinkID, "err", err)
				if errors.Is(err, ErrAuth) {
					break
				}
			}
		}
		if conn.WebhookID != "" {
			if err := s.client.deleteWebhook(ctx, key, conn.WebhookID); err != nil {
				slog.WarnContext(ctx, "stripe: webhook left registered at disconnect", "err", err)
			}
		}
	}
	if err := markAllLinksInactive(ctx, pool); err != nil {
		return err
	}
	if _, err := pool.Exec(ctx, `DELETE FROM stripe_connection WHERE id = 1`); err != nil {
		return fmt.Errorf("stripe: remove connection: %w", err)
	}
	return nil
}

// withEmail pre-fills the customer's email on Stripe's payment page.
func withEmail(link, email string) string {
	u, err := url.Parse(link)
	if err != nil || !strings.Contains(email, "@") {
		return link
	}
	q := u.Query()
	q.Set("prefilled_email", email)
	u.RawQuery = q.Encode()
	return u.String()
}
