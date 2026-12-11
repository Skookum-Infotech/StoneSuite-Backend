package quickbooks

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/secret"
)

const (
	// stateTTL is how long a started OAuth handshake stays valid.
	stateTTL = 10 * time.Minute
	// stateBytes is the entropy of the OAuth state parameter.
	stateBytes = 32
	// refreshSkew refreshes an access token this long before it expires.
	refreshSkew = 60 * time.Second
)

// ErrCipherUnavailable means SECRET_ENCRYPTION_KEY is unset, so tokens cannot be stored.
var ErrCipherUnavailable = errors.New("quickbooks: secret encryption is not configured")

// ErrInvalidState means the OAuth state is unknown, expired, already used, or
// was started by a different user.
var ErrInvalidState = errors.New("quickbooks: invalid or expired authorization state")

// Status is what the UI shows for a tenant's connection.
type Status struct {
	Configured       bool       `json:"configured"`
	Environment      string     `json:"environment"`
	Connected        bool       `json:"connected"`
	RealmID          string     `json:"realmId,omitempty"`
	CompanyName      string     `json:"companyName,omitempty"`
	ConnectedAt      *time.Time `json:"connectedAt,omitempty"`
	ConnectedBy      string     `json:"connectedBy,omitempty"`
	RefreshExpiresAt *time.Time `json:"refreshExpiresAt,omitempty"`
	// AutoSync reports whether syncs run on their own (daily tick, on customer approval).
	AutoSync bool `json:"autoSync"`
	// Webhooks reports whether this server is set up to receive Intuit's
	// notifications, so a change made in QuickBooks reaches StoneSuite within
	// seconds instead of waiting for the next sync.
	Webhooks bool `json:"webhooks"`
	// LastSyncedAt is when any entity's pull last finished cleanly; nil before the first.
	// It reads every entity's cursor, not just customers': a customer cursor stays put
	// while a customer import is still being held back, which made a company that had
	// been syncing for hours read "Not synced yet".
	LastSyncedAt *time.Time `json:"lastSyncedAt,omitempty"`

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

	// customerPulled runs after a sync brought QuickBooks customer changes into
	// StoneSuite (see WithCustomerPulledHook); may be nil.
	customerPulled func(pool *pgxpool.Pool)
}

// WithCustomerPulledHook sets fn to run after a sync changed or imported StoneSuite
// customers from QuickBooks, so the other integrations can be told. Set once at boot.
func (s *Service) WithCustomerPulledHook(fn func(pool *pgxpool.Pool)) *Service {
	s.customerPulled = fn
	return s
}

// NewService builds a Service. cipher may be nil in local dev.
func NewService(client *Client, cipher *secret.Cipher) *Service {
	return &Service{client: client, cipher: cipher, now: time.Now}
}

// WebhookVerifierToken is the Intuit app's webhook verifier token, or "" when
// notifications are not set up on this server.
func (s *Service) WebhookVerifierToken() string { return s.client.cfg.WebhookVerifierToken }

func hashState(state string) string {
	sum := sha256.Sum256([]byte(state))
	return hex.EncodeToString(sum[:])
}

// Status reports whether the server is configured and whether the tenant is connected.
func (s *Service) Status(ctx context.Context, pool *pgxpool.Pool) (Status, error) {
	st := Status{
		Configured:  s.client.cfg.Configured(),
		Environment: s.client.cfg.Environment,
		Webhooks:    s.WebhookVerifierToken() != "",
	}
	var (
		connAt, refExp time.Time
		by             *string
	)
	err := pool.QueryRow(ctx, `
		SELECT c.realm_id, c.company_name, c.connected_at, c.refresh_expires_at, u.email, c.auto_sync, c.lost_at, c.app_refused_at,
		       (SELECT MAX(s.updated_at) FROM qbo_sync_state s)
		FROM qbo_connection c LEFT JOIN users u ON u.id = c.connected_by
		WHERE c.id = 1`).Scan(&st.RealmID, &st.CompanyName, &connAt, &refExp, &by, &st.AutoSync, &st.LostAt, &st.AppRefusedAt, &st.LastSyncedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return st, nil
	}
	if err != nil {
		return st, fmt.Errorf("quickbooks: load status: %w", err)
	}
	st.Connected = true
	st.ConnectedAt, st.RefreshExpiresAt = &connAt, &refExp
	if by != nil {
		st.ConnectedBy = *by
	}
	return st, nil
}

// Start records a single-use state bound to userID and returns the Intuit consent URL.
func (s *Service) Start(ctx context.Context, pool *pgxpool.Pool, userID string) (string, error) {
	if !s.client.cfg.Configured() {
		return "", ErrNotConfigured
	}
	if s.cipher == nil {
		return "", ErrCipherUnavailable
	}
	raw := make([]byte, stateBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("quickbooks: generate state: %w", err)
	}
	state := base64.RawURLEncoding.EncodeToString(raw)
	now := s.now()
	if _, err := pool.Exec(ctx, `DELETE FROM qbo_oauth_state WHERE expires_at < $1`, now); err != nil {
		return "", fmt.Errorf("quickbooks: purge expired states: %w", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO qbo_oauth_state (state_hash, user_id, expires_at) VALUES ($1, $2, $3)`,
		hashState(state), userID, now.Add(stateTTL)); err != nil {
		return "", fmt.Errorf("quickbooks: store state: %w", err)
	}
	return s.client.AuthURL(state), nil
}

// Complete finishes the handshake: it consumes state, exchanges code, verifies
// the tokens with CompanyInfo, and stores the connection encrypted.
func (s *Service) Complete(ctx context.Context, pool *pgxpool.Pool, userID, code, state, realmID string) (Status, error) {
	if !s.client.cfg.Configured() {
		return Status{}, ErrNotConfigured
	}
	if s.cipher == nil {
		return Status{}, ErrCipherUnavailable
	}
	var consumed int
	err := pool.QueryRow(ctx, `
		DELETE FROM qbo_oauth_state WHERE state_hash = $1 AND user_id = $2 AND expires_at > $3
		RETURNING 1`, hashState(state), userID, s.now()).Scan(&consumed)
	if errors.Is(err, pgx.ErrNoRows) {
		return Status{}, ErrInvalidState
	}
	if err != nil {
		return Status{}, fmt.Errorf("quickbooks: consume state: %w", err)
	}
	tok, err := s.client.Exchange(ctx, code)
	if err != nil {
		return Status{}, err
	}
	info, err := s.client.CompanyInfo(ctx, realmID, tok.AccessToken)
	if err != nil {
		return Status{}, fmt.Errorf("verify connection: %w", err)
	}
	accessEnc, err := s.cipher.Encrypt(tok.AccessToken)
	if err != nil {
		return Status{}, fmt.Errorf("quickbooks: encrypt access token: %w", err)
	}
	refreshEnc, err := s.cipher.Encrypt(tok.RefreshToken)
	if err != nil {
		return Status{}, fmt.Errorf("quickbooks: encrypt refresh token: %w", err)
	}
	name := info.CompanyName
	if name == "" {
		name = info.LegalName
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO qbo_connection (id, realm_id, company_name, environment, access_token_enc, refresh_token_enc,
			access_expires_at, refresh_expires_at, connected_by, connected_at, updated_at)
		VALUES (1, $1, $2, $3, $4, $5, $6, $7, $8, $9, $9)
		ON CONFLICT (id) DO UPDATE SET realm_id = EXCLUDED.realm_id, company_name = EXCLUDED.company_name,
			environment = EXCLUDED.environment, access_token_enc = EXCLUDED.access_token_enc,
			refresh_token_enc = EXCLUDED.refresh_token_enc, access_expires_at = EXCLUDED.access_expires_at,
			refresh_expires_at = EXCLUDED.refresh_expires_at, connected_by = EXCLUDED.connected_by,
			connected_at = EXCLUDED.connected_at, updated_at = EXCLUDED.updated_at,
			lost_at = NULL, app_refused_at = NULL, checked_at = EXCLUDED.updated_at`,
		realmID, name, s.client.cfg.Environment, accessEnc, refreshEnc,
		tok.AccessExpiresAt, tok.RefreshExpiresAt, userID, s.now()); err != nil {
		return Status{}, fmt.Errorf("quickbooks: save connection: %w", err)
	}
	return s.Status(ctx, pool)
}

// Disconnect revokes the refresh token at Intuit (best effort) and deletes the
// local connection. It reports whether the revoke succeeded; a failed revoke
// never blocks the local disconnect.
func (s *Service) Disconnect(ctx context.Context, pool *pgxpool.Pool) (revoked bool, err error) {
	var refreshEnc string
	err = pool.QueryRow(ctx, `SELECT refresh_token_enc FROM qbo_connection WHERE id = 1`).Scan(&refreshEnc)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrNotConnected
	}
	if err != nil {
		return false, fmt.Errorf("quickbooks: load connection: %w", err)
	}
	if s.cipher != nil {
		if rt, derr := s.cipher.Decrypt(refreshEnc); derr == nil {
			if rerr := s.client.Revoke(ctx, rt); rerr != nil {
				slog.Warn("quickbooks revoke failed; disconnecting locally anyway", "err", rerr)
			} else {
				revoked = true
			}
		} else {
			slog.Warn("quickbooks refresh token undecryptable; disconnecting locally anyway", "err", derr)
		}
	}
	// Links and cursors belong to one QuickBooks company; keeping them would
	// point a later connection (maybe to a different company) at foreign ids.
	tx, err := pool.Begin(ctx)
	if err != nil {
		return revoked, fmt.Errorf("quickbooks: begin disconnect: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, stmt := range []string{
		`DELETE FROM qbo_entity_map`,
		`DELETE FROM qbo_sync_state`,
		`DELETE FROM qbo_connection WHERE id = 1`,
	} {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			return revoked, fmt.Errorf("quickbooks: clear connection data: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return revoked, fmt.Errorf("quickbooks: commit disconnect: %w", err)
	}
	return revoked, nil
}

// AccessToken returns a usable access token and the realm id, refreshing (and
// persisting the rotated refresh token) under a row lock so two concurrent
// callers cannot both spend the same single-use refresh token.
func (s *Service) AccessToken(ctx context.Context, pool *pgxpool.Pool) (token, realmID string, err error) {
	return s.accessToken(ctx, pool, false)
}

// lockedAccessToken is AccessToken without the lost-connection mark (see
// health.go); force skips the still-valid shortcut and always
// refreshes (used after QBO answers 401 for a token we thought was valid).
func (s *Service) lockedAccessToken(ctx context.Context, pool *pgxpool.Pool, force bool) (token, realmID string, err error) {
	if s.cipher == nil {
		return "", "", ErrCipherUnavailable
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return "", "", fmt.Errorf("quickbooks: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var accessEnc, refreshEnc string
	var accessExp, refreshExp time.Time
	err = tx.QueryRow(ctx, `
		SELECT realm_id, access_token_enc, refresh_token_enc, access_expires_at, refresh_expires_at
		FROM qbo_connection WHERE id = 1 FOR UPDATE`).Scan(&realmID, &accessEnc, &refreshEnc, &accessExp, &refreshExp)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", ErrNotConnected
	}
	if err != nil {
		return "", "", fmt.Errorf("quickbooks: lock connection: %w", err)
	}
	if !force && s.now().Add(refreshSkew).Before(accessExp) {
		token, err = s.cipher.Decrypt(accessEnc)
		if err != nil {
			return "", "", fmt.Errorf("quickbooks: decrypt access token: %w", err)
		}
		return token, realmID, nil
	}
	if !s.now().Before(refreshExp) {
		return "", "", ErrReauthRequired
	}
	rt, err := s.cipher.Decrypt(refreshEnc)
	if err != nil {
		return "", "", fmt.Errorf("quickbooks: decrypt refresh token: %w", err)
	}
	tok, err := s.client.Refresh(ctx, rt)
	if err != nil {
		return "", "", err
	}
	if accessEnc, err = s.cipher.Encrypt(tok.AccessToken); err != nil {
		return "", "", fmt.Errorf("quickbooks: encrypt access token: %w", err)
	}
	if refreshEnc, err = s.cipher.Encrypt(tok.RefreshToken); err != nil {
		return "", "", fmt.Errorf("quickbooks: encrypt refresh token: %w", err)
	}
	if _, err = tx.Exec(ctx, `
		UPDATE qbo_connection SET access_token_enc = $1, refresh_token_enc = $2,
			access_expires_at = $3, refresh_expires_at = $4, updated_at = $5 WHERE id = 1`,
		accessEnc, refreshEnc, tok.AccessExpiresAt, tok.RefreshExpiresAt, s.now()); err != nil {
		return "", "", fmt.Errorf("quickbooks: save refreshed tokens: %w", err)
	}
	if err = tx.Commit(ctx); err != nil {
		return "", "", fmt.Errorf("quickbooks: commit refreshed tokens: %w", err)
	}
	return tok.AccessToken, realmID, nil
}
