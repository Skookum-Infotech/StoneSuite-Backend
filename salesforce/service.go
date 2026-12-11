package salesforce

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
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
	stateTTL = 10 * time.Minute

	// stateBytes is the entropy of the OAuth state parameter.
	stateBytes = 32

	// refreshSkew refreshes an access token this long before it is assumed stale.
	refreshSkew = 60 * time.Second
)

// ErrCipherUnavailable means SECRET_ENCRYPTION_KEY is unset, so tokens cannot be stored.
var ErrCipherUnavailable = errors.New("salesforce: secret encryption is not configured")

// ErrInvalidState means the OAuth state is unknown, expired, already used, or
// was started by a different user.
var ErrInvalidState = errors.New("salesforce: invalid or expired authorization state")

// Status is what the UI shows for a tenant's connection.
type Status struct {
	Configured  bool       `json:"configured"`
	Connected   bool       `json:"connected"`
	OrgID       string     `json:"orgId,omitempty"`
	InstanceURL string     `json:"instanceUrl,omitempty"`
	Scopes      []string   `json:"scopes,omitempty"`
	ConnectedAt *time.Time `json:"connectedAt,omitempty"`
	ConnectedBy string     `json:"connectedBy,omitempty"`

	// AutoSync pushes leads, prospects and customers shortly after they change.
	AutoSync bool `json:"autoSync"`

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

	customerPulled, recordPulled func(pool *pgxpool.Pool) // see WithPulledHooks; may be nil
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
	st := Status{Configured: s.client.cfg.Configured()}
	var (
		connAt time.Time
		scopes string
		by     *string
	)
	err := pool.QueryRow(ctx, `
		SELECT c.org_id, c.instance_url, c.scopes, c.connected_at, u.email, c.auto_sync, c.lost_at, c.app_refused_at
		FROM sf_connection c LEFT JOIN users u ON u.id = c.connected_by
		WHERE c.id = 1`).Scan(&st.OrgID, &st.InstanceURL, &scopes, &connAt, &by, &st.AutoSync, &st.LostAt, &st.AppRefusedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return st, nil
	}
	if err != nil {
		return st, fmt.Errorf("salesforce: load status: %w", err)
	}
	st.Connected = true
	st.ConnectedAt = &connAt
	if scopes != "" {
		st.Scopes = strings.Fields(scopes)
	}
	if by != nil {
		st.ConnectedBy = *by
	}
	return st, nil
}

// Start records a single-use state (and its PKCE verifier) bound to userID and
// returns the Salesforce consent URL.
func (s *Service) Start(ctx context.Context, pool *pgxpool.Pool, userID string) (string, error) {
	if !s.client.cfg.Configured() {
		return "", ErrNotConfigured
	}
	if s.cipher == nil {
		return "", ErrCipherUnavailable
	}
	raw := make([]byte, stateBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("salesforce: generate state: %w", err)
	}
	state := base64.RawURLEncoding.EncodeToString(raw)
	verifier, challenge, err := NewPKCEVerifier()
	if err != nil {
		return "", err
	}
	now := s.now()
	if _, err := pool.Exec(ctx, `DELETE FROM sf_oauth_state WHERE expires_at < $1`, now); err != nil {
		return "", fmt.Errorf("salesforce: purge expired states: %w", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO sf_oauth_state (state_hash, user_id, pkce_verifier, expires_at) VALUES ($1, $2, $3, $4)`,
		hashState(state), userID, verifier, now.Add(stateTTL)); err != nil {
		return "", fmt.Errorf("salesforce: store state: %w", err)
	}
	return s.client.AuthURL(state, challenge), nil
}

// Complete finishes the handshake: it consumes state (recovering its PKCE
// verifier), exchanges code for tokens, and stores the connection encrypted.
func (s *Service) Complete(ctx context.Context, pool *pgxpool.Pool, userID, code, state string) (Status, error) {
	if !s.client.cfg.Configured() {
		return Status{}, ErrNotConfigured
	}
	if s.cipher == nil {
		return Status{}, ErrCipherUnavailable
	}
	var verifier string
	err := pool.QueryRow(ctx, `
		DELETE FROM sf_oauth_state WHERE state_hash = $1 AND user_id = $2 AND expires_at > $3
		RETURNING pkce_verifier`, hashState(state), userID, s.now()).Scan(&verifier)
	if errors.Is(err, pgx.ErrNoRows) {
		return Status{}, ErrInvalidState
	}
	if err != nil {
		return Status{}, fmt.Errorf("salesforce: consume state: %w", err)
	}
	tok, err := s.client.Exchange(ctx, code, verifier)
	if err != nil {
		return Status{}, err
	}
	accessEnc, err := s.cipher.Encrypt(tok.AccessToken)
	if err != nil {
		return Status{}, fmt.Errorf("salesforce: encrypt access token: %w", err)
	}
	refreshEnc, err := s.cipher.Encrypt(tok.RefreshToken)
	if err != nil {
		return Status{}, fmt.Errorf("salesforce: encrypt refresh token: %w", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO sf_connection (id, org_id, user_id, instance_url, scopes, access_token_enc, refresh_token_enc,
			access_expires_at, connected_by, connected_at, updated_at)
		VALUES (1, $1, $2, $3, $4, $5, $6, $7, $8, $9, $9)
		ON CONFLICT (id) DO UPDATE SET org_id = EXCLUDED.org_id, user_id = EXCLUDED.user_id,
			instance_url = EXCLUDED.instance_url, scopes = EXCLUDED.scopes,
			access_token_enc = EXCLUDED.access_token_enc, refresh_token_enc = EXCLUDED.refresh_token_enc,
			access_expires_at = EXCLUDED.access_expires_at, connected_by = EXCLUDED.connected_by,
			connected_at = EXCLUDED.connected_at, updated_at = EXCLUDED.updated_at,
			lost_at = NULL, app_refused_at = NULL, checked_at = EXCLUDED.updated_at,
			-- Signing in again to the same org carries on where the last pull stopped.
			import_since = CASE WHEN sf_connection.org_id = EXCLUDED.org_id THEN sf_connection.import_since ELSE EXCLUDED.connected_at END,
			pull_cursor = CASE WHEN sf_connection.org_id = EXCLUDED.org_id THEN sf_connection.pull_cursor END`,
		tok.OrgID, tok.UserID, tok.InstanceURL, strings.Join(tok.Scopes, " "), accessEnc, refreshEnc,
		tok.AccessExpiresAt, userID, s.now()); err != nil {
		return Status{}, fmt.Errorf("salesforce: save connection: %w", err)
	}
	return s.Status(ctx, pool)
}

// Disconnect revokes the refresh token at Salesforce (best effort) and deletes
// the local connection. It reports whether the revoke succeeded; a failed revoke
// never blocks the local disconnect.
func (s *Service) Disconnect(ctx context.Context, pool *pgxpool.Pool) (revoked bool, err error) {
	var refreshEnc, instanceURL string
	err = pool.QueryRow(ctx, `SELECT refresh_token_enc, instance_url FROM sf_connection WHERE id = 1`).Scan(&refreshEnc, &instanceURL)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrNotConnected
	}
	if err != nil {
		return false, fmt.Errorf("salesforce: load connection: %w", err)
	}
	if s.cipher != nil {
		if rt, derr := s.cipher.Decrypt(refreshEnc); derr == nil {
			if rerr := s.client.Revoke(ctx, instanceURL, rt); rerr != nil {
				slog.Warn("salesforce revoke failed; disconnecting locally anyway", "err", rerr)
			} else {
				revoked = true
			}
		} else {
			slog.Warn("salesforce refresh token undecryptable; disconnecting locally anyway", "err", derr)
		}
	}
	if _, err := pool.Exec(ctx, `DELETE FROM sf_connection WHERE id = 1`); err != nil {
		return revoked, fmt.Errorf("salesforce: delete connection: %w", err)
	}
	return revoked, nil
}

// Check makes a live read through the normal token path, proving the stored
// connection still works end to end.
func (s *Service) Check(ctx context.Context, pool *pgxpool.Pool) error {
	token, instanceURL, err := s.accessToken(ctx, pool, false)
	if err != nil {
		return err
	}
	body, status, err := s.client.Get(ctx, instanceURL, token, checkPath)
	if err != nil {
		return err
	}
	if status == http.StatusUnauthorized {
		// The token may have expired or been revoked since we cached it; one forced refresh.
		if token, instanceURL, err = s.accessToken(ctx, pool, true); err != nil {
			return err
		}
		if body, status, err = s.client.Get(ctx, instanceURL, token, checkPath); err != nil {
			return err
		}
	}
	if status != http.StatusOK {
		return newAPIError(status, body)
	}
	return nil
}

// AccessToken returns a usable access token and the org's instance URL,
// refreshing (and persisting the possibly-rotated tokens) under a row lock so
// two concurrent callers cannot both refresh at once.
func (s *Service) AccessToken(ctx context.Context, pool *pgxpool.Pool) (token, instanceURL string, err error) {
	return s.accessToken(ctx, pool, false)
}

// lockedAccessToken is AccessToken without the lost-connection mark (see
// health.go); force skips the still-fresh shortcut and always
// refreshes (used after Salesforce answers 401 for a token we thought was valid).
func (s *Service) lockedAccessToken(ctx context.Context, pool *pgxpool.Pool, force bool) (token, instanceURL string, err error) {
	if s.cipher == nil {
		return "", "", ErrCipherUnavailable
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return "", "", fmt.Errorf("salesforce: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var accessEnc, refreshEnc string
	var accessExp time.Time
	err = tx.QueryRow(ctx, `
		SELECT instance_url, access_token_enc, refresh_token_enc, access_expires_at
		FROM sf_connection WHERE id = 1 FOR UPDATE`).Scan(&instanceURL, &accessEnc, &refreshEnc, &accessExp)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", ErrNotConnected
	}
	if err != nil {
		return "", "", fmt.Errorf("salesforce: lock connection: %w", err)
	}
	if !force && s.now().Add(refreshSkew).Before(accessExp) {
		token, err = s.cipher.Decrypt(accessEnc)
		if err != nil {
			return "", "", fmt.Errorf("salesforce: decrypt access token: %w", err)
		}
		return token, instanceURL, nil
	}
	rt, err := s.cipher.Decrypt(refreshEnc)
	if err != nil {
		return "", "", fmt.Errorf("salesforce: decrypt refresh token: %w", err)
	}
	tok, err := s.client.Refresh(ctx, rt)
	if err != nil {
		return "", "", err
	}
	if accessEnc, err = s.cipher.Encrypt(tok.AccessToken); err != nil {
		return "", "", fmt.Errorf("salesforce: encrypt access token: %w", err)
	}
	// The refresh token may have been rotated; re-encrypt and save it too.
	if refreshEnc, err = s.cipher.Encrypt(tok.RefreshToken); err != nil {
		return "", "", fmt.Errorf("salesforce: encrypt refresh token: %w", err)
	}
	if _, err = tx.Exec(ctx, `
		UPDATE sf_connection SET access_token_enc = $1, refresh_token_enc = $2, instance_url = $3,
			access_expires_at = $4, updated_at = $5 WHERE id = 1`,
		accessEnc, refreshEnc, tok.InstanceURL, tok.AccessExpiresAt, s.now()); err != nil {
		return "", "", fmt.Errorf("salesforce: save refreshed token: %w", err)
	}
	if err = tx.Commit(ctx); err != nil {
		return "", "", fmt.Errorf("salesforce: commit refreshed token: %w", err)
	}
	return tok.AccessToken, tok.InstanceURL, nil
}
