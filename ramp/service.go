package ramp

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/secret"
)

const (
	// stateTTL is how long a started OAuth handshake stays valid.
	stateTTL   = 10 * time.Minute
	stateBytes = 32
	// refreshSkew refreshes an access token this long before it expires.
	refreshSkew = 60 * time.Second
)

// ErrCipherUnavailable means SECRET_ENCRYPTION_KEY is unset, so tokens cannot be stored.
var ErrCipherUnavailable = errors.New("ramp: secret encryption is not configured")

// ErrInvalidState means the OAuth state is unknown, expired, already used, or
// was started by a different user.
var ErrInvalidState = errors.New("ramp: invalid or expired authorization state")

// Status is what the UI shows for a tenant's connection.
type Status struct {
	Configured   bool       `json:"configured"`
	Connected    bool       `json:"connected"`
	Environment  string     `json:"environment"`
	BusinessID   string     `json:"businessId,omitempty"`
	BusinessName string     `json:"businessName,omitempty"`
	EntityName   string     `json:"entityName,omitempty"`
	Scopes       []string   `json:"scopes,omitempty"`
	ConnectedAt  *time.Time `json:"connectedAt,omitempty"`
	ConnectedBy  string     `json:"connectedBy,omitempty"`
	// AutoSync keeps bills in step automatically.
	AutoSync bool `json:"autoSync"`
	// VendorOwnerID is the Ramp user who owns vendors StoneSuite adds there.
	VendorOwnerID   string `json:"vendorOwnerId,omitempty"`
	VendorOwnerName string `json:"vendorOwnerName,omitempty"`
	// Webhook says whether Ramp tells StoneSuite about changes as they happen.
	Webhook WebhookStatus `json:"webhook"`

	// LostAt is when the provider first refused this connection — the tenant
	// removed StoneSuite on the provider's side, or the grant expired. Connected
	// stays true (the row is still here) but nothing syncs until a reconnect.
	LostAt *time.Time `json:"lostAt,omitempty"`
	// AppRefusedAt is when the provider first refused StoneSuite's own app (it was
	// deleted, or its client secret rotated without the new one reaching our
	// config). Reconnecting cannot fix that; it clears once a check works again.
	AppRefusedAt *time.Time `json:"appRefusedAt,omitempty"`
}

// Service owns connection state for tenant databases.
type Service struct {
	client *Client
	cipher *secret.Cipher // nil when SECRET_ENCRYPTION_KEY is unset; connecting fails closed
	now    func() time.Time
}

// NewService builds a Service. cipher may be nil in local dev.
func NewService(client *Client, cipher *secret.Cipher) *Service {
	return &Service{client: client, cipher: cipher, now: time.Now}
}

func hashState(state string) string {
	sum := sha256.Sum256([]byte(state))
	return hex.EncodeToString(sum[:])
}

// Status reports whether the server is configured and whether the tenant is connected.
func (s *Service) Status(ctx context.Context, pool *pgxpool.Pool) (Status, error) {
	st := Status{Configured: s.client.cfg.Configured(), Environment: EnvSandbox, Webhook: WebhookStatus{State: WebhookOff}}
	if s.client.cfg.production() {
		st.Environment = EnvProduction
	}
	var (
		connAt time.Time
		scopes string
		by     *string
	)
	err := pool.QueryRow(ctx, `
		SELECT c.business_id, c.business_name, c.entity_name, c.scopes, c.connected_at, u.email, c.auto_sync, c.lost_at, c.app_refused_at,
			COALESCE(b.vendor_owner_id, ''), COALESCE(b.vendor_owner_name, '')
		FROM ramp_connection c LEFT JOIN users u ON u.id = c.connected_by
		LEFT JOIN ramp_business b ON b.id = 1
		WHERE c.id = 1`).Scan(&st.BusinessID, &st.BusinessName, &st.EntityName, &scopes, &connAt, &by, &st.AutoSync, &st.LostAt, &st.AppRefusedAt,
		&st.VendorOwnerID, &st.VendorOwnerName)
	if errors.Is(err, pgx.ErrNoRows) {
		return st, nil
	}
	if err != nil {
		return st, fmt.Errorf("ramp: load status: %w", err)
	}
	st.Connected = true
	st.ConnectedAt = &connAt
	if st.Webhook, err = s.webhookStatus(ctx, pool); err != nil {
		return st, err
	}
	st.Scopes = strings.Fields(scopes)
	if by != nil {
		st.ConnectedBy = *by
	}
	return st, nil
}

// Start records a single-use state bound to userID and returns the consent URL.
func (s *Service) Start(ctx context.Context, pool *pgxpool.Pool, userID string) (string, error) {
	if !s.client.cfg.Configured() {
		return "", ErrNotConfigured
	}
	if s.cipher == nil {
		return "", ErrCipherUnavailable
	}
	raw := make([]byte, stateBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("ramp: generate state: %w", err)
	}
	state := base64.RawURLEncoding.EncodeToString(raw)
	now := s.now()
	if _, err := pool.Exec(ctx, `DELETE FROM ramp_oauth_state WHERE expires_at < $1`, now); err != nil {
		return "", fmt.Errorf("ramp: purge expired states: %w", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO ramp_oauth_state (state_hash, user_id, expires_at) VALUES ($1, $2, $3)`,
		hashState(state), userID, now.Add(stateTTL)); err != nil {
		return "", fmt.Errorf("ramp: store state: %w", err)
	}
	return s.client.AuthURL(state), nil
}

// connectionFacts is what Ramp says about the business that just consented.
type connectionFacts struct {
	business business
	entity   entity
}

// lookUp reads the business and its primary entity, which every bill is filed under.
func (s *Service) lookUp(ctx context.Context, token string) (connectionFacts, error) {
	var f connectionFacts
	body, err := s.client.Do(ctx, token, http.MethodGet, "/business", nil, nil)
	if err != nil {
		return f, err
	}
	if err := json.Unmarshal(body, &f.business); err != nil {
		return f, fmt.Errorf("ramp: decode business: %w", err)
	}
	if body, err = s.client.Do(ctx, token, http.MethodGet, "/entities", nil, nil); err != nil {
		return f, err
	}
	var page listPage[entity]
	if err := json.Unmarshal(body, &page); err != nil {
		return f, fmt.Errorf("ramp: decode entities: %w", err)
	}
	for i, e := range page.Data {
		if i == 0 || e.IsPrimary {
			f.entity = e
		}
	}
	if f.business.ID == "" || f.entity.ID == "" {
		return f, errors.New("ramp: the business or its entity could not be read")
	}
	return f, nil
}

// Complete finishes the handshake: it consumes state, exchanges code for tokens,
// and stores the connection encrypted.
func (s *Service) Complete(ctx context.Context, pool *pgxpool.Pool, userID, code, state string) (Status, error) {
	if !s.client.cfg.Configured() {
		return Status{}, ErrNotConfigured
	}
	if s.cipher == nil {
		return Status{}, ErrCipherUnavailable
	}
	tag, err := pool.Exec(ctx, `DELETE FROM ramp_oauth_state WHERE state_hash = $1 AND user_id = $2 AND expires_at > $3`,
		hashState(state), userID, s.now())
	if err != nil {
		return Status{}, fmt.Errorf("ramp: consume state: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return Status{}, ErrInvalidState
	}
	tok, err := s.client.Exchange(ctx, code)
	if err != nil {
		return Status{}, err
	}
	if tok.RefreshToken == "" {
		return Status{}, errors.New("ramp: no refresh token; enable the Refresh Token grant on the Ramp app")
	}
	facts, err := s.lookUp(ctx, tok.AccessToken)
	if err != nil {
		return Status{}, err
	}
	if err := s.save(ctx, pool, userID, tok, facts); err != nil {
		return Status{}, err
	}
	return s.Status(ctx, pool)
}

func (s *Service) save(ctx context.Context, pool *pgxpool.Pool, userID string, tok Tokens, f connectionFacts) error {
	accessEnc, err := s.cipher.Encrypt(tok.AccessToken)
	if err != nil {
		return fmt.Errorf("ramp: encrypt access token: %w", err)
	}
	refreshEnc, err := s.cipher.Encrypt(tok.RefreshToken)
	if err != nil {
		return fmt.Errorf("ramp: encrypt refresh token: %w", err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("ramp: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Links and the starting point belong to one Ramp business: another one starts afresh.
	var previous string
	err = tx.QueryRow(ctx, `SELECT business_id FROM ramp_business WHERE id = 1`).Scan(&previous)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("ramp: read previous business: %w", err)
	}
	if previous != f.business.ID {
		for _, q := range []string{`DELETE FROM ramp_vendor_link`, `DELETE FROM ramp_bill_link`, `DELETE FROM ramp_business`} {
			if _, err := tx.Exec(ctx, q); err != nil {
				return fmt.Errorf("ramp: forget previous business: %w", err)
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO ramp_business (id, business_id, first_connected_at) VALUES (1, $1, $2)`,
			f.business.ID, s.now()); err != nil {
			return fmt.Errorf("ramp: remember business: %w", err)
		}
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO ramp_connection (id, business_id, business_name, entity_id, entity_name, currency, scopes,
			access_token_enc, refresh_token_enc, access_expires_at, connected_by, connected_at, updated_at)
		VALUES (1, $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $11)
		ON CONFLICT (id) DO UPDATE SET business_id = EXCLUDED.business_id, business_name = EXCLUDED.business_name,
			entity_id = EXCLUDED.entity_id, entity_name = EXCLUDED.entity_name, currency = EXCLUDED.currency,
			scopes = EXCLUDED.scopes, access_token_enc = EXCLUDED.access_token_enc,
			refresh_token_enc = EXCLUDED.refresh_token_enc, access_expires_at = EXCLUDED.access_expires_at,
			connected_by = EXCLUDED.connected_by, connected_at = EXCLUDED.connected_at, updated_at = EXCLUDED.updated_at,
			lost_at = NULL, app_refused_at = NULL, checked_at = EXCLUDED.updated_at`,
		f.business.ID, f.business.Name, f.entity.ID, f.entity.Name, f.entity.Currency, strings.Join(tok.Scopes, " "),
		accessEnc, refreshEnc, tok.AccessExpiresAt, userID, s.now()); err != nil {
		return fmt.Errorf("ramp: save connection: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("ramp: commit connection: %w", err)
	}
	return nil
}

// Disconnect revokes the refresh token at Ramp (best effort) and deletes the local
// connection. It reports whether the revoke succeeded.
func (s *Service) Disconnect(ctx context.Context, pool *pgxpool.Pool) (revoked bool, err error) {
	var refreshEnc string
	err = pool.QueryRow(ctx, `SELECT refresh_token_enc FROM ramp_connection WHERE id = 1`).Scan(&refreshEnc)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrNotConnected
	}
	if err != nil {
		return false, fmt.Errorf("ramp: load connection: %w", err)
	}
	s.removeWebhook(ctx, pool)
	if s.cipher != nil {
		rt, derr := s.cipher.Decrypt(refreshEnc)
		if derr == nil {
			derr = s.client.Revoke(ctx, rt)
		}
		if derr != nil {
			slog.Warn("ramp revoke failed; disconnecting locally anyway", "err", derr)
		} else {
			revoked = true
		}
	}
	if _, err := pool.Exec(ctx, `DELETE FROM ramp_connection WHERE id = 1`); err != nil {
		return revoked, fmt.Errorf("ramp: delete connection: %w", err)
	}
	return revoked, nil
}

// Check makes a live read, proving the stored connection still works end to end.
func (s *Service) Check(ctx context.Context, pool *pgxpool.Pool) error {
	a := &api{s: s, pool: pool}
	return a.call(ctx, http.MethodGet, "/business", nil, nil, nil)
}

// lockedAccessToken returns a usable access token, refreshing under a row lock so two
// concurrent callers cannot both refresh at once. force always refreshes.
func (s *Service) lockedAccessToken(ctx context.Context, pool *pgxpool.Pool, force bool) (string, error) {
	if s.cipher == nil {
		return "", ErrCipherUnavailable
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return "", fmt.Errorf("ramp: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var accessEnc, refreshEnc string
	var accessExp time.Time
	err = tx.QueryRow(ctx, `SELECT access_token_enc, refresh_token_enc, access_expires_at
		FROM ramp_connection WHERE id = 1 FOR UPDATE`).Scan(&accessEnc, &refreshEnc, &accessExp)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotConnected
	}
	if err != nil {
		return "", fmt.Errorf("ramp: lock connection: %w", err)
	}
	if !force && s.now().Add(refreshSkew).Before(accessExp) {
		token, err := s.cipher.Decrypt(accessEnc)
		if err != nil {
			return "", fmt.Errorf("ramp: decrypt access token: %w", err)
		}
		return token, nil
	}
	rt, err := s.cipher.Decrypt(refreshEnc)
	if err != nil {
		return "", fmt.Errorf("ramp: decrypt refresh token: %w", err)
	}
	tok, err := s.client.Refresh(ctx, rt)
	if err != nil {
		return "", err
	}
	if accessEnc, err = s.cipher.Encrypt(tok.AccessToken); err != nil {
		return "", fmt.Errorf("ramp: encrypt access token: %w", err)
	}
	// Ramp normally sends no new refresh token; keep the original unless it does.
	if tok.RefreshToken != "" {
		if refreshEnc, err = s.cipher.Encrypt(tok.RefreshToken); err != nil {
			return "", fmt.Errorf("ramp: encrypt refresh token: %w", err)
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE ramp_connection SET access_token_enc = $1, refresh_token_enc = $2,
		access_expires_at = $3, updated_at = $4 WHERE id = 1`, accessEnc, refreshEnc, tok.AccessExpiresAt, s.now()); err != nil {
		return "", fmt.Errorf("ramp: save refreshed token: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return "", fmt.Errorf("ramp: commit refreshed token: %w", err)
	}
	return tok.AccessToken, nil
}
