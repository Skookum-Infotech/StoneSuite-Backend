// Package hubspot connects a tenant to its HubSpot account: the OAuth 2.0
// authorization-code handshake, encrypted token storage with refresh, and a live
// call that proves a connection works, the push of StoneSuite leads, prospects and
// customers to HubSpot contacts and companies (sync.go), and the pull of contact
// edits made in HubSpot (pull.go), found by webhook (webhook.go) or by asking (poll.go).
//
// The HubSpot app itself (redirect URLs, scopes) is defined in
// integrations/hubspot/src/app/app-hsmeta.json and uploaded with `hs project upload`;
// hubScopes below must stay in step with its requiredScopes.
package hubspot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"stonesuite-backend/connhealth"
)

const (
	authEndpoint = "https://app.hubspot.com/oauth/authorize"
	apiBase      = "https://api.hubapi.com"
	tokenPath    = "/oauth/v3/token"

	// introspectPath returns the hub id/domain of a token; used only when the
	// token response itself does not carry them.
	introspectPath = "/oauth/v3/token/introspect"

	// refreshTokenPath is the delete-a-refresh-token route used on disconnect.
	refreshTokenPath = "/oauth/v1/refresh-tokens/"

	// checkPath is a cheap read that needs only the contacts scope we always hold.
	checkPath = "/crm/v3/objects/contacts?limit=1"

	// httpTimeout bounds every call to HubSpot.
	httpTimeout = 20 * time.Second

	// maxResponseBytes caps how much of a HubSpot response is read.
	maxResponseBytes = 1 << 20
)

// hubScopes are the scopes StoneSuite asks for at consent. Keep in step with
// integrations/hubspot/src/app/app-hsmeta.json (auth.requiredScopes).
var hubScopes = []string{
	"oauth",
	"crm.objects.contacts.read",
	"crm.objects.contacts.write",
	"crm.objects.companies.read",
	"crm.objects.companies.write",
	"crm.schemas.contacts.read",
	"crm.schemas.contacts.write", // creates the StoneSuite property group and fields
	"crm.schemas.companies.read",
	"crm.schemas.companies.write",
}

var (
	// ErrNotConfigured means the HUBSPOT_* credentials are unset.
	ErrNotConfigured = errors.New("hubspot: integration is not configured on this server")
	// ErrNotConnected means the tenant has no HubSpot connection.
	ErrNotConnected = errors.New("hubspot: not connected")
	// ErrReauthRequired means HubSpot rejected the refresh token (app uninstalled or
	// token revoked); the user must reconnect.
	ErrReauthRequired = errors.New("hubspot: connection expired, reconnect required")
)

// Config is the server-wide HubSpot app credentials.
type Config struct {
	ClientID     string
	ClientSecret string
	RedirectURI  string // must match a redirect URL registered in app-hsmeta.json
}

// Configured reports whether the credentials needed to start OAuth are present.
func (c Config) Configured() bool {
	return c.ClientID != "" && c.ClientSecret != "" && c.RedirectURI != ""
}

// Tokens is one OAuth token pair with the access token's absolute expiry. HubSpot
// refresh tokens do not expire and are not rotated on refresh.
type Tokens struct {
	AccessToken     string
	RefreshToken    string
	AccessExpiresAt time.Time
	HubID           int64
	HubDomain       string
	Scopes          []string
}

// Client talks to HubSpot. Endpoints are fields so tests can point at httptest.
type Client struct {
	cfg     Config
	http    *http.Client
	authURL string
	apiBase string
	now     func() time.Time
}

// NewClient builds a Client for cfg.
func NewClient(cfg Config) *Client {
	return &Client{cfg: cfg, http: &http.Client{Timeout: httpTimeout}, authURL: authEndpoint, apiBase: apiBase, now: time.Now}
}

// AuthURL is the HubSpot consent URL the browser is sent to.
func (c *Client) AuthURL(state string) string {
	q := url.Values{}
	q.Set("client_id", c.cfg.ClientID)
	q.Set("redirect_uri", c.cfg.RedirectURI)
	q.Set("scope", strings.Join(hubScopes, " "))
	q.Set("state", state)
	return c.authURL + "?" + q.Encode()
}

type tokenResponse struct {
	AccessToken  string   `json:"access_token"`
	RefreshToken string   `json:"refresh_token"`
	ExpiresIn    int64    `json:"expires_in"`
	HubID        int64    `json:"hub_id"`
	HubDomain    string   `json:"hub_domain"`
	Scopes       []string `json:"scopes"`
}

// Exchange trades an authorization code for tokens and resolves the hub it belongs to.
func (c *Client) Exchange(ctx context.Context, code string) (Tokens, error) {
	form := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {c.cfg.RedirectURI}}
	tok, err := c.token(ctx, form, "")
	if err != nil {
		return Tokens{}, err
	}
	if tok.HubID == 0 {
		hubID, domain, err := c.introspect(ctx, tok.AccessToken)
		if err != nil {
			return Tokens{}, fmt.Errorf("resolve hub: %w", err)
		}
		tok.HubID, tok.HubDomain = hubID, domain
	}
	return tok, nil
}

// Refresh trades a refresh token for a new access token. HubSpot keeps the refresh
// token as is, so the one passed in stays valid.
func (c *Client) Refresh(ctx context.Context, refreshToken string) (Tokens, error) {
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refreshToken}}
	return c.token(ctx, form, refreshToken)
}

// token posts a grant. fallbackRefresh is kept when the response omits a new refresh token.
func (c *Client) token(ctx context.Context, form url.Values, fallbackRefresh string) (Tokens, error) {
	form.Set("client_id", c.cfg.ClientID)
	form.Set("client_secret", c.cfg.ClientSecret)
	body, status, err := c.post(ctx, tokenPath, form)
	if err != nil {
		return Tokens{}, err
	}
	// A refused app is ours to fix; a refused grant means the user must reconnect;
	// anything else is transient.
	if form.Get("grant_type") == "refresh_token" && connhealth.RefusesApp(status, body) {
		return Tokens{}, fmt.Errorf("hubspot: %w: %w (status %d)", connhealth.ErrAppRefused, ErrReauthRequired, status)
	}
	if status == http.StatusBadRequest || status == http.StatusUnauthorized || status == http.StatusForbidden {
		if form.Get("grant_type") == "refresh_token" {
			return Tokens{}, ErrReauthRequired
		}
		return Tokens{}, fmt.Errorf("hubspot: authorization code was refused (status %d)", status)
	}
	var tr tokenResponse
	if jerr := json.Unmarshal(body, &tr); jerr != nil && status == http.StatusOK {
		return Tokens{}, fmt.Errorf("hubspot: decode token response: %w", jerr)
	}
	if tr.RefreshToken == "" {
		tr.RefreshToken = fallbackRefresh
	}
	if status != http.StatusOK || tr.AccessToken == "" || tr.RefreshToken == "" {
		return Tokens{}, fmt.Errorf("hubspot: token endpoint returned status %d", status)
	}
	return Tokens{
		AccessToken:     tr.AccessToken,
		RefreshToken:    tr.RefreshToken,
		AccessExpiresAt: c.now().Add(time.Duration(max(tr.ExpiresIn, 0)) * time.Second),
		HubID:           tr.HubID,
		HubDomain:       tr.HubDomain,
		Scopes:          tr.Scopes,
	}, nil
}

// introspect looks up which hub an access token was issued for.
func (c *Client) introspect(ctx context.Context, accessToken string) (hubID int64, domain string, err error) {
	form := url.Values{
		"client_id": {c.cfg.ClientID}, "client_secret": {c.cfg.ClientSecret},
		"token_type_hint": {"access_token"}, "token": {accessToken},
	}
	body, status, err := c.post(ctx, introspectPath, form)
	if err != nil {
		return 0, "", err
	}
	if status != http.StatusOK {
		return 0, "", fmt.Errorf("hubspot: token introspection returned status %d", status)
	}
	var out struct {
		HubID     int64  `json:"hub_id"`
		HubDomain string `json:"hub_domain"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return 0, "", fmt.Errorf("hubspot: decode token introspection: %w", err)
	}
	if out.HubID == 0 {
		return 0, "", errors.New("hubspot: token introspection returned no hub id")
	}
	return out.HubID, out.HubDomain, nil
}

// Revoke deletes a refresh token at HubSpot, which uninstalls the app for that account.
func (c *Client) Revoke(ctx context.Context, refreshToken string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.apiBase+refreshTokenPath+url.PathEscape(refreshToken), nil)
	if err != nil {
		return fmt.Errorf("hubspot: build revoke request: %w", err)
	}
	_, status, err := c.do(req)
	if err != nil {
		return err
	}
	if status != http.StatusNoContent && status != http.StatusOK {
		return fmt.Errorf("hubspot: revoke returned status %d", status)
	}
	return nil
}

// Get makes an authenticated GET against the HubSpot API and returns the body.
// A 401 is returned as status so the caller can refresh and retry.
func (c *Client) Get(ctx context.Context, accessToken, path string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.apiBase+path, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("hubspot: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")
	return c.do(req)
}

// send makes an authenticated JSON call against the HubSpot API. payload may be nil.
// The status is returned as is so the caller decides about 401 and 429.
func (c *Client) send(ctx context.Context, accessToken, method, path string, payload []byte) ([]byte, int, error) {
	var body io.Reader
	if payload != nil {
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.apiBase+path, body)
	if err != nil {
		return nil, 0, fmt.Errorf("hubspot: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return c.do(req)
}

func (c *Client) post(ctx context.Context, path string, form url.Values) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiBase+path, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, 0, fmt.Errorf("hubspot: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	return c.do(req)
}

func (c *Client) do(req *http.Request) ([]byte, int, error) {
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("hubspot: request %s: %w", req.URL.Host, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, 0, fmt.Errorf("hubspot: read response: %w", err)
	}
	return body, resp.StatusCode, nil
}
