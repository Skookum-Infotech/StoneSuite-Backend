// Package ramp connects a tenant to its Ramp business and keeps accounts payable
// in step: vendors and approved vendor bills go to Ramp (bills as drafts, so no
// money moves by itself), bills made in Ramp come in with Ramp's status, and
// payments Ramp makes settle the StoneSuite bill.
//
// The Ramp app itself is created by hand in Ramp's Developer Console. rampScopes
// below must stay in step with the scopes enabled on that app.
package ramp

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

// Environments a Ramp app belongs to. A sandbox app's keys work only in the sandbox.
const (
	EnvSandbox    = "sandbox"
	EnvProduction = "production"
)

const (
	sandboxAPI     = "https://demo-api.ramp.com"
	sandboxAuth    = "https://demo.ramp.com/v1/authorize"
	productionAPI  = "https://api.ramp.com"
	productionAuth = "https://app.ramp.com/v1/authorize"

	apiPrefix  = "/developer/v1"
	tokenPath  = apiPrefix + "/token"
	revokePath = tokenPath + "/revoke"

	httpTimeout      = 20 * time.Second
	maxResponseBytes = 16 << 20
	maxErrorBody     = 300
	// defaultTokenLife is assumed when Ramp does not say how long a token lasts.
	defaultTokenLife = time.Hour
)

// rampScopes are the scopes StoneSuite asks for at consent.
var rampScopes = []string{"business:read", "entities:read", "users:read", "vendors:read", "vendors:write", "bills:read", "bills:write"}

var (
	// ErrNotConfigured means the RAMP_* credentials are unset.
	ErrNotConfigured = errors.New("ramp: integration is not configured on this server")
	// ErrNotConnected means the tenant has no Ramp connection.
	ErrNotConnected = errors.New("ramp: not connected")
	// ErrReauthRequired means Ramp rejected the refresh token; the user must reconnect.
	ErrReauthRequired = errors.New("ramp: connection expired, reconnect required")
)

// Config is the server-wide Ramp app credentials.
type Config struct {
	ClientID     string
	ClientSecret string
	RedirectURI  string // must match a redirect URI on the Ramp app
	Environment  string // EnvProduction, anything else is the sandbox
	// WebhookBaseURL is this backend's public HTTPS address, which Ramp posts events
	// to. Without one (local dev) no webhook is set up.
	WebhookBaseURL string
}

// Configured reports whether the credentials needed to start OAuth are present.
func (c Config) Configured() bool {
	return c.ClientID != "" && c.ClientSecret != "" && c.RedirectURI != ""
}

func (c Config) production() bool { return strings.EqualFold(c.Environment, EnvProduction) }

// APIError is a non-2xx answer from the Ramp API.
type APIError struct {
	Status int
	Body   string
}

// Error implements error. People read it in the activity list.
func (e *APIError) Error() string {
	msg := fmt.Sprintf("Ramp answered %d", e.Status)
	if e.Body != "" {
		msg += ": " + e.Body
	}
	return msg
}

// notFound reports whether err is Ramp saying the object no longer exists.
func notFound(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound
}

func newAPIError(status int, body []byte) *APIError {
	s := string(body)
	if len(s) > maxErrorBody {
		s = s[:maxErrorBody]
	}
	return &APIError{Status: status, Body: s}
}

// Tokens is the answer of the token endpoint.
type Tokens struct {
	AccessToken     string
	RefreshToken    string // empty on a refresh: Ramp keeps the original one
	AccessExpiresAt time.Time
	Scopes          []string
}

// Client talks to Ramp. base overrides the API host in tests.
type Client struct {
	cfg  Config
	http *http.Client
	now  func() time.Time
	base string
}

// NewClient builds a Client for cfg.
func NewClient(cfg Config) *Client {
	return &Client{cfg: cfg, http: &http.Client{Timeout: httpTimeout}, now: time.Now}
}

func (c *Client) apiBase() string {
	switch {
	case c.base != "":
		return c.base
	case c.cfg.production():
		return productionAPI
	default:
		return sandboxAPI
	}
}

// AuthURL is the Ramp consent page for one handshake.
func (c *Client) AuthURL(state string) string {
	authURL := sandboxAuth
	if c.cfg.production() {
		authURL = productionAuth
	}
	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", c.cfg.ClientID)
	q.Set("redirect_uri", c.cfg.RedirectURI)
	q.Set("scope", strings.Join(rampScopes, " "))
	q.Set("state", state)
	return authURL + "?" + q.Encode()
}

// Exchange trades an authorization code for tokens.
func (c *Client) Exchange(ctx context.Context, code string) (Tokens, error) {
	return c.token(ctx, url.Values{
		"grant_type":   {"authorization_code"},
		"code":         {code},
		"redirect_uri": {c.cfg.RedirectURI},
	})
}

// Refresh gets a new access token.
func (c *Client) Refresh(ctx context.Context, refreshToken string) (Tokens, error) {
	tok, err := c.token(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refreshToken}})
	var apiErr *APIError
	// A refused app (invalid_client) is ours to fix, not the tenant's.
	if errors.As(err, &apiErr) && connhealth.RefusesApp(apiErr.Status, []byte(apiErr.Body)) {
		return Tokens{}, fmt.Errorf("ramp: %w: %w (status %d)", connhealth.ErrAppRefused, ErrReauthRequired, apiErr.Status)
	}
	// DEVELOPER_7012 with "grant or refresh token is invalid": expired or revoked.
	if errors.As(err, &apiErr) && apiErr.Status == http.StatusBadRequest && strings.Contains(apiErr.Body, "refresh token") {
		return Tokens{}, ErrReauthRequired
	}
	return tok, err
}

// Revoke invalidates a token at Ramp.
func (c *Client) Revoke(ctx context.Context, token string) error {
	_, err := c.postForm(ctx, revokePath, url.Values{"token": {token}})
	return err
}

func (c *Client) postForm(ctx context.Context, path string, form url.Values) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiBase()+path, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("ramp: build request: %w", err)
	}
	req.SetBasicAuth(c.cfg.ClientID, c.cfg.ClientSecret)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	return c.send(req)
}

func (c *Client) token(ctx context.Context, form url.Values) (Tokens, error) {
	body, err := c.postForm(ctx, tokenPath, form)
	if err != nil {
		return Tokens{}, err
	}
	var out struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
		Scope        string `json:"scope"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return Tokens{}, fmt.Errorf("ramp: decode token response: %w", err)
	}
	if out.AccessToken == "" {
		return Tokens{}, errors.New("ramp: token response has no access token")
	}
	life := time.Duration(out.ExpiresIn) * time.Second
	if life <= 0 {
		life = defaultTokenLife
	}
	return Tokens{AccessToken: out.AccessToken, RefreshToken: out.RefreshToken,
		AccessExpiresAt: c.now().Add(life), Scopes: strings.Fields(out.Scope)}, nil
}

// Do makes one authenticated API call. in, when not nil, is sent as JSON.
func (c *Client) Do(ctx context.Context, token, method, path string, query url.Values, in any) ([]byte, error) {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return nil, fmt.Errorf("ramp: encode request: %w", err)
		}
		body = bytes.NewReader(raw)
	}
	u := c.apiBase() + apiPrefix + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, fmt.Errorf("ramp: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return c.send(req)
}

func (c *Client) send(req *http.Request) ([]byte, error) {
	res, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("ramp: %s %s: %w", req.Method, req.URL.Path, err)
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(res.Body, maxResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("ramp: read response: %w", err)
	}
	if res.StatusCode < http.StatusOK || res.StatusCode >= http.StatusMultipleChoices {
		return nil, newAPIError(res.StatusCode, body)
	}
	return body, nil
}
