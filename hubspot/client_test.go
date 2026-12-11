package hubspot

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
	c.apiBase = srv.URL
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

func TestAuthURL(t *testing.T) {
	c := NewClient(Config{ClientID: "cid", ClientSecret: "s", RedirectURI: "https://app.test/cb"})
	u, err := url.Parse(c.AuthURL("st8"))
	require.NoError(t, err)
	q := u.Query()
	assert.Equal(t, "app.hubspot.com", u.Host)
	assert.Equal(t, "cid", q.Get("client_id"))
	assert.Equal(t, "st8", q.Get("state"))
	assert.Equal(t, "https://app.test/cb", q.Get("redirect_uri"))
	assert.Contains(t, q.Get("scope"), "crm.objects.contacts.read")
	assert.Contains(t, q.Get("scope"), "oauth")
	assert.Empty(t, q.Get("client_secret"), "the secret never goes in the browser URL")
}

func TestExchange(t *testing.T) {
	tests := []struct {
		name     string
		status   int
		body     string
		wantErr  bool
		wantHub  int64
		wantHost string
	}{
		{"hub in token response", 200, `{"access_token":"A","refresh_token":"R","expires_in":1800,"hub_id":42,"hub_domain":"x.hubspot.com"}`, false, 42, "x.hubspot.com"},
		{"refused code", 400, `{"status":"BAD_AUTH_CODE"}`, true, 0, ""},
		{"server error", 500, `oops`, true, 0, ""},
		{"missing tokens", 200, `{}`, true, 0, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Equal(t, "/oauth/v3/token", r.URL.Path)
				require.NoError(t, r.ParseForm())
				assert.Equal(t, "authorization_code", r.PostForm.Get("grant_type"))
				assert.Equal(t, "the-code", r.PostForm.Get("code"))
				assert.Equal(t, "id", r.PostForm.Get("client_id"))
				assert.Equal(t, "sec", r.PostForm.Get("client_secret"))
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			})
			tok, err := c.Exchange(context.Background(), "the-code")
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "A", tok.AccessToken)
			assert.Equal(t, "R", tok.RefreshToken)
			assert.Equal(t, tt.wantHub, tok.HubID)
			assert.Equal(t, tt.wantHost, tok.HubDomain)
			assert.Equal(t, c.now().Add(1800*time.Second), tok.AccessExpiresAt)
		})
	}
}

func TestExchangeFallsBackToIntrospection(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/v3/token":
			_, _ = w.Write([]byte(`{"access_token":"A","refresh_token":"R","expires_in":1800}`))
		case "/oauth/v3/token/introspect":
			require.NoError(t, r.ParseForm())
			assert.Equal(t, "A", r.PostForm.Get("token"))
			_, _ = w.Write([]byte(`{"hub_id":7,"hub_domain":"seven.hubspot.com"}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	})
	tok, err := c.Exchange(context.Background(), "code")
	require.NoError(t, err)
	assert.Equal(t, int64(7), tok.HubID)
	assert.Equal(t, "seven.hubspot.com", tok.HubDomain)
}

func TestRefresh(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		body    string
		wantErr error
		anyErr  bool
	}{
		{"ok keeps the same refresh token", 200, `{"access_token":"A2","expires_in":1800}`, nil, false},
		{"revoked refresh token", 400, `{"status":"BAD_REFRESH_TOKEN"}`, ErrReauthRequired, false},
		{"unauthorized", 401, `{}`, ErrReauthRequired, false},
		{"app deleted or secret rotated", 400, `{"status":"BAD_CLIENT_ID"}`, connhealth.ErrAppRefused, false},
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
				assert.Equal(t, "old-refresh", tok.RefreshToken)
			}
		})
	}
}

func TestRevoke(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		wantErr bool
	}{
		{"no content", http.StatusNoContent, false},
		{"ok", http.StatusOK, false},
		{"not found", http.StatusNotFound, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodDelete, r.Method)
				assert.Equal(t, "/oauth/v1/refresh-tokens/the-refresh", r.URL.Path)
				w.WriteHeader(tt.status)
			})
			err := c.Revoke(context.Background(), "the-refresh")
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
	_, status, err := c.Get(context.Background(), "tok", checkPath)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, status)
}

func TestAPIErrorMessage(t *testing.T) {
	assert.Equal(t, "hubspot api: status 403", (&APIError{Status: 403}).Error())
	assert.Equal(t, "hubspot api: status 403: nope", (&APIError{Status: 403, Body: "nope"}).Error())
	assert.Len(t, truncate(string(make([]byte, maxErrorBody*2))), maxErrorBody)
}
