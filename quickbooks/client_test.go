package quickbooks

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
	c := NewClient(Config{ClientID: "id", ClientSecret: "sec", Environment: EnvSandbox, RedirectURI: "https://app.test/cb"})
	c.tokenURL, c.revokeURL, c.apiBase = srv.URL+"/token", srv.URL+"/revoke", srv.URL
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
	assert.Equal(t, "cid", q.Get("client_id"))
	assert.Equal(t, "st8", q.Get("state"))
	assert.Equal(t, "code", q.Get("response_type"))
	assert.Equal(t, accountingScope, q.Get("scope"))
	assert.Equal(t, "https://app.test/cb", q.Get("redirect_uri"))
}

func TestNewClientHostByEnvironment(t *testing.T) {
	assert.Equal(t, apiSandbox, NewClient(Config{Environment: EnvSandbox}).apiBase)
	assert.Equal(t, apiProduction, NewClient(Config{Environment: EnvProduction}).apiBase)
}

func TestExchangeAndRefresh(t *testing.T) {
	tests := []struct {
		name      string
		status    int
		body      string
		wantErr   error
		wantAnyEr bool
	}{
		{"ok", 200, `{"access_token":"A","refresh_token":"R","expires_in":3600,"x_refresh_token_expires_in":8640000}`, nil, false},
		{"invalid grant", 400, `{"error":"invalid_grant"}`, ErrReauthRequired, false},
		{"app deleted or secret rotated", 401, `{"error":"invalid_client"}`, connhealth.ErrAppRefused, false},
		{"server error", 500, `oops`, nil, true},
		{"missing tokens", 200, `{}`, nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodPost, r.Method)
				assert.NotEmpty(t, r.Header.Get("Authorization"))
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			})
			tok, err := c.Refresh(context.Background(), "old")
			switch {
			case tt.wantErr != nil:
				assert.ErrorIs(t, err, tt.wantErr)
			case tt.wantAnyEr:
				assert.Error(t, err)
			default:
				require.NoError(t, err)
				assert.Equal(t, "A", tok.AccessToken)
				assert.Equal(t, "R", tok.RefreshToken)
				assert.Equal(t, c.now().Add(time.Hour), tok.AccessExpiresAt)
			}
		})
	}
}

func TestCompanyInfo(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v3/company/123/companyinfo/123", r.URL.Path)
		assert.Equal(t, "Bearer tok", r.Header.Get("Authorization"))
		_, _ = w.Write([]byte(`{"CompanyInfo":{"CompanyName":"Acme","Country":"US"}}`))
	})
	info, err := c.CompanyInfo(context.Background(), "123", "tok")
	require.NoError(t, err)
	assert.Equal(t, "Acme", info.CompanyName)
}

func TestCompanyInfoRejected(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
	_, err := c.CompanyInfo(context.Background(), "123", "bad")
	assert.Error(t, err)
}

func TestRevoke(t *testing.T) {
	var got string
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, 256)
		n, _ := r.Body.Read(buf)
		got = string(buf[:n])
	})
	require.NoError(t, c.Revoke(context.Background(), "rt"))
	assert.JSONEq(t, `{"token":"rt"}`, got)

	bad := testClient(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadRequest) })
	assert.Error(t, bad.Revoke(context.Background(), "rt"))
}
