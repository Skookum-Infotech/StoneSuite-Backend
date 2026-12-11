// Package salesforce connects a tenant to its Salesforce org: the OAuth 2.0
// authorization-code handshake (with PKCE, which the External Client App
// requires), encrypted token storage with refresh, and a live call that proves
// a connection works. Later steps add the push of StoneSuite leads, prospects
// and customers to Salesforce Leads/Accounts/Contacts and the pull of edits
// made in Salesforce.
//
// The Salesforce app itself (an External Client App, Setup > External Client
// App Manager) is created by hand in each org — Salesforce has no project-file
// upload like HubSpot's. sfScopes below must stay in step with the scopes
// chosen in that app's OAuth settings.
package salesforce

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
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

const (
	// authPath and tokenPath are both served from the org's login/My Domain host,
	// never from instance_url (that is only for API calls once connected).
	authPath  = "/services/oauth2/authorize"
	tokenPath = "/services/oauth2/token"
	// revokePath is served from instance_url; used to revoke the refresh token on disconnect.
	revokePath = "/services/oauth2/revoke"
	// checkPath is a cheap authenticated read used to prove a connection works.
	checkPath = "/services/data/v62.0/limits"

	// defaultLoginURL is used when the tenant org's own My Domain URL is not known
	// yet; Salesforce redirects a bare login.salesforce.com request to the right org.
	defaultLoginURL = "https://login.salesforce.com"

	// httpTimeout bounds every call to Salesforce.
	httpTimeout = 20 * time.Second

	// maxResponseBytes caps how much of a Salesforce response is read.
	maxResponseBytes = 16 << 20

	// pkceVerifierBytes is the entropy of the PKCE code verifier.
	pkceVerifierBytes = 32
)

// sfScopes are the scopes StoneSuite asks for at consent. Keep in step with the
// OAuth Scopes chosen on the External Client App in Setup.
var sfScopes = []string{"api", "refresh_token", "offline_access"}

var (
	// ErrNotConfigured means the SALESFORCE_* credentials are unset.
	ErrNotConfigured = errors.New("salesforce: integration is not configured on this server")
	// ErrNotConnected means the tenant has no Salesforce connection.
	ErrNotConnected = errors.New("salesforce: not connected")
	// ErrReauthRequired means Salesforce rejected the refresh token (app uninstalled,
	// token revoked, or its 30-day idle window lapsed); the user must reconnect.
	ErrReauthRequired = errors.New("salesforce: connection expired, reconnect required")
)

// Config is the server-wide Salesforce app credentials.
type Config struct {
	ClientID     string
	ClientSecret string
	RedirectURI  string // must match the Callback URL on the External Client App
	// LoginURL is where the OAuth handshake starts and where tokens are requested;
	// defaults to https://login.salesforce.com, which redirects to the right org.
	// A sandbox org instead uses https://test.salesforce.com.
	LoginURL string
}

// Configured reports whether the credentials needed to start OAuth are present.
func (c Config) Configured() bool {
	return c.ClientID != "" && c.ClientSecret != "" && c.RedirectURI != ""
}

func (c Config) loginURL() string {
	if c.LoginURL != "" {
		return strings.TrimRight(c.LoginURL, "/")
	}
	return defaultLoginURL
}

// Tokens is one OAuth token pair plus where this org's API lives.
type Tokens struct {
	AccessToken     string
	RefreshToken    string
	AccessExpiresAt time.Time
	// InstanceURL is where every API call for this org must go; it can change
	// between logins (an org moving instances) and is saved alongside the tokens.
	InstanceURL string
	// OrgID and UserID come from the token response's identity URL.
	OrgID  string
	UserID string
	Scopes []string
}

// Client talks to Salesforce. Endpoints are fields so tests can point at httptest.
type Client struct {
	cfg  Config
	http *http.Client
	now  func() time.Time
	// base overrides cfg.loginURL() for the auth/token endpoints in tests.
	base string
}

// NewClient builds a Client for cfg.
func NewClient(cfg Config) *Client {
	return &Client{cfg: cfg, http: &http.Client{Timeout: httpTimeout}, now: time.Now}
}

func (c *Client) loginBase() string {
	if c.base != "" {
		return c.base
	}
	return c.cfg.loginURL()
}

// NewPKCEVerifier returns a random PKCE code verifier (and its S256 challenge),
// stored with the OAuth state so Complete can prove it started this handshake.
func NewPKCEVerifier() (verifier, challenge string, err error) {
	raw := make([]byte, pkceVerifierBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", "", fmt.Errorf("salesforce: generate pkce verifier: %w", err)
	}
	verifier = base64.RawURLEncoding.EncodeToString(raw)
	sum := sha256.Sum256([]byte(verifier))
	challenge = base64.RawURLEncoding.EncodeToString(sum[:])
	return verifier, challenge, nil
}

// AuthURL is the Salesforce consent URL the browser is sent to.
func (c *Client) AuthURL(state, pkceChallenge string) string {
	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", c.cfg.ClientID)
	q.Set("redirect_uri", c.cfg.RedirectURI)
	q.Set("scope", strings.Join(sfScopes, " "))
	q.Set("state", state)
	q.Set("code_challenge", pkceChallenge)
	q.Set("code_challenge_method", "S256")
	return c.loginBase() + authPath + "?" + q.Encode()
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	InstanceURL  string `json:"instance_url"`
	ID           string `json:"id"` // identity URL: https://.../id/<orgId>/<userId>
	IssuedAt     string `json:"issued_at"`
	Scope        string `json:"scope"`
}

// Exchange trades an authorization code (plus its PKCE verifier) for tokens.
func (c *Client) Exchange(ctx context.Context, code, pkceVerifier string) (Tokens, error) {
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {c.cfg.RedirectURI},
		"code_verifier": {pkceVerifier},
	}
	return c.token(ctx, form, "")
}

// Refresh trades a refresh token for a new access token. Salesforce may rotate
// the refresh token (Enable Refresh Token Rotation on the app's OAuth policies);
// the caller must persist whatever Refresh returns, not assume it is unchanged.
func (c *Client) Refresh(ctx context.Context, refreshToken string) (Tokens, error) {
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refreshToken}}
	return c.token(ctx, form, refreshToken)
}

// token posts a grant against the login host. fallbackRefresh is kept when the
// response omits a new refresh token (no rotation configured).
func (c *Client) token(ctx context.Context, form url.Values, fallbackRefresh string) (Tokens, error) {
	form.Set("client_id", c.cfg.ClientID)
	form.Set("client_secret", c.cfg.ClientSecret)
	body, status, err := c.postForm(ctx, c.loginBase()+tokenPath, form)
	if err != nil {
		return Tokens{}, err
	}
	// A refused app is ours to fix; a refused grant means the user must reconnect.
	if form.Get("grant_type") == "refresh_token" && connhealth.RefusesApp(status, body) {
		return Tokens{}, fmt.Errorf("salesforce: %w: %w (status %d)", connhealth.ErrAppRefused, ErrReauthRequired, status)
	}
	if status == http.StatusBadRequest || status == http.StatusUnauthorized || status == http.StatusForbidden {
		if form.Get("grant_type") == "refresh_token" {
			return Tokens{}, ErrReauthRequired
		}
		return Tokens{}, fmt.Errorf("salesforce: authorization code was refused (status %d): %s", status, truncate(string(body)))
	}
	var tr tokenResponse
	if jerr := json.Unmarshal(body, &tr); jerr != nil && status == http.StatusOK {
		return Tokens{}, fmt.Errorf("salesforce: decode token response: %w", jerr)
	}
	if tr.RefreshToken == "" {
		tr.RefreshToken = fallbackRefresh
	}
	if status != http.StatusOK || tr.AccessToken == "" || tr.RefreshToken == "" || tr.InstanceURL == "" {
		return Tokens{}, fmt.Errorf("salesforce: token endpoint returned status %d", status)
	}
	orgID, userID := parseIdentity(tr.ID)
	return Tokens{
		AccessToken:  tr.AccessToken,
		RefreshToken: tr.RefreshToken,
		// Salesforce access tokens carry no fixed lifetime in the response; the
		// session-timeout policy decides it org-side, so a conservative default is
		// used and a 401 from an API call triggers a refresh regardless.
		AccessExpiresAt: c.now().Add(accessTokenAssumedLifetime),
		InstanceURL:     strings.TrimRight(tr.InstanceURL, "/"),
		OrgID:           orgID,
		UserID:          userID,
		Scopes:          strings.Fields(tr.Scope),
	}, nil
}

// accessTokenAssumedLifetime is how long a Salesforce access token is treated as
// fresh before a proactive refresh; actual expiry is session-policy driven and
// usually longer, but a 401 always triggers an immediate refresh regardless.
const accessTokenAssumedLifetime = 15 * time.Minute

// parseIdentity splits Salesforce's identity URL ".../id/<orgId>/<userId>" into
// its org and user ids. Both are "" when the URL does not have the expected shape.
func parseIdentity(idURL string) (orgID, userID string) {
	parts := strings.Split(strings.TrimRight(idURL, "/"), "/")
	if len(parts) < 2 {
		return "", ""
	}
	return parts[len(parts)-2], parts[len(parts)-1]
}

// Revoke invalidates a refresh token at Salesforce (POST token=... to
// instance_url + revokePath), which uninstalls the app for that org's user.
func (c *Client) Revoke(ctx context.Context, instanceURL, refreshToken string) error {
	form := url.Values{"token": {refreshToken}}
	_, status, err := c.postForm(ctx, strings.TrimRight(instanceURL, "/")+revokePath, form)
	if err != nil {
		return err
	}
	if status != http.StatusOK && status != http.StatusNotFound {
		return fmt.Errorf("salesforce: revoke returned status %d", status)
	}
	return nil
}

// Get makes an authenticated GET against instanceURL+path and returns the body.
// A 401 is returned as status so the caller can refresh and retry.
func (c *Client) Get(ctx context.Context, instanceURL, accessToken, path string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(instanceURL, "/")+path, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("salesforce: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")
	return c.do(req)
}

func (c *Client) postForm(ctx context.Context, fullURL string, form url.Values) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fullURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, 0, fmt.Errorf("salesforce: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	return c.do(req)
}

// send makes an authenticated JSON call against instanceURL+path. payload may be nil.
func (c *Client) send(ctx context.Context, instanceURL, accessToken, method, path string, payload []byte) ([]byte, int, error) {
	var body io.Reader
	if payload != nil {
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(instanceURL, "/")+path, body)
	if err != nil {
		return nil, 0, fmt.Errorf("salesforce: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
		// An org's duplicate rules that only warn a person would otherwise refuse the save.
		req.Header.Set("Sforce-Duplicate-Rule-Header", "allowSave=true")
	}
	return c.do(req)
}

func (c *Client) do(req *http.Request) ([]byte, int, error) {
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("salesforce: request %s: %w", req.URL.Host, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, 0, fmt.Errorf("salesforce: read response: %w", err)
	}
	return body, resp.StatusCode, nil
}
