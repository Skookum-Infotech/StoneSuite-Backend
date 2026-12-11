// Package quickbooks connects a tenant to its QuickBooks Online company: the
// Intuit OAuth 2.0 handshake, encrypted token storage with refresh, and the
// CompanyInfo call that proves a connection works. Sync of business documents
// builds on AccessToken and lives in later steps.
package quickbooks

import (
	"context"
	"encoding/base64"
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

// Environment names accepted by Config.Environment.
const (
	EnvSandbox    = "sandbox"
	EnvProduction = "production"
)

const (
	authEndpoint   = "https://appcenter.intuit.com/connect/oauth2"
	tokenEndpoint  = "https://oauth.platform.intuit.com/oauth2/v1/tokens/bearer"
	revokeEndpoint = "https://developer.api.intuit.com/v2/oauth2/tokens/revoke"
	apiSandbox     = "https://sandbox-quickbooks.api.intuit.com"
	apiProduction  = "https://quickbooks.api.intuit.com"

	// accountingScope is the only scope StoneSuite asks for.
	accountingScope = "com.intuit.quickbooks.accounting"
	// minorVersion pins the QBO API minor version for every call.
	minorVersion = "75"
	// httpTimeout bounds every call to Intuit.
	httpTimeout = 20 * time.Second
	// maxResponseBytes caps how much of an Intuit response is read.
	maxResponseBytes = 1 << 20
)

var (
	// ErrNotConfigured means the QBO_* credentials are unset.
	ErrNotConfigured = errors.New("quickbooks: integration is not configured on this server")
	// ErrNotConnected means the tenant has no QuickBooks connection.
	ErrNotConnected = errors.New("quickbooks: not connected")
	// ErrReauthRequired means Intuit rejected the refresh token; the user must reconnect.
	ErrReauthRequired = errors.New("quickbooks: connection expired, reconnect required")
)

// Config is the server-wide Intuit app credentials.
type Config struct {
	ClientID     string
	ClientSecret string
	Environment  string // EnvSandbox or EnvProduction
	RedirectURI  string // must match a redirect URI registered on the Intuit app
	// WebhookVerifierToken signs Intuit's data-change notifications. Empty means
	// webhooks are off: QuickBooks changes are then only noticed by a sync.
	WebhookVerifierToken string
}

// Configured reports whether the credentials needed to start OAuth are present.
func (c Config) Configured() bool {
	return c.ClientID != "" && c.ClientSecret != "" && c.RedirectURI != ""
}

// Tokens is one OAuth token pair with absolute expiry times.
type Tokens struct {
	AccessToken      string
	RefreshToken     string
	AccessExpiresAt  time.Time
	RefreshExpiresAt time.Time
}

// CompanyInfo is the subset of QBO's CompanyInfo the UI shows.
type CompanyInfo struct {
	CompanyName string `json:"CompanyName"`
	LegalName   string `json:"LegalName"`
	Country     string `json:"Country"`
}

// Client talks to Intuit. Endpoints are fields so tests can point at httptest.
type Client struct {
	cfg       Config
	http      *http.Client
	authURL   string
	tokenURL  string
	revokeURL string
	apiBase   string
	now       func() time.Time
	// wait overrides the retry sleep in tests; nil uses a real timer.
	wait func(ctx context.Context, d time.Duration) error
}

// NewClient builds a Client for cfg, selecting the API host from cfg.Environment.
func NewClient(cfg Config) *Client {
	base := apiSandbox
	if cfg.Environment == EnvProduction {
		base = apiProduction
	}
	return &Client{
		cfg: cfg, http: &http.Client{Timeout: httpTimeout},
		authURL: authEndpoint, tokenURL: tokenEndpoint, revokeURL: revokeEndpoint,
		apiBase: base, now: time.Now,
	}
}

// AuthURL is the Intuit consent URL the browser is sent to.
func (c *Client) AuthURL(state string) string {
	q := url.Values{}
	q.Set("client_id", c.cfg.ClientID)
	q.Set("scope", accountingScope)
	q.Set("redirect_uri", c.cfg.RedirectURI)
	q.Set("response_type", "code")
	q.Set("state", state)
	return c.authURL + "?" + q.Encode()
}

type tokenResponse struct {
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token"`
	ExpiresIn        int64  `json:"expires_in"`
	RefreshExpiresIn int64  `json:"x_refresh_token_expires_in"`
	Error            string `json:"error"`
}

func (c *Client) basicAuth() string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(c.cfg.ClientID+":"+c.cfg.ClientSecret))
}

// Exchange trades an authorization code for tokens.
func (c *Client) Exchange(ctx context.Context, code string) (Tokens, error) {
	form := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {c.cfg.RedirectURI}}
	return c.token(ctx, form)
}

// Refresh trades a refresh token for a new pair. Intuit rotates the refresh
// token, so the returned one must replace the stored one.
func (c *Client) Refresh(ctx context.Context, refreshToken string) (Tokens, error) {
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refreshToken}}
	return c.token(ctx, form)
}

func (c *Client) token(ctx context.Context, form url.Values) (Tokens, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return Tokens{}, fmt.Errorf("quickbooks: build token request: %w", err)
	}
	req.Header.Set("Authorization", c.basicAuth())
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	body, status, err := c.do(req)
	if err != nil {
		return Tokens{}, err
	}
	var tr tokenResponse
	if jerr := json.Unmarshal(body, &tr); jerr != nil && status == http.StatusOK {
		return Tokens{}, fmt.Errorf("quickbooks: decode token response: %w", jerr)
	}
	// A refused app (invalid_client) is ours to fix; a refused grant means the user
	// must reconnect.
	if form.Get("grant_type") == "refresh_token" && connhealth.RefusesApp(status, body) {
		return Tokens{}, fmt.Errorf("quickbooks: %w: %w (status %d)", connhealth.ErrAppRefused, ErrReauthRequired, status)
	}
	if status == http.StatusBadRequest && tr.Error == "invalid_grant" {
		return Tokens{}, ErrReauthRequired
	}
	if status != http.StatusOK || tr.AccessToken == "" || tr.RefreshToken == "" {
		return Tokens{}, fmt.Errorf("quickbooks: token endpoint returned status %d", status)
	}
	now := c.now()
	return Tokens{
		AccessToken: tr.AccessToken, RefreshToken: tr.RefreshToken,
		AccessExpiresAt:  now.Add(time.Duration(tr.ExpiresIn) * time.Second),
		RefreshExpiresAt: now.Add(time.Duration(tr.RefreshExpiresIn) * time.Second),
	}, nil
}

// Revoke invalidates a refresh token at Intuit.
func (c *Client) Revoke(ctx context.Context, refreshToken string) error {
	payload, err := json.Marshal(map[string]string{"token": refreshToken})
	if err != nil {
		return fmt.Errorf("quickbooks: marshal revoke body: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.revokeURL, strings.NewReader(string(payload)))
	if err != nil {
		return fmt.Errorf("quickbooks: build revoke request: %w", err)
	}
	req.Header.Set("Authorization", c.basicAuth())
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	_, status, err := c.do(req)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("quickbooks: revoke returned status %d", status)
	}
	return nil
}

// CompanyInfo fetches the connected company's profile, proving the tokens work.
func (c *Client) CompanyInfo(ctx context.Context, realmID, accessToken string) (CompanyInfo, error) {
	u := fmt.Sprintf("%s/v3/company/%s/companyinfo/%s?minorversion=%s",
		c.apiBase, url.PathEscape(realmID), url.PathEscape(realmID), minorVersion)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return CompanyInfo{}, fmt.Errorf("quickbooks: build companyinfo request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")
	body, status, err := c.do(req)
	if err != nil {
		return CompanyInfo{}, err
	}
	if status != http.StatusOK {
		return CompanyInfo{}, fmt.Errorf("quickbooks: companyinfo returned status %d", status)
	}
	var out struct {
		CompanyInfo CompanyInfo `json:"CompanyInfo"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return CompanyInfo{}, fmt.Errorf("quickbooks: decode companyinfo: %w", err)
	}
	return out.CompanyInfo, nil
}

func (c *Client) do(req *http.Request) ([]byte, int, error) {
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("quickbooks: request %s: %w", req.URL.Host, err)
	}
	body, err := readBody(resp)
	if err != nil {
		return nil, 0, err
	}
	return body, resp.StatusCode, nil
}

// readBody reads and closes resp.Body, capped at maxResponseBytes.
func readBody(resp *http.Response) ([]byte, error) {
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("quickbooks: read response: %w", err)
	}
	return body, nil
}
