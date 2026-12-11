package hubspot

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
	"sync"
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
var ErrCipherUnavailable = errors.New("hubspot: secret encryption is not configured")

// ErrInvalidState means the OAuth state is unknown, expired, already used, or
// was started by a different user.
var ErrInvalidState = errors.New("hubspot: invalid or expired authorization state")

// Status is what the UI shows for a tenant's connection.
type Status struct {
	Configured  bool       `json:"configured"`
	Connected   bool       `json:"connected"`
	HubID       int64      `json:"hubId,omitempty"`
	HubDomain   string     `json:"hubDomain,omitempty"`
	Scopes      []string   `json:"scopes,omitempty"`
	ConnectedAt *time.Time `json:"connectedAt,omitempty"`
	ConnectedBy string     `json:"connectedBy,omitempty"`

	// AutoSync pushes leads, prospects and customers shortly after they change.
	AutoSync bool `json:"autoSync"`

	// MissingScopes are scopes StoneSuite now asks for that this connection was
	// not granted (it was made before they were added); reconnecting grants them.
	MissingScopes []string `json:"missingScopes,omitempty"`

	// LostAt is when the provider first refused this connection — the tenant
	// removed StoneSuite on the provider's side, or the grant expired. Connected
	// stays true (the row is still here) but nothing syncs until a reconnect.
	LostAt *time.Time `json:"lostAt,omitempty"`
	// AppRefusedAt is when the provider first refused StoneSuite's own app (it was
	// deleted, or its client secret rotated without the new one reaching our
	// config). Reconnecting cannot fix that; it clears once a check works again.
	AppRefusedAt *time.Time `json:"appRefusedAt,omitempty"`
}

// missingScopes lists the hubScopes not in granted. An empty grant list (HubSpot
// did not report scopes) is not treated as missing everything.
func missingScopes(granted []string) []string {
	if len(granted) == 0 {
		return nil
	}
	have := make(map[string]bool, len(granted))
	for _, s := range granted {
		have[s] = true
	}
	var out []string
	for _, s := range hubScopes {
		if !have[s] {
			out = append(out, s)
		}
	}
	return out
}

// Service owns connection state for tenant databases.
type Service struct {
	client *Client
	cipher *secret.Cipher // nil when SECRET_ENCRYPTION_KEY is unset; connecting fails closed
	now    func() time.Time

	// customReady remembers, per hub id, that the StoneSuite property group and
	// fields exist there, so each run does not re-create them.
	customReady sync.Map

	// customerPulled / recordPulled: see WithPulledHooks; may be nil.
	customerPulled, recordPulled func(pool *pgxpool.Pool)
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
		SELECT c.hub_id, c.hub_domain, c.scopes, c.connected_at, u.email, c.auto_sync, c.lost_at, c.app_refused_at
		FROM hs_connection c LEFT JOIN users u ON u.id = c.connected_by
		WHERE c.id = 1`).Scan(&st.HubID, &st.HubDomain, &scopes, &connAt, &by, &st.AutoSync, &st.LostAt, &st.AppRefusedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return st, nil
	}
	if err != nil {
		return st, fmt.Errorf("hubspot: load status: %w", err)
	}
	st.Connected = true
	st.ConnectedAt = &connAt
	if scopes != "" {
		st.Scopes = strings.Fields(scopes)
		st.MissingScopes = missingScopes(st.Scopes)
	}
	if by != nil {
		st.ConnectedBy = *by
	}
	return st, nil
}

// Start records a single-use state bound to userID and returns the HubSpot consent URL.
func (s *Service) Start(ctx context.Context, pool *pgxpool.Pool, userID string) (string, error) {
	if !s.client.cfg.Configured() {
		return "", ErrNotConfigured
	}
	if s.cipher == nil {
		return "", ErrCipherUnavailable
	}
	raw := make([]byte, stateBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("hubspot: generate state: %w", err)
	}
	state := base64.RawURLEncoding.EncodeToString(raw)
	now := s.now()
	if _, err := pool.Exec(ctx, `DELETE FROM hs_oauth_state WHERE expires_at < $1`, now); err != nil {
		return "", fmt.Errorf("hubspot: purge expired states: %w", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO hs_oauth_state (state_hash, user_id, expires_at) VALUES ($1, $2, $3)`,
		hashState(state), userID, now.Add(stateTTL)); err != nil {
		return "", fmt.Errorf("hubspot: store state: %w", err)
	}
	return s.client.AuthURL(state), nil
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
	var consumed int
	err := pool.QueryRow(ctx, `
		DELETE FROM hs_oauth_state WHERE state_hash = $1 AND user_id = $2 AND expires_at > $3
		RETURNING 1`, hashState(state), userID, s.now()).Scan(&consumed)
	if errors.Is(err, pgx.ErrNoRows) {
		return Status{}, ErrInvalidState
	}
	if err != nil {
		return Status{}, fmt.Errorf("hubspot: consume state: %w", err)
	}
	tok, err := s.client.Exchange(ctx, code)
	if err != nil {
		return Status{}, err
	}
	accessEnc, err := s.cipher.Encrypt(tok.AccessToken)
	if err != nil {
		return Status{}, fmt.Errorf("hubspot: encrypt access token: %w", err)
	}
	refreshEnc, err := s.cipher.Encrypt(tok.RefreshToken)
	if err != nil {
		return Status{}, fmt.Errorf("hubspot: encrypt refresh token: %w", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO hs_connection (id, hub_id, hub_domain, scopes, access_token_enc, refresh_token_enc,
			access_expires_at, connected_by, connected_at, updated_at)
		VALUES (1, $1, $2, $3, $4, $5, $6, $7, $8, $8)
		ON CONFLICT (id) DO UPDATE SET hub_id = EXCLUDED.hub_id, hub_domain = EXCLUDED.hub_domain,
			scopes = EXCLUDED.scopes, access_token_enc = EXCLUDED.access_token_enc,
			refresh_token_enc = EXCLUDED.refresh_token_enc, access_expires_at = EXCLUDED.access_expires_at,
			connected_by = EXCLUDED.connected_by, connected_at = EXCLUDED.connected_at,
			updated_at = EXCLUDED.updated_at, lost_at = NULL, app_refused_at = NULL, checked_at = EXCLUDED.updated_at`,
		tok.HubID, tok.HubDomain, strings.Join(tok.Scopes, " "), accessEnc, refreshEnc,
		tok.AccessExpiresAt, userID, s.now()); err != nil {
		return Status{}, fmt.Errorf("hubspot: save connection: %w", err)
	}
	return s.Status(ctx, pool)
}

// Disconnect revokes the refresh token at HubSpot (best effort) and deletes the
// local connection. It reports whether the revoke succeeded; a failed revoke
// never blocks the local disconnect.
func (s *Service) Disconnect(ctx context.Context, pool *pgxpool.Pool) (revoked bool, err error) {
	var refreshEnc string
	err = pool.QueryRow(ctx, `SELECT refresh_token_enc FROM hs_connection WHERE id = 1`).Scan(&refreshEnc)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrNotConnected
	}
	if err != nil {
		return false, fmt.Errorf("hubspot: load connection: %w", err)
	}
	if s.cipher != nil {
		if rt, derr := s.cipher.Decrypt(refreshEnc); derr == nil {
			if rerr := s.client.Revoke(ctx, rt); rerr != nil {
				slog.Warn("hubspot revoke failed; disconnecting locally anyway", "err", rerr)
			} else {
				revoked = true
			}
		} else {
			slog.Warn("hubspot refresh token undecryptable; disconnecting locally anyway", "err", derr)
		}
	}
	if _, err := pool.Exec(ctx, `DELETE FROM hs_connection WHERE id = 1`); err != nil {
		return revoked, fmt.Errorf("hubspot: delete connection: %w", err)
	}
	return revoked, nil
}

// Check proves the stored connection still works end to end: it gets a fresh access
// token, then makes a live read. The cached token is not trusted, because HubSpot
// keeps honouring it for up to 30 minutes after the app is uninstalled; only the
// refresh is refused at once, so refreshing is what notices an uninstall.
func (s *Service) Check(ctx context.Context, pool *pgxpool.Pool) error {
	token, _, err := s.accessToken(ctx, pool, true)
	if err != nil {
		return err
	}
	body, status, err := s.client.Get(ctx, token, checkPath)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return &APIError{Status: status, Body: truncate(string(body))}
	}
	return nil
}

// AccessToken returns a usable access token and the hub id, refreshing (and
// persisting the new access token) under a row lock so two concurrent callers
// cannot both refresh at once.
func (s *Service) AccessToken(ctx context.Context, pool *pgxpool.Pool) (token string, hubID int64, err error) {
	return s.accessToken(ctx, pool, false)
}

// lockedAccessToken is AccessToken without the lost-connection mark (see
// health.go); force skips the still-valid shortcut and always
// refreshes (used after HubSpot answers 401 for a token we thought was valid).
func (s *Service) lockedAccessToken(ctx context.Context, pool *pgxpool.Pool, force bool) (token string, hubID int64, err error) {
	if s.cipher == nil {
		return "", 0, ErrCipherUnavailable
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return "", 0, fmt.Errorf("hubspot: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var accessEnc, refreshEnc string
	var accessExp time.Time
	err = tx.QueryRow(ctx, `
		SELECT hub_id, access_token_enc, refresh_token_enc, access_expires_at
		FROM hs_connection WHERE id = 1 FOR UPDATE`).Scan(&hubID, &accessEnc, &refreshEnc, &accessExp)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", 0, ErrNotConnected
	}
	if err != nil {
		return "", 0, fmt.Errorf("hubspot: lock connection: %w", err)
	}
	if !force && s.now().Add(refreshSkew).Before(accessExp) {
		token, err = s.cipher.Decrypt(accessEnc)
		if err != nil {
			return "", 0, fmt.Errorf("hubspot: decrypt access token: %w", err)
		}
		return token, hubID, nil
	}
	rt, err := s.cipher.Decrypt(refreshEnc)
	if err != nil {
		return "", 0, fmt.Errorf("hubspot: decrypt refresh token: %w", err)
	}
	tok, err := s.client.Refresh(ctx, rt)
	if err != nil {
		return "", 0, err
	}
	if accessEnc, err = s.cipher.Encrypt(tok.AccessToken); err != nil {
		return "", 0, fmt.Errorf("hubspot: encrypt access token: %w", err)
	}
	if _, err = tx.Exec(ctx, `
		UPDATE hs_connection SET access_token_enc = $1, access_expires_at = $2, updated_at = $3 WHERE id = 1`,
		accessEnc, tok.AccessExpiresAt, s.now()); err != nil {
		return "", 0, fmt.Errorf("hubspot: save refreshed token: %w", err)
	}
	if err = tx.Commit(ctx); err != nil {
		return "", 0, fmt.Errorf("hubspot: commit refreshed token: %w", err)
	}
	return tok.AccessToken, hubID, nil
}
