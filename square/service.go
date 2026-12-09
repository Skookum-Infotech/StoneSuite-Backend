package square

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

const tokenHintLength = 4

var (
	// ErrCipherUnavailable means SECRET_ENCRYPTION_KEY is unset, so tokens cannot be stored.
	ErrCipherUnavailable = errors.New("square: secret encryption is not configured")
	// ErrNotConnected means the tenant has no Square connection.
	ErrNotConnected = errors.New("square: not connected")
	// ErrBadToken means no access token was given (and none is stored).
	ErrBadToken = errors.New("square: an access token is required")
	// ErrBadEnvironment means the environment is neither sandbox nor production.
	ErrBadEnvironment = errors.New("square: unknown environment")
	// ErrNoLocation means the Square account has no active location.
	ErrNoLocation = errors.New("square: the account has no active location")
	// ErrBadLocation means the chosen location is not one of the account's active locations.
	ErrBadLocation = errors.New("square: not an active location of this account")
)

// Service owns each tenant's Square connection and payment links.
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
		return "", fmt.Errorf("square: decrypt stored secret: %w", err)
	}
	return out, nil
}

// Status is what the UI shows for a tenant's connection. It never carries a secret.
type Status struct {
	Connected        bool       `json:"connected"`
	Environment      string     `json:"environment,omitempty"`
	TokenHint        string     `json:"tokenHint,omitempty"`
	State            string     `json:"state,omitempty"`
	Message          string     `json:"message,omitempty"`
	ConnectedAt      *time.Time `json:"connectedAt,omitempty"`
	LocationID       string     `json:"locationId,omitempty"`
	LocationName     string     `json:"locationName,omitempty"`
	LocationCurrency string     `json:"locationCurrency,omitempty"`
	// Ready: links are being made.
	Ready bool `json:"ready"`
	// WebhookURL is where Square must post this tenant's payment events.
	WebhookURL string `json:"webhookUrl"`
	// AutoWebhook: this server can register that address in Square itself.
	AutoWebhook   bool       `json:"autoWebhook"`
	HasWebhookKey bool       `json:"hasWebhookKey"`
	WebhookError  string     `json:"webhookError,omitempty"`
	LastEventAt   *time.Time `json:"lastEventAt,omitempty"`
}

// webhookAddress is the tenant's event address, and whether Square can reach it (only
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
// no address Square takes: production requires HTTPS.
func (s *Service) returnURL(invoiceID, env string) string {
	base := strings.TrimRight(s.client.cfg.AppBaseURL, "/")
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || (u.Scheme != "https" && (u.Scheme != "http" || env != EnvSandbox)) {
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
	st.Connected, st.Environment, st.TokenHint = true, conn.Environment, conn.TokenHint
	st.State, st.Message, st.ConnectedAt = conn.State, conn.StateMessage, &conn.ConnectedAt
	st.LocationID, st.LocationName, st.LocationCurrency = conn.LocationID, conn.LocationName, conn.LocationCurrency
	st.Ready = conn.ready()
	st.HasWebhookKey = conn.WebhookKeyEnc != ""
	st.WebhookError, st.LastEventAt = conn.WebhookError, conn.WebhookEventAt
	return st, nil
}

// ConnectInput is what the settings form sends. A blank AccessToken keeps the stored
// one; a blank LocationID keeps the stored one or takes the account's only location; a
// blank WebhookKey has StoneSuite register the webhook itself where it can.
type ConnectInput struct {
	AccessToken string
	Environment string
	LocationID  string
	WebhookKey  string
}

// webhookSetting is the stored webhook part of a connection.
type webhookSetting struct{ id, keyEnc, problem string }

// Connect checks the token with Square and stores it. Nothing is saved when Square
// refuses the token. With several locations and none chosen the connection is saved
// without one and links wait until SetLocation.
func (s *Service) Connect(ctx context.Context, pool *pgxpool.Pool, tenantID, userID string, in ConnectInput) error {
	if s.cipher == nil {
		return ErrCipherUnavailable
	}
	old, existed, err := loadConnection(ctx, pool)
	if err != nil {
		return err
	}
	token := strings.TrimSpace(in.AccessToken)
	newToken := token != ""
	if !newToken {
		if !existed {
			return ErrBadToken
		}
		if token, err = s.decrypt(old.TokenEnc); err != nil {
			return err
		}
	}
	env := strings.TrimSpace(in.Environment)
	if env == "" && existed {
		env = old.Environment
	}
	if env != EnvSandbox && env != EnvProduction {
		return ErrBadEnvironment
	}
	locations, err := s.client.listLocations(ctx, env, token)
	if err != nil {
		return err
	}
	sameEnv := existed && old.Environment == env
	loc, err := chooseLocation(locations, strings.TrimSpace(in.LocationID), old, sameEnv)
	if err != nil {
		return err
	}
	signing := strings.TrimSpace(in.WebhookKey)
	hook, err := s.chooseWebhook(ctx, env, token, tenantID, signing, newToken, old, sameEnv)
	if err != nil {
		return err
	}
	if existed {
		if err := s.dropForeignLinks(ctx, pool, env, token, sameEnv, newToken, old.LocationID != loc.ID); err != nil {
			return err
		}
	}
	tokenEnc, err := s.cipher.Encrypt(token)
	if err != nil {
		return fmt.Errorf("square: encrypt token: %w", err)
	}
	var by any
	if userID != "" {
		by = userID
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO square_connection (id, tenant_id, access_token_enc, token_hint, environment, state, state_message,
			location_id, location_name, location_currency, webhook_id, webhook_key_enc, webhook_error, connected_by)
		VALUES (1, $1, $2, $3, $4, $5, '', $6, $7, $8, $9, $10, $11, $12)
		ON CONFLICT (id) DO UPDATE SET tenant_id = EXCLUDED.tenant_id, access_token_enc = EXCLUDED.access_token_enc,
			token_hint = EXCLUDED.token_hint, environment = EXCLUDED.environment, state = EXCLUDED.state,
			state_message = '', location_id = EXCLUDED.location_id, location_name = EXCLUDED.location_name,
			location_currency = EXCLUDED.location_currency, webhook_id = EXCLUDED.webhook_id,
			webhook_key_enc = EXCLUDED.webhook_key_enc, webhook_error = EXCLUDED.webhook_error,
			connected_by = EXCLUDED.connected_by, updated_at = NOW()`,
		tenantID, tokenEnc, token[max(0, len(token)-tokenHintLength):], env, StateActive,
		loc.ID, loc.Name, loc.Currency, hook.id, hook.keyEnc, hook.problem, by)
	if err != nil {
		return fmt.Errorf("square: save connection: %w", err)
	}
	return nil
}

// chooseLocation picks the location links are made for: the requested one, else the one
// already stored if still active, else the account's only one. With several and no
// choice it returns an empty Location: the tenant picks next.
func chooseLocation(locations []Location, wanted string, old connection, sameEnv bool) (Location, error) {
	if len(locations) == 0 {
		return Location{}, ErrNoLocation
	}
	find := func(id string) (Location, bool) {
		for _, l := range locations {
			if l.ID == id {
				return l, true
			}
		}
		return Location{}, false
	}
	if wanted != "" {
		if l, ok := find(wanted); ok {
			return l, nil
		}
		return Location{}, ErrBadLocation
	}
	if sameEnv && old.LocationID != "" {
		if l, ok := find(old.LocationID); ok {
			return l, nil
		}
	}
	if len(locations) == 1 {
		return locations[0], nil
	}
	return Location{}, nil
}

// chooseWebhook settles which signature key the connection will hold: the pasted one,
// one from a subscription registered now, or the one already stored.
func (s *Service) chooseWebhook(ctx context.Context, env, token, tenantID, signing string, newToken bool,
	old connection, sameEnv bool) (webhookSetting, error) {
	var kept webhookSetting
	if sameEnv {
		kept = webhookSetting{id: old.WebhookID, keyEnc: old.WebhookKeyEnc, problem: old.WebhookError}
	}
	if signing != "" {
		if kept.id != "" {
			if err := s.client.deleteWebhook(ctx, env, token, kept.id); err != nil {
				slog.WarnContext(ctx, "square: registered webhook not removed", "err", err)
			}
		}
		enc, err := s.cipher.Encrypt(signing)
		if err != nil {
			return webhookSetting{}, fmt.Errorf("square: encrypt signature key: %w", err)
		}
		return webhookSetting{keyEnc: enc}, nil
	}
	address, public := s.webhookAddress(tenantID)
	if !public || (!newToken && kept.keyEnc != "") {
		return kept, nil
	}
	made, err := s.registerWebhook(ctx, env, token, address)
	if err != nil {
		// The token still works; the page says what is missing.
		slog.WarnContext(ctx, "square: webhook not registered", "err", err)
		var apiErr *APIError
		if errors.As(err, &apiErr) {
			kept.problem = "Square would not register the webhook: " + apiErr.Message
		} else {
			kept.problem = "StoneSuite could not reach Square to register the webhook."
		}
		return kept, nil
	}
	enc, err := s.cipher.Encrypt(made.SignatureKey)
	if err != nil {
		return webhookSetting{}, fmt.Errorf("square: encrypt signature key: %w", err)
	}
	return webhookSetting{id: made.ID, keyEnc: enc}, nil
}

// registerWebhook replaces any subscription at this address, so events arrive once and
// the signature key is known.
func (s *Service) registerWebhook(ctx context.Context, env, token, address string) (remoteWebhook, error) {
	existing, err := s.client.listWebhooks(ctx, env, token)
	if err != nil {
		return remoteWebhook{}, err
	}
	for _, w := range existing {
		if w.URL == address {
			if err := s.client.deleteWebhook(ctx, env, token, w.ID); err != nil {
				return remoteWebhook{}, err
			}
		}
	}
	return s.client.createWebhook(ctx, env, token, address)
}

// dropForeignLinks forgets links the new settings cannot manage: another environment or
// account (forgotten) or another location (taken down at Square where possible).
func (s *Service) dropForeignLinks(ctx context.Context, pool *pgxpool.Pool, env, token string,
	sameEnv, newToken, locationChanged bool) error {
	if !sameEnv {
		return markAllLinksInactive(ctx, pool)
	}
	links, err := activeLinks(ctx, pool)
	if err != nil || len(links) == 0 {
		return err
	}
	if newToken {
		if err := s.client.getLink(ctx, env, token, links[0].LinkID); isNotFound(err) {
			return markAllLinksInactive(ctx, pool)
		}
	}
	if locationChanged {
		return s.retireAll(ctx, pool, env, token, links)
	}
	return nil
}

// retireAll takes links down at Square, best effort, and forgets them here.
func (s *Service) retireAll(ctx context.Context, pool *pgxpool.Pool, env, token string, links []Link) error {
	for _, l := range links {
		if err := s.client.deleteLink(ctx, env, token, l.LinkID); err != nil {
			slog.WarnContext(ctx, "square: link left active", "link", l.LinkID, "err", err)
			if errors.Is(err, ErrAuth) {
				break
			}
		}
	}
	return markAllLinksInactive(ctx, pool)
}

// Locations lists the account's active locations, for the picker.
func (s *Service) Locations(ctx context.Context, pool *pgxpool.Pool) ([]Location, error) {
	conn, ok, err := loadConnection(ctx, pool)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrNotConnected
	}
	token, err := s.decrypt(conn.TokenEnc)
	if err != nil {
		return nil, err
	}
	locs, err := s.client.listLocations(ctx, conn.Environment, token)
	if err != nil {
		return nil, s.noteFailure(ctx, pool, err)
	}
	return locs, nil
}

// SetLocation chooses the location links are made for. Links made for another location
// are taken down.
func (s *Service) SetLocation(ctx context.Context, pool *pgxpool.Pool, locationID string) error {
	conn, ok, err := loadConnection(ctx, pool)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotConnected
	}
	token, err := s.decrypt(conn.TokenEnc)
	if err != nil {
		return err
	}
	locs, err := s.client.listLocations(ctx, conn.Environment, token)
	if err != nil {
		return s.noteFailure(ctx, pool, err)
	}
	loc, err := chooseLocation(locs, strings.TrimSpace(locationID), connection{}, false)
	if err != nil {
		return err
	}
	if loc.ID == "" {
		return ErrBadLocation
	}
	if loc.ID != conn.LocationID {
		links, err := activeLinks(ctx, pool)
		if err != nil {
			return err
		}
		if err := s.retireAll(ctx, pool, conn.Environment, token, links); err != nil {
			return err
		}
	}
	if _, err := pool.Exec(ctx, `UPDATE square_connection SET location_id = $1, location_name = $2,
		location_currency = $3, updated_at = NOW() WHERE id = 1`, loc.ID, loc.Name, loc.Currency); err != nil {
		return fmt.Errorf("square: save location: %w", err)
	}
	return nil
}

// Check asks Square whether the stored token still works and records the answer.
func (s *Service) Check(ctx context.Context, pool *pgxpool.Pool) error {
	conn, ok, err := loadConnection(ctx, pool)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotConnected
	}
	token, err := s.decrypt(conn.TokenEnc)
	if err != nil {
		return err
	}
	if _, err := s.client.listLocations(ctx, conn.Environment, token); err != nil {
		return s.noteFailure(ctx, pool, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE square_connection SET state = $1, state_message = '', updated_at = NOW()
		WHERE id = 1`, StateActive); err != nil {
		return fmt.Errorf("square: save connection state: %w", err)
	}
	return nil
}

// Disconnect takes the links and webhook down at Square, then forgets the token. What
// Square cannot be told (a dead token) is logged and the connection removed anyway.
func (s *Service) Disconnect(ctx context.Context, pool *pgxpool.Pool) error {
	conn, ok, err := loadConnection(ctx, pool)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotConnected
	}
	if token, err := s.decrypt(conn.TokenEnc); err != nil {
		slog.WarnContext(ctx, "square: disconnecting without reaching Square", "err", err)
	} else {
		links, err := activeLinks(ctx, pool)
		if err != nil {
			return err
		}
		for _, l := range links {
			if err := s.client.deleteLink(ctx, conn.Environment, token, l.LinkID); err != nil {
				slog.WarnContext(ctx, "square: link left active at disconnect", "link", l.LinkID, "err", err)
				if errors.Is(err, ErrAuth) {
					break
				}
			}
		}
		if conn.WebhookID != "" {
			if err := s.client.deleteWebhook(ctx, conn.Environment, token, conn.WebhookID); err != nil {
				slog.WarnContext(ctx, "square: webhook left registered at disconnect", "err", err)
			}
		}
	}
	if err := markAllLinksInactive(ctx, pool); err != nil {
		return err
	}
	if _, err := pool.Exec(ctx, `DELETE FROM square_connection WHERE id = 1`); err != nil {
		return fmt.Errorf("square: remove connection: %w", err)
	}
	return nil
}
