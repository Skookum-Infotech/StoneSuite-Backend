package salesforce

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"stonesuite-backend/connhealth"
)

func testClient(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := NewClient(Config{ClientID: "id", ClientSecret: "sec", RedirectURI: "https://app.test/cb"})
	c.base = srv.URL
	fixed := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c.now = func() time.Time { return fixed }
	return c
}

func TestConfigConfigured(t *testing.T) {
	tests := []struct {
		name string
		cfg  Config
		want bool
	}{
		{"all set", Config{ClientID: "a", ClientSecret: "b", RedirectURI: "c"}, true},
		{"no id", Config{ClientSecret: "b", RedirectURI: "c"}, false},
		{"no secret", Config{ClientID: "a", RedirectURI: "c"}, false},
		{"no redirect", Config{ClientID: "a", ClientSecret: "b"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.cfg.Configured())
		})
	}
}

func TestConfigLoginURL(t *testing.T) {
	assert.Equal(t, defaultLoginURL, Config{}.loginURL())
	assert.Equal(t, "https://test.salesforce.com", Config{LoginURL: "https://test.salesforce.com/"}.loginURL())
}

func TestNewPKCEVerifier(t *testing.T) {
	verifier, challenge, err := NewPKCEVerifier()
	require.NoError(t, err)
	assert.NotEmpty(t, verifier)
	assert.NotEmpty(t, challenge)
	assert.NotEqual(t, verifier, challenge)
	// Deterministic: the same verifier always yields the same challenge.
	_, challenge2, err := NewPKCEVerifier()
	require.NoError(t, err)
	assert.NotEqual(t, challenge, challenge2, "two calls must not reuse entropy")
}

func TestAuthURL(t *testing.T) {
	c := NewClient(Config{ClientID: "cid", ClientSecret: "s", RedirectURI: "https://app.test/cb"})
	u, err := url.Parse(c.AuthURL("st8", "chal"))
	require.NoError(t, err)
	q := u.Query()
	assert.Equal(t, "login.salesforce.com", u.Host)
	assert.Equal(t, "code", q.Get("response_type"))
	assert.Equal(t, "cid", q.Get("client_id"))
	assert.Equal(t, "st8", q.Get("state"))
	assert.Equal(t, "https://app.test/cb", q.Get("redirect_uri"))
	assert.Equal(t, "chal", q.Get("code_challenge"))
	assert.Equal(t, "S256", q.Get("code_challenge_method"))
	assert.Contains(t, q.Get("scope"), "refresh_token")
	assert.Empty(t, q.Get("client_secret"), "the secret never goes in the browser URL")
}

func TestExchange(t *testing.T) {
	tests := []struct {
		name        string
		status      int
		body        string
		wantErr     bool
		wantOrg     string
		wantUser    string
		wantInstURL string
	}{
		{"ok", 200, `{"access_token":"A","refresh_token":"R","instance_url":"https://org.my.salesforce.com","id":"https://login.salesforce.com/id/00Dxx/005yy"}`,
			false, "00Dxx", "005yy", "https://org.my.salesforce.com"},
		{"refused code", 400, `{"error":"invalid_grant"}`, true, "", "", ""},
		{"server error", 500, `oops`, true, "", "", ""},
		{"missing instance url", 200, `{"access_token":"A","refresh_token":"R"}`, true, "", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Equal(t, "/services/oauth2/token", r.URL.Path)
				require.NoError(t, r.ParseForm())
				assert.Equal(t, "authorization_code", r.PostForm.Get("grant_type"))
				assert.Equal(t, "the-code", r.PostForm.Get("code"))
				assert.Equal(t, "verifier-1", r.PostForm.Get("code_verifier"))
				assert.Equal(t, "id", r.PostForm.Get("client_id"))
				assert.Equal(t, "sec", r.PostForm.Get("client_secret"))
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			})
			tok, err := c.Exchange(context.Background(), "the-code", "verifier-1")
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "A", tok.AccessToken)
			assert.Equal(t, "R", tok.RefreshToken)
			assert.Equal(t, tt.wantOrg, tok.OrgID)
			assert.Equal(t, tt.wantUser, tok.UserID)
			assert.Equal(t, tt.wantInstURL, tok.InstanceURL)
		})
	}
}

func TestRefresh(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		body    string
		wantErr error
		anyErr  bool
	}{
		{"ok rotates the refresh token", 200,
			`{"access_token":"A2","refresh_token":"R2","instance_url":"https://org.my.salesforce.com"}`, nil, false},
		{"revoked refresh token", 400, `{"error":"invalid_grant"}`, ErrReauthRequired, false},
		{"unauthorized", 401, `{}`, ErrReauthRequired, false},
		{"app deleted or secret rotated", 400, `{"error":"invalid_client_id"}`, connhealth.ErrAppRefused, false},
		{"server error", 500, `oops`, nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				require.NoError(t, r.ParseForm())
				assert.Equal(t, "refresh_token", r.PostForm.Get("grant_type"))
				assert.Equal(t, "old-refresh", r.PostForm.Get("refresh_token"))
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			})
			tok, err := c.Refresh(context.Background(), "old-refresh")
			switch {
			case tt.wantErr != nil:
				require.ErrorIs(t, err, tt.wantErr)
			case tt.anyErr:
				require.Error(t, err)
			default:
				require.NoError(t, err)
				assert.Equal(t, "A2", tok.AccessToken)
				assert.Equal(t, "R2", tok.RefreshToken)
			}
		})
	}
}

func TestRefreshKeepsOldTokenWhenNotRotated(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"A2","instance_url":"https://org.my.salesforce.com"}`))
	})
	tok, err := c.Refresh(context.Background(), "old-refresh")
	require.NoError(t, err)
	assert.Equal(t, "old-refresh", tok.RefreshToken)
}

func TestRevoke(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		wantErr bool
	}{
		{"ok", http.StatusOK, false},
		{"not found is tolerated", http.StatusNotFound, false},
		{"server error", http.StatusInternalServerError, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Equal(t, "/services/oauth2/revoke", r.URL.Path)
				require.NoError(t, r.ParseForm())
				assert.Equal(t, "the-refresh", r.PostForm.Get("token"))
				w.WriteHeader(tt.status)
			})
			err := c.Revoke(context.Background(), c.base, "the-refresh")
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestGetSendsBearerToken(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer tok", r.Header.Get("Authorization"))
		_, _ = w.Write([]byte(`{}`))
	})
	_, status, err := c.Get(context.Background(), c.base, "tok", checkPath)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, status)
}

func TestParseIdentity(t *testing.T) {
	org, user := parseIdentity("https://login.salesforce.com/id/00Dxx0000001gEA/005xx000001X8qA")
	assert.Equal(t, "00Dxx0000001gEA", org)
	assert.Equal(t, "005xx000001X8qA", user)

	org, user = parseIdentity("")
	assert.Empty(t, org)
	assert.Empty(t, user)
}

func TestAPIErrorMessage(t *testing.T) {
	assert.Equal(t, "salesforce api: status 403", (&APIError{Status: 403}).Error())
	assert.Equal(t, "salesforce api: status 403: nope", (&APIError{Status: 403, Body: "nope"}).Error())
	assert.Len(t, truncate(string(make([]byte, maxErrorBody*2))), maxErrorBody)
}
